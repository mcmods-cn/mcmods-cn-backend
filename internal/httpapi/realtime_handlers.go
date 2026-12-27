package httpapi

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"mcmods-cn-backend/internal/querycache"
	"mcmods-cn-backend/internal/queue"
	"mcmods-cn-backend/internal/security"
)

const (
	maxRealtimeConnections           = 2048
	maxRealtimeConnectionsPerUser    = 4
	maxRealtimeConnectionsPerSession = 2
	maxRealtimeConnectionLifetime    = 30 * time.Minute
	realtimeLeaseTTL                 = 90 * time.Second
	realtimeFrameWriteTimeout        = 10 * time.Second
)

type realtimeEvent struct {
	ID     string `json:"id"`
	Type   string `json:"type"`
	Data   any    `json:"data,omitempty"`
	Origin string `json:"origin,omitempty"`
}

// BeginDrain is safe before HTTP shutdown and on repeated signals.
func (s *Server) BeginDrain() {
	if s == nil {
		return
	}
	if s.realtime == nil {
		s.draining.Store(true)
		return
	}
	// No admission may add a stream after Shutdown starts waiting.
	s.realtime.mu.Lock()
	defer s.realtime.mu.Unlock()
	if s.draining.CompareAndSwap(false, true) {
		s.realtime.stop()
	}
}

func (s *Server) Draining() bool { return s.draining.Load() }

type realtimeHub struct {
	streams  sync.WaitGroup
	drain    context.Context
	stop     context.CancelFunc
	mu       sync.RWMutex
	users    map[int64]map[chan realtimeEvent]*atomic.Bool
	rejected atomic.Uint64
	dropped  atomic.Uint64
}

func newRealtimeHub() *realtimeHub {
	drain, stop := context.WithCancel(context.Background())
	return &realtimeHub{drain: drain, stop: stop, users: make(map[int64]map[chan realtimeEvent]*atomic.Bool)}
}

func (hub *realtimeHub) subscribe(userID int64) (<-chan realtimeEvent, func()) {
	events, _, closeStream := hub.subscribeStream(userID)
	return events, closeStream
}
func (hub *realtimeHub) subscribeStream(userID int64) (<-chan realtimeEvent, *atomic.Bool, func()) {
	overflow := new(atomic.Bool)
	channel := make(chan realtimeEvent, 32)
	hub.mu.Lock()
	if hub.users[userID] == nil {
		hub.users[userID] = make(map[chan realtimeEvent]*atomic.Bool)
	}
	hub.users[userID][channel] = overflow
	hub.mu.Unlock()
	return channel, overflow, func() {
		hub.mu.Lock()
		delete(hub.users[userID], channel)
		if len(hub.users[userID]) == 0 {
			delete(hub.users, userID)
		}
		hub.mu.Unlock()
	}
}

func (hub *realtimeHub) publish(userID int64, event realtimeEvent) {
	if hub == nil || userID <= 0 {
		return
	}
	hub.mu.RLock()
	defer hub.mu.RUnlock()
	for channel, overflow := range hub.users[userID] {
		select {
		case channel <- event:
		default:
			overflow.Store(true)
			hub.dropped.Add(1)
		}
	}
}

func (hub *realtimeHub) deliveryStats() (rejected, dropped uint64) {
	if hub == nil {
		return 0, 0
	}
	return hub.rejected.Load(), hub.dropped.Load()
}

func (hub *realtimeHub) connectionCount() (int, int) {
	if hub == nil {
		return 0, 0
	}
	hub.mu.RLock()
	defer hub.mu.RUnlock()
	connections := 0
	for _, channels := range hub.users {
		connections += len(channels)
	}
	return connections, len(hub.users)
}

func supportsRealtimeFlush(w http.ResponseWriter) bool {
	for range 32 {
		if wrapper, ok := w.(interface{ Unwrap() http.ResponseWriter }); ok {
			w = wrapper.Unwrap()
			continue
		}
		_, flush := w.(http.Flusher)
		_, flushError := w.(interface{ FlushError() error })
		return flush || flushError
	}
	return false
}

