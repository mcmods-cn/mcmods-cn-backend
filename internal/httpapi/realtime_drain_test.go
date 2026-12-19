package httpapi

import (
	"bufio"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"mcmods-cn-backend/internal/config"
	"mcmods-cn-backend/internal/querycache"
	"mcmods-cn-backend/internal/security"
)

func TestSSEDrainReleasesBothLeasesAndRejectsNewStreams(t *testing.T) {
	redis := miniredis.RunT(t)
	cache := querycache.New(config.RedisConfig{Enabled: true, Required: true, RateLimitFailClosed: true, Addr: redis.Addr()})
	defer cache.Close()
	admission := &bug051MiddlewareLeaseCoordinator{}
	s := &Server{realtime: newRealtimeHub(), cache: cache, realtimeAdmission: admission}
	claims := security.Claims{Subject: 42, SessionID: "drain-test", ExpiresAt: time.Now().Add(time.Hour).Unix()}
	exited := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(exited)
		s.realtimeEvents(w, r.WithContext(context.WithValue(r.Context(), claimsContextKey, claims)))
	}))
	defer server.Close()
	response, err := server.Client().Get(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	reader := bufio.NewReader(response.Body)
	line, err := reader.ReadString('\n')
	if err != nil || line != ": connected\n" {
		t.Fatalf("first frame %q %v", line, err)
	}
	if len(redis.Keys()) != 3 {
		t.Fatalf("missing Redis leases: %v", redis.Keys())
	}
	s.BeginDrain()
	s.BeginDrain()
	select {
	case <-exited:
	case <-time.After(time.Second):
		t.Fatal("SSE did not stop on drain")
	}
	if _, err = io.ReadAll(reader); err != nil {
		t.Fatal(err)
	}
	if n, _ := s.realtime.connectionCount(); n != 0 || len(redis.Keys()) != 0 || admission.releasedID == "" || admission.acquiredID != admission.releasedID {
		t.Fatal("subscriptions or admission leases retained")
	}
	w := httptest.NewRecorder()
	s.realtimeEvents(w, httptest.NewRequest("GET", "/", nil))
	if w.Code != 503 || w.Header().Get("Retry-After") == "" || len(redis.Keys()) != 0 {
		t.Fatalf("post-drain admission: %d", w.Code)
	}
}
