package httpapi

import (
	"context"
	"errors"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"mcmods-cn-backend/internal/config"
	"mcmods-cn-backend/internal/database"
)

const probeExpiry = 8 * time.Second

type dependencySample struct {
	at              time.Time
	postgres, redis bool
	consecutive     int
}
type dependencyCounters struct {
	busy                               atomic.Bool
	checks, failures, slow, lastMillis atomic.Uint64
}

func (c *dependencyCounters) metrics() map[string]uint64 {
	return map[string]uint64{"checks": c.checks.Load(), "failures": c.failures.Load(), "slow": c.slow.Load(), "lastMillis": c.lastMillis.Load()}
}

type dependencyHealth struct {
	operations   sync.WaitGroup
	current      atomic.Pointer[dependencySample]
	sampling     sync.Mutex
	pg, redis    dependencyCounters
	poolTimeouts atomic.Uint64
	primary      string
	lastVerified time.Time
}

func (s *Server) HealthMetrics() map[string]any {
	return map[string]any{"liveRequests": s.liveRequests.Load(), "readyRequests": s.readyRequests.Load(), "databasePings": s.health.pg.checks.Load(),
		"postgresql": s.health.pg.metrics(), "redis": s.health.redis.metrics(), "poolTimeouts": s.health.poolTimeouts.Load()}
}

func (s *Server) checkPrimary(ctx context.Context) error {
	if s.db == nil {
		return errors.New("primary not configured")
	}
	conn, err := s.db.Acquire(ctx)
	if err != nil {
		if ctx.Err() != nil && s.db.Stat().AcquiredConns() >= s.db.Config().MaxConns {
			s.health.poolTimeouts.Add(1)
		}
		return err
	}
	defer conn.Release()
	var primary string
	if err = database.CheckSchemaGeneration(ctx, conn); err == nil {
		err = conn.QueryRow(ctx, `select concat_ws('/',inet_server_addr(),inet_server_port(),pg_postmaster_start_time(),current_database())`).Scan(&primary)
	}
	if err != nil {
		return err
	}
	prev := s.health.current.Load()
	// Use the exact session sampled above. Recheck the live catalog after
	// outages and switches even if a clean failover skipped a failed poll.
	if prev == nil || !prev.postgres || time.Since(prev.at) > probeExpiry || primary != s.health.primary || time.Since(s.health.lastVerified) > time.Minute {
		if err = database.VerifySchema(ctx, conn); err != nil {
			return err
		}
		s.health.lastVerified = time.Now()
	}
	s.health.primary = primary
	return nil
}

func (s *Server) SampleDependencies(ctx context.Context) {
	checkRedis := s.cache.Ping
	if s.cfg.RequiresRedis() {
		checkRedis = s.cache.CheckRateLimit
	}
	s.sample(ctx, s.checkPrimary, checkRedis)
}

// Keep exactly one operation per dependency even when a driver is slow to
// honor cancellation. A hung optional check must never age out a good primary.
func (s *Server) check(ctx context.Context, c *dependencyCounters, limit time.Duration, op func(context.Context) error) bool {
	if !c.busy.CompareAndSwap(false, true) {
		return false
	}
	c.checks.Add(1)
	child, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	start := time.Now()
	done := make(chan error, 1)
	s.health.operations.Go(func() {
		err := op(child)
		c.busy.Store(false)
		done <- err
	})
	var err error
	select {
	case err = <-done:
	case <-child.Done():
		err = child.Err()
	}
	elapsed := time.Since(start)
	c.lastMillis.Store(uint64(elapsed.Milliseconds()))
	if elapsed >= limit/2 {
		c.slow.Add(1)
	}
	if err != nil || child.Err() != nil || elapsed >= limit {
		c.failures.Add(1)
		return false
	}
	return true
}

func (s *Server) sample(ctx context.Context, pg, redis func(context.Context) error) {
	if !s.health.sampling.TryLock() {
		return
	}
	defer s.health.sampling.Unlock()
	if s.Draining() || ctx.Err() != nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	sample := &dependencySample{at: time.Now()}
	var wg sync.WaitGroup
	wg.Go(func() { sample.postgres = s.check(ctx, &s.health.pg, time.Second, pg) })
	if s.cfg.Redis.Enabled {
		wg.Go(func() { sample.redis = s.check(ctx, &s.health.redis, 300*time.Millisecond, redis) })
	}
	wg.Wait()
	prev := s.health.current.Load()
	if sample.postgres && (!s.cfg.RequiresRedis() || sample.redis) && ctx.Err() == nil {
		sample.consecutive = 1
		if prev == nil || prev.consecutive > 0 && time.Since(prev.at) < probeExpiry {
			sample.consecutive = 2
		}
	}
	s.health.current.Store(sample)
	if prev == nil || prev.ready() != sample.ready() {
		s.queue.RecheckClaims()
	}
	if prev == nil || prev.postgres != sample.postgres || prev.redis != sample.redis || prev.consecutive != sample.consecutive {
		slog.Info("dependency health changed", "postgresql", sample.postgres, "redis", sample.redis, "ready", sample.ready())
	}
}