func (s *Server) admitStream() bool {
	if s.realtime == nil {
		return false
	}
	s.realtime.mu.Lock()
	defer s.realtime.mu.Unlock()
	if s.Draining() {
		return false
	}
	s.realtime.streams.Add(1)
	return true
}

func (s *Server) realtimeEvents(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodHead {
		setStreamHeaders(w)
		w.WriteHeader(200)
		return
	}
	if !supportsRealtimeFlush(w) {
		writeError(w, http.StatusNotImplemented, "streaming is unavailable")
		return
	}
	if !s.admitStream() {
		writeAPIError(w, http.StatusServiceUnavailable, "", "realtime service is draining", 5, nil)
		return
	}
	defer s.realtime.streams.Done()
	// Abort pending admission and lease refresh as well as idle connections.
	stream, cancel := context.WithCancel(r.Context())
	stop := context.AfterFunc(s.realtime.drain, cancel)
	defer stop()
	defer cancel()
	r = r.WithContext(stream)
	claims := currentClaims(r)
	sessionID := "user-" + strconv.FormatInt(claims.Subject, 10)
	if claims.SessionID != "" {
		sessionID = hex.EncodeToString(security.SessionFingerprint(claims.SessionID))
	}
	coordinator := s.realtimeLeaseCoordinator()
	acquire := func() (*querycache.RealtimeLease, querycache.RateLimitResult) {
		return s.cache.AcquireRealtimeLease(stream, claims.Subject, sessionID, maxRealtimeConnections, maxRealtimeConnectionsPerUser, maxRealtimeConnectionsPerSession, realtimeLeaseTTL)
	}
	lease, limit := acquire()
	retried := false
	if !limit.Allowed && !limit.Unavailable {
		realtimeCacheLimits.count(limit.Scope)
		if limit.Scope != "global" && waitForRealtimeRelease(stream) {
			retried = true
			lease, limit = acquire()
			if !limit.Allowed && !limit.Unavailable {
				realtimeCacheLimits.count(limit.Scope)
			}
		}
	}
	if !limit.Allowed {
		if stream.Err() != nil {
			return
		}
		s.realtime.rejected.Add(1)
		writeRateLimitError(w, limit, "REALTIME_CONNECTION_LIMIT", "realtime connection limit reached")
		return
	}
	admitted := false
	defer func() {
		started := time.Now()
		if admitted {
			coordinator.Release(lease.ID())
		}
		release, stopRelease := context.WithTimeout(context.WithoutCancel(stream), time.Second)
		defer stopRelease()
		lease.Release(release)
		realtimeReleaseMicros.Add(uint64(time.Since(started).Microseconds()))
		realtimeReleases.Add(1)
	}()
	admitted, err := coordinator.Acquire(stream, lease.ID(), claims.Subject, sessionID)
	if err == nil && !admitted && !retried && waitForRealtimeRelease(stream) {
		retried = true
		admitted, err = coordinator.Acquire(stream, lease.ID(), claims.Subject, sessionID)
	}
	if err != nil {
		writeAPIError(w, http.StatusServiceUnavailable, "", "realtime admission unavailable", 5, nil)
		return
	}
	if !admitted {
		if stream.Err() != nil {
			return
		}
		s.realtime.rejected.Add(1)
		writeAPIError(w, http.StatusTooManyRequests, "REALTIME_CONNECTION_LIMIT", "realtime connection limit reached", 30, nil)
		return
	}
	if retried {
		realtimeRecovered.Add(1)
	}
	if s.Draining() {
		writeAPIError(w, http.StatusServiceUnavailable, "", "realtime service is draining", 5, nil)
		return
	}
	controller := http.NewResponseController(w)
	if err := controller.SetWriteDeadline(time.Now().Add(realtimeFrameWriteTimeout)); err != nil {
		writeError(w, http.StatusNotImplemented, "streaming requires per-frame write deadlines")
		return
	}
	setStreamHeaders(w)
	channel, overflow, unsubscribe := s.realtime.subscribeStream(claims.Subject)
	defer unsubscribe()
	// The ordinary HTTP server limits an entire response to 30 seconds.
	// Bound each frame separately so waiting between frames consumes no write budget.
	defer func() { _ = controller.SetWriteDeadline(time.Now().Add(realtimeFrameWriteTimeout)) }()
	writeFrame := func(format string, args ...any) error {
		if s.Draining() {
			return context.Canceled
		}
		err := controller.SetWriteDeadline(time.Now().Add(realtimeFrameWriteTimeout))
		if err != nil {
			return err
		}
		if _, err = fmt.Fprintf(w, format, args...); err != nil {
			return err
		}
		if err = controller.Flush(); err != nil {
			return err
		}
		return controller.SetWriteDeadline(time.Time{})
	}
	if err := writeFrame(": connected\n\n"); err != nil {
		return
	}
	heartbeat := time.NewTicker(20 * time.Second)
	defer heartbeat.Stop()
	renewal := time.NewTimer(realtimeRenewInterval())
	defer renewal.Stop()
	remaining := min(maxRealtimeConnectionLifetime, time.Until(time.Unix(claims.ExpiresAt, 0)))
	if remaining <= 0 {
		return
	}
	lifetime := time.NewTimer(remaining)
	defer lifetime.Stop()
	for {
		select {
		case <-s.realtime.drain.Done():
			return
		case <-r.Context().Done():
			return
		case <-lifetime.C:
			return
		case <-renewal.C:
			if !coordinator.Refresh(r.Context(), lease.ID()) {
				return
			}
			renewal.Reset(realtimeRenewInterval())
		case <-heartbeat.C:
			if !s.realtimeSessionValid(r.Context(), claims, true) || !lease.Refresh(r.Context()) {
				return
			}
			frame := ": heartbeat\n\n"
			if overflow.Swap(false) {
				frame += realtimeResyncFrame
			}
			if err := writeFrame("%s", frame); err != nil {
				return
			}
		case event := <-channel:
			frames := s.realtime.collectFrames(event, channel, overflow)
			if frames == "" {
				continue
			}
			// Validate after collecting, immediately before this single flush.
			if !s.realtimeSessionValid(r.Context(), claims, true) || writeFrame("%s", frames) != nil {
				return
			}
		}
	}
}

