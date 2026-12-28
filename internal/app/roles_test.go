package app

import (
	"context"
	"crypto/rand"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/jackc/pgx/v5"

	"mcmods-cn-backend/internal/config"
	"mcmods-cn-backend/internal/database"
	"mcmods-cn-backend/internal/httpapi"
	"mcmods-cn-backend/internal/querycache"
	"mcmods-cn-backend/internal/queue"
)

func TestRoleRegistration(t *testing.T) {
	for _, role := range []string{"all", "api", "worker"} {
		t.Run(role, func(t *testing.T) {
			cfg := config.Config{Role: role}
			r := &applicationRuntime{api: httpapi.NewProbeServer(cfg)}
			names := r.registerWorkers(cfg, nil).Names()
			want := map[string]bool{"oss-health": true, "nats-reload": true, "unread": role != "worker", "search-reader": role == "api"}
			for _, name := range []string{"multipart", "minecraft-versions", "server-probes", "popularity", "oss-deletion", "oss-rehome", "log-retention", "levels", "crawler", "automation", "activity-retention", "dead-letters", "outbox", "search-index", "retention", "maintenance"} {
				want[name] = role != "api"
			}
			for _, task := range queue.DefaultTaskConfigs() {
				want[task.Code] = role != "api"
			}
			count := 0
			for name, enabled := range want {
				if enabled {
					count++
				}
				if slices.Contains(names, name) != enabled {
					t.Errorf("role %s %s registration, expected %v", role, name, enabled)
				}
			}
			if count != len(names) {
				t.Fatalf("unexpected registrations: %v", names)
			}
		})
	}
}

func TestWorkerOnlyProbesAndAPIDoesNotConsume(t *testing.T) {
	h := newAvailabilityHandler(config.Config{Role: "worker"})
	h.completeInitialization(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Fatal("worker dispatched HTTP") }))
	for path, status := range map[string]int{"/api/v1/users": 404, "/live": 200, "/api/v1/realtime/events": 404} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Code != status {
			t.Errorf("%s got %d", path, w.Code)
		}
	}
	q := queue.NewWithOptions(t.Context(), config.NATSConfig{}, queue.Options{BroadcastOnly: true})
	defer q.Close()
	if err := q.SubscribeTask("ai", func(context.Context, []byte) error { return nil }); !errors.Is(err, queue.ErrTaskDisabled) {
		t.Fatalf("API allowed task registration: %v", err)
	}
	if err := q.RunTask(t.Context(), "ai", func(context.Context) error { t.Fatal("API claimed"); return nil }); !errors.Is(err, queue.ErrTaskDisabled) {
		t.Fatal(err)
	}
}

func integrationRuntimeConfig(t *testing.T, role string) (config.Config, *miniredis.Miniredis) {
	t.Helper()
	if os.Getenv("MCMODS_RUN_DB_INTEGRATION") != "1" {
		t.Skip("requires owned PostgreSQL")
	}
	redis := miniredis.RunT(t)
	cfg := config.Load()
	cfg.Role = role
	cfg.DB.SchemaMode = "verify"
	cfg.Redis.Enabled = true
	cfg.Redis.AuthRateLimitEnabled = true
	cfg.Redis.Required = true
	cfg.Redis.RateLimitFailClosed = true
	cfg.Redis.Addr = redis.Addr()
	cfg.Redis.Username, cfg.Redis.Password = "", ""
	cfg.Yggdrasil.Enabled = false
	cfg.AntiAbuse.HMACSecret = "probe-test-hmac-secret-at-least-32-characters"
	cfg.AntiAbuse.IPHashSecret = "probe-test-ip-secret-at-least-32-characters"
	cfg.NATS = config.NATSConfig{}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}

	maintenance, err := database.ConnectMaintenance(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer maintenance.Close()
	if err = database.Initialize(t.Context(), maintenance); err != nil {
		t.Fatal(err)
	}
	return cfg, redis
}

