package httpapi

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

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
	users    map[int64]map[chan realtimeEvent]struct{}
	rejected atomic.Uint64
	dropped  atomic.Uint64
}

func newRealtimeHub() *realtimeHub {
	drain, stop := context.WithCancel(context.Background())
	return &realtimeHub{drain: drain, stop: stop, users: make(map[int64]map[chan realtimeEvent]struct{})}
}

func (hub *realtimeHub) subscribe(userID int64) (<-chan realtimeEvent, func()) {
	channel := make(chan realtimeEvent, 32)
	hub.mu.Lock()
	if hub.users[userID] == nil {
		hub.users[userID] = make(map[chan realtimeEvent]struct{})
	}
	hub.users[userID][channel] = struct{}{}
	hub.mu.Unlock()
	return channel, func() {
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
	for channel := range hub.users[userID] {
		select {
		case channel <- event:
		default:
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
	lease, limit := s.cache.AcquireRealtimeLease(r.Context(), claims.Subject, sessionID,
		maxRealtimeConnections, maxRealtimeConnectionsPerUser, maxRealtimeConnectionsPerSession, realtimeLeaseTTL)
	if !limit.Allowed {
		s.realtime.rejected.Add(1)
		writeRateLimitError(w, limit, "REALTIME_CONNECTION_LIMIT", "realtime connection limit reached")
		return
	}
	defer func() {
		release, stopRelease := context.WithTimeout(context.WithoutCancel(stream), time.Second)
		defer stopRelease()
		lease.Release(release)
	}()
	coordinator := s.realtimeLeaseCoordinator()
	admitted, err := coordinator.Acquire(r.Context(), lease.ID(), claims.Subject, sessionID)
	if err != nil {
		writeAPIError(w, http.StatusServiceUnavailable, "", "realtime admission unavailable", 5, nil)
		return
	}
	if !admitted {
		s.realtime.rejected.Add(1)
		writeAPIError(w, http.StatusTooManyRequests, "REALTIME_CONNECTION_LIMIT", "realtime connection limit reached", 30, nil)
		return
	}
	defer coordinator.Release(lease.ID())
	if s.Draining() {
		writeAPIError(w, http.StatusServiceUnavailable, "", "realtime service is draining", 5, nil)
		return
	}
	controller := http.NewResponseController(w)
	if err := controller.SetWriteDeadline(time.Now().Add(realtimeFrameWriteTimeout)); err != nil {
		writeError(w, http.StatusNotImplemented, "streaming requires per-frame write deadlines")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache, no-transform")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	channel, unsubscribe := s.realtime.subscribe(claims.Subject)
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
		case <-heartbeat.C:
			if !s.realtimeSessionValid(r.Context(), claims, true) || !lease.Refresh(r.Context()) || !coordinator.Refresh(r.Context(), lease.ID()) {
				return
			}
			if err := writeFrame(": heartbeat\n\n"); err != nil {
				return
			}
		case event := <-channel:
			if !s.realtimeSessionValid(r.Context(), claims, false) {
				return
			}
			raw, err := json.Marshal(event.Data)
			if err != nil {
				s.realtime.dropped.Add(1)
				continue
			}
			if err = writeFrame("id: %s\nevent: %s\ndata: %s\n\n", event.ID, event.Type, raw); err != nil {
				return
			}
		}
	}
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
	if s.queue != nil {
		_ = s.queue.PublishBroadcast(context.Background(), "user."+strconv.FormatInt(userID, 10), event)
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