const realtimeResyncFrame = "event: sync.required\ndata: {}\n\n"

func realtimeRenewInterval() time.Duration {
	return realtimeLeaseTTL/2 + rand.N(5*time.Second)
}

// Keep distinct messages and preserve order. Identical refresh hints in this
// bounded window need only one frame and one live session check.
func (hub *realtimeHub) collectFrames(first realtimeEvent, events <-chan realtimeEvent, overflow *atomic.Bool) string {
	window := time.NewTimer(3 * time.Millisecond)
	defer window.Stop()
	var frames strings.Builder
	seen := make(map[string]bool)
	event := first
batch:
	for i := 0; i < 32; i++ {
		raw, err := json.Marshal(event.Data)
		if err != nil || strings.ContainsAny(event.ID+event.Type, "\r\n") {
			hub.dropped.Add(1)
		} else {
			hint := event.Type == "notification.created" || event.Type == "notification.changed" || event.Type == "unread.changed"
			key := event.Type + "\x00" + string(raw)
			if !hint || !seen[key] {
				fmt.Fprintf(&frames, "id: %s\nevent: %s\ndata: %s\n\n", event.ID, event.Type, raw)
				if hint {
					seen[key] = true
				}
			}
		}
		if i == 31 {
			break
		}
		select {
		case event = <-events:
		case <-window.C:
			break batch
		}
	}
	if overflow.Swap(false) {
		frames.WriteString(realtimeResyncFrame)
	}
	return frames.String()
}