func (sample *dependencySample) fresh() bool {
	return sample != nil && time.Since(sample.at) < probeExpiry
}
func (sample *dependencySample) ready() bool { return sample.fresh() && sample.consecutive >= 2 }
func (s *Server) DependenciesReady() bool    { return s.health.current.Load().ready() }

func (s *Server) monitorDependencies(ctx context.Context) {
	defer func() {
		s.health.sampling.Lock()
		s.health.operations.Wait()
		s.health.sampling.Unlock()
		close(s.monitorDone)
	}()
	for {
		timer := time.NewTimer(2700*time.Millisecond + rand.N(600*time.Millisecond))
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
			s.SampleDependencies(ctx)
		}
	}
}

func IsProbe(r *http.Request) bool {
	return r.URL.Path == "/live" || r.URL.Path == "/ready"
}

type headerOnly struct{ http.ResponseWriter }

func (w headerOnly) Write(data []byte) (int, error) { return len(data), nil }

// ServeProbe never delegates to business middleware, even on an invalid method.
// During startup and shutdown the outer handler may supply its availability DTO.
func (s *Server) ServeProbe(w http.ResponseWriter, r *http.Request, unavailable []byte) {
	SetCORSHeaders(w.Header(), r.Header.Get("Origin"), s.cfg.FrontendOrigin)
	setSecurityHeaders(w.Header())
	w.Header().Set("Cache-Control", "no-store")
	switch r.Method {
	case http.MethodOptions:
		w.WriteHeader(http.StatusNoContent)
		return
	case http.MethodHead:
		w = headerOnly{w}
	case http.MethodGet:
	default:
		w.Header().Set("Allow", "GET, HEAD, OPTIONS")
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if r.URL.Path == "/ready" && unavailable != nil {
		s.readyRequests.Add(1)
		w.Header().Set("Retry-After", "5")
		writeJSONBytes(w, http.StatusServiceUnavailable, unavailable)
		return
	}
	s.probeRoutes().ServeHTTP(w, r)
}

func (s *Server) live(w http.ResponseWriter, _ *http.Request) {
	s.liveRequests.Add(1)
	writeJSON(w, http.StatusOK, map[string]any{"status": "alive", "app": "mcmods-cn-backend"})
}

func (s *Server) ready(w http.ResponseWriter, _ *http.Request) {
	s.readyRequests.Add(1)
	snapshot := s.health.current.Load()
	statusCode, status := http.StatusOK, "ready"
	if !snapshot.ready() || s.Draining() {
		statusCode, status = http.StatusServiceUnavailable, "not_ready"
		w.Header().Set("Retry-After", "5")
	}
	dependencies := map[string]string{"postgresql": "unavailable", "redis": "disabled", "nats": "disabled", "search": "disabled"}
	if snapshot.fresh() && snapshot.postgres {
		dependencies["postgresql"] = "ready"
	}
	if s.cfg.Redis.Enabled {
		dependencies["redis"] = "degraded"
		if snapshot.fresh() && snapshot.redis {
			dependencies["redis"] = "ready"
		} else if s.cfg.RequiresRedis() {
			dependencies["redis"] = "unavailable"
		}
	}
	queueStatus := s.queue.Status()
	if s.cfg.Role == "worker" {
		dependencies["delivery"] = "ready"
		if !queueStatus.DeliveryReady {
			dependencies["delivery"] = "unavailable"
			statusCode, status = http.StatusServiceUnavailable, "not_ready"
			w.Header().Set("Retry-After", "5")
		}
	}
	if s.queue != nil {
		if queueStatus.Enabled {
			dependencies["nats"] = "degraded"
			if queueStatus.Connected {
				dependencies["nats"] = "ready"
			}
		}
	}
	realtimeHealth := s.realtimeHealth(queueStatus)
	dependencies["realtimeLocal"] = "disabled"
	if realtimeHealth.LocalReady {
		dependencies["realtimeLocal"] = "ready"
	}
	dependencies["realtimeBroadcast"] = "disabled"
	if realtimeHealth.BroadcastEnabled {
		dependencies["realtimeBroadcast"] = "degraded"
		if realtimeHealth.BroadcastReady {
			dependencies["realtimeBroadcast"] = "ready"
		}
	}
	searchStatus := "disabled"
	if s.search != nil && s.search.Enabled() {
		if s.search.Ready() {
			searchStatus = "ready"
		} else {
			searchStatus = "degraded"
		}
	}
	dependencies["search"] = searchStatus
	writeJSON(w, statusCode, map[string]any{
		"status":       status,
		"app":          "mcmods-cn-backend",
		"env":          s.cfg.Env,
		"dependencies": dependencies,
	})
}

// NewProbeServer has no HTTP middleware or subscriptions. It is also the
// management handler of a worker-only process.
func NewProbeServer(cfg config.Config) *Server { return &Server{cfg: cfg} }

func (s *Server) StartMonitoring(ctx context.Context) {
	s.monitorDone = make(chan struct{})
	monitorCtx, cancel := context.WithCancel(ctx)
	s.stopMonitor = cancel
	s.SampleDependencies(monitorCtx)
	go s.monitorDependencies(monitorCtx)
}