func TestWorkerPoolSaturationLeavesPrimaryAvailableIntegration(t *testing.T) {
	cfg, _ := integrationRuntimeConfig(t, "worker")
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	primary, err := database.ConnectRuntime(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer primary.Close()
	jobs, err := database.ConnectWorkers(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer jobs.Close()
	if primary.Config().MaxConns+jobs.Config().MaxConns != cfg.DB.MaxConns || primary.Config().MaxConns < 2 {
		t.Fatal("worker connections were not partitioned")
	}
	for range jobs.Config().MaxConns {
		conn, err := jobs.Acquire(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Release()
	}
	blocked, stop := context.WithTimeout(ctx, 25*time.Millisecond)
	defer stop()
	if conn, err := jobs.Acquire(blocked); !errors.Is(err, context.DeadlineExceeded) {
		if conn != nil {
			conn.Release()
		}
		t.Fatalf("worker exceeded its budget: %v", err)
	}
	cache := querycache.New(cfg.Redis)
	defer cache.Close()
	q := queue.New(ctx, cfg.NATS)
	defer q.Close()
	for _, task := range queue.DefaultTaskConfigs() {
		if task.Enabled {
			if err := q.SubscribeTask(task.Code, func(context.Context, []byte) error { return nil }); err != nil && !errors.Is(err, queue.ErrUnavailable) {
				t.Fatal(err)
			}
		}
	}
	api := httpapi.NewWorkerServices(cfg, primary, q, cache, nil, nil)
	tx, err := primary.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err = tx.Exec(ctx, "create temporary table probe_write(id int) on commit drop"); err != nil {
		t.Fatal(err)
	}
	api.SampleDependencies(ctx)
	if !api.DependenciesReady() {
		t.Fatal(api.HealthMetrics())
	}
	if _, err = tx.Exec(ctx, "insert into probe_write values(1)"); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]int{"/live": 200, "/ready": 200, "/api/v1/reports/reasons": 404} {
		w := httptest.NewRecorder()
		api.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Code != want {
			t.Errorf("%s response %d, expected %d", path, w.Code, want)
		}
	}
	tooMany := cfg
	tooMany.DB.Budget.PeakInstances = 100000
	if pool, err := database.ConnectRuntime(ctx, tooMany); err == nil {
		pool.Close()
		t.Fatal("accepted budget exceeding actual PostgreSQL slots")
	}
}

// Exercise the actual worker constructor in a private, empty child. No
// scheduler is allowed to operate on the provisioner's shared parent.
func TestWorkerRuntimeStartsAndQuiescesIntegration(t *testing.T) {
	cfg, redis := integrationRuntimeConfig(t, "worker")
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	owner, err := database.ConnectMaintenance(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	target, err := url.Parse(cfg.DB.URL)
	if err != nil || target.Hostname() != "127.0.0.1" || cfg.DB.URL != os.Getenv("MCMODS_TEST_DATABASE_URL") {
		t.Fatal("requires the registered loopback URL")
	}
	name := "mcmods_worker_" + strings.ToLower(rand.Text())
	quoted := pgx.Identifier{name}.Sanitize()
	if _, err = owner.Exec(ctx, "create database "+quoted+" template template0"); err != nil {
		t.Fatal(err)
	}
	var oid uint32
	if err = owner.QueryRow(ctx, "select oid from pg_database where datname=$1 and datdba=current_user::regrole", name).Scan(&oid); err != nil {
		t.Fatal(err)
	}
	defer func() {
		cleanup, end := context.WithTimeout(context.Background(), 10*time.Second)
		defer end()
		var owns bool
		if err := owner.QueryRow(cleanup, "select exists(select 1 from pg_database where datname=$1 and oid=$2 and datdba=current_user::regrole)", name, oid).Scan(&owns); err != nil || !owns {
			t.Error("refusing to remove child with a different database identity")
			return
		}
		if _, err := owner.Exec(cleanup, "drop database "+quoted); err != nil {
			t.Error(err)
		}
	}()
	target.Path = "/" + name
	cfg.DB.URL = target.String()
	cfg.Typesense.Enabled = false
	child, err := database.ConnectMaintenance(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer child.Close()
	if err = database.Initialize(ctx, child); err != nil {
		t.Fatal(err)
	}
	// Hold the catalog sync lease so no network supplier is contacted.
	guard, err := child.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer guard.Rollback(ctx)
	if _, err = guard.Exec(ctx, "select pg_advisory_xact_lock($1)", int64(0x4d434d4f44535653)); err != nil {
		t.Fatal(err)
	}
	r, err := initializeApplicationRuntime(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		shutdown, end := context.WithTimeout(context.Background(), 10*time.Second)
		defer end()
		if err := r.close(shutdown); err != nil {
			t.Error(err)
		}
	}()
	if !r.canClaim() || r.workerDB == nil || r.queue.Status().RealtimeReady {
		t.Fatalf("worker activation: %v", r.api.HealthMetrics())
	}
	redis.Close()
	r.api.SampleDependencies(ctx)
	if r.canClaim() {
		t.Fatal("claimed after mandatory dependency failure")
	}
	if err = redis.Restart(); err != nil {
		t.Fatal(err)
	}
	for range 4 {
		r.api.SampleDependencies(ctx)
		if r.canClaim() {
			break
		}
	}
	if !r.canClaim() {
		t.Fatal("worker did not resume")
	}
	r.stopClaim()
	if r.canClaim() {
		t.Fatal("worker still claiming")
	}
	if err = r.wait(ctx); err != nil {
		t.Fatal(err)
	}
	if err = r.db.Ping(ctx); err != nil {
		t.Fatalf("pool closed before service buffers: %v", err)
	}
}

func TestStartupIssuesReplaceRecoveredStage(t *testing.T) {
	h := newAvailabilityHandler(config.Config{})
	h.replaceStartupIssue("db", "connect", "unavailable")
	first := h.issues["db"].Since
	h.replaceStartupIssue("db", "connect", "retry")
	if !first.Equal(h.issues["db"].Since) {
		t.Fatal("failure age reset")
	}
	h.replaceStartupIssue("oss", "lifecycle", "unavailable")
	if len(h.issues) != 1 || h.issues["oss"].Code != "lifecycle" {
		t.Fatal("recovered stage remained unhealthy", h.issues)
	}
}