// Events and heartbeats compare the live session with its account. Heartbeats
// additionally bypass denial hints so database outages cannot look healthy.
func (s *Server) realtimeSessionValid(ctx context.Context, claims security.Claims, authoritative bool) bool {
	if claims.Subject <= 0 || claims.SessionID == "" || claims.ExpiresAt <= time.Now().Unix() {
		return false
	}
	checkCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var userID int64
	var err error
	if authoritative {
		userID, err = readSessionSubject(checkCtx, s.db, claims, false, nil)
	} else {
		userID, err = s.resolveSessionSubject(checkCtx, claims, nil)
	}
	return err == nil && userID == claims.Subject
}

func (s *Server) publishRealtimeUser(userID int64, eventType string, data any) {
	broadcastID, err := secureHex(12)
	if err != nil || s.realtimeOriginID() == "" {
		return
	}
	event := realtimeEvent{ID: broadcastID, Type: eventType, Data: data, Origin: s.realtimeOriginID()}
	s.realtime.publish(userID, event)
	publishUserBroadcast(s.queue, userID, event)
}

var broadcastDisabled, broadcastTimedOut, broadcastFailed atomic.Uint64

func publishUserBroadcast(client *queue.Client, userID int64, event realtimeEvent) {
	if client == nil {
		broadcastDisabled.Add(1)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	err := client.PublishBroadcast(ctx, "user."+strconv.FormatInt(userID, 10), event)
	switch {
	case err == nil:
	case errors.Is(err, context.DeadlineExceeded):
		broadcastTimedOut.Add(1)
	case errors.Is(err, queue.ErrTaskDisabled), errors.Is(err, queue.ErrUnavailable) && !client.Status().Realtime:
		broadcastDisabled.Add(1)
	default:
		broadcastFailed.Add(1)
	}
}

func (s *Server) realtimeOriginID() string {
	s.realtimeOriginOnce.Do(func() {
		if s.realtimeOrigin == "" {
			origin, err := secureHex(16)
			if err == nil {
				s.realtimeOrigin = origin
			}
		}
	})
	return s.realtimeOrigin
}

func (s *Server) subscribeRealtimeBroadcast() {
	if s.queue == nil {
		return
	}
	// Register the definition even while realtime or NATS is disabled. The
	// queue client retains it and stages the subscription on a later successful
	// runtime reconfiguration or automatic startup recovery.
	err := s.queue.SubscribeBroadcast("user.*", func(_ context.Context, subject string, raw []byte) {
		parts := strings.Split(subject, ".")
		if len(parts) == 0 {
			return
		}
		userID, err := strconv.ParseInt(parts[len(parts)-1], 10, 64)
		if err != nil {
			return
		}
		var event realtimeEvent
		if json.Unmarshal(raw, &event) == nil {
			if event.Origin != "" && event.Origin == s.realtimeOriginID() {
				return
			}
			s.realtime.publish(userID, event)
		}
	})
	if err != nil && !errors.Is(err, queue.ErrTaskDisabled) {
		slog.Warn("realtime broadcast subscription unavailable; recovery pending", "error", err)
	}
}

type realtimeHealthStatus struct {
	LocalReady          bool
	BroadcastEnabled    bool
	BroadcastReady      bool
	BroadcastRecovering bool
}

func (s *Server) realtimeHealth(status queue.Status) realtimeHealthStatus {
	return realtimeHealthStatus{
		LocalReady: s.realtime != nil && !s.Draining(), BroadcastEnabled: status.Enabled && status.Realtime,
		BroadcastReady: status.RealtimeReady, BroadcastRecovering: status.Recovering && status.Realtime,
	}
}

func setStreamHeaders(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache, no-transform")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
}
