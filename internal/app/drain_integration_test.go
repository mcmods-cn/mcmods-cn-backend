package app

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"

	"mcmods-cn-backend/internal/config"
	"mcmods-cn-backend/internal/httpapi"
	"mcmods-cn-backend/internal/lifecycle"
	"mcmods-cn-backend/internal/querycache"
	"mcmods-cn-backend/internal/queue"
)

func TestDrainPreservesHTTPTaskAndWorkerUntilCompletion(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	services, stop := context.WithCancel(ctx)
	defer stop()
	work, cancelWork := context.WithCancel(services)
	defer cancelWork()
	redis := miniredis.RunT(t)
	cfg := config.Config{Redis: config.RedisConfig{Enabled: true, Addr: redis.Addr()}}
	cache := querycache.New(cfg.Redis)
	defer cache.Close()
	q := queue.New(services, cfg.NATS)
	defer q.Close()
	r := &applicationRuntime{api: httpapi.NewProbeServer(cfg), cache: cache, queue: q, workers: lifecycle.New(1, 1, nil), cancelServices: stop, cancelWorkers: cancelWork}
	claimed, release := make(chan string, 3), make(chan struct{})
	finished := make(chan error, 3)
	run := func(name string, ctx context.Context) error {
		claimed <- name
		select {
		case <-release:
			return cache.Ping(ctx)
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	r.workers.Register("controlled", func(ctx context.Context) error {
		lifecycle.Go(ctx, func() { finished <- run("worker", ctx) })
		return nil
	})
	if err := r.workers.Start(work); err != nil {
		t.Fatal(err)
	}
	go func() {
		finished <- q.RunTask(work, "ai", func(ctx context.Context) error { return run("queue", ctx) })
	}()
	h := newAvailabilityHandler(cfg)
	h.completeInitialization(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		finished <- run("http", req.Context())
		w.WriteHeader(204)
	}))
	srv := httptest.NewServer(h)
	defer srv.Close()
	response := make(chan error, 1)
	go func() {
		resp, err := srv.Client().Get(srv.URL + "/operation")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode != 204 {
				err = errors.New("request rejected")
			}
		}
		response <- err
	}()
	for range 3 {
		select {
		case <-claimed:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	drained := make(chan error, 1)
	go func() { drained <- drain(ctx, h, srv.Config, r) }()
	for !r.api.Draining() {
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(time.Millisecond):
		}
	}
	r.stopClaim()
	if err := q.RunTask(ctx, "ai", func(context.Context) error { return nil }); !errors.Is(err, queue.ErrTaskDisabled) {
		t.Fatalf("accepted task after stop: %v", err)
	}
	for path, want := range map[string]int{"/live": 200, "/ready": 503, "/operation": 503} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Code != want {
			t.Errorf("%s during drain: %d", path, w.Code)
		}
	}
	select {
	case err := <-finished:
		t.Fatalf("early cancellation: %v", err)
	default:
	}
	close(release)
	if err := <-drained; err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if err := <-finished; err != nil {
			t.Error(err)
		}
	}
	if err := <-response; err != nil {
		t.Error(err)
	}
	if err := cache.Ping(ctx); err == nil || services.Err() == nil {
		t.Fatal("dependencies still open after drain")
	}
}

func TestDrainDeadlineForcesSlowTask(t *testing.T) {
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	work, cancel := context.WithCancel(ctx)
	defer cancel()
	q := queue.New(ctx, config.NATSConfig{})
	defer q.Close()
	r := &applicationRuntime{queue: q, cancelServices: stop, cancelWorkers: cancel}
	started, done := make(chan struct{}), make(chan error, 1)
	go func() {
		done <- q.RunTask(work, "ai", func(task context.Context) error { close(started); <-task.Done(); return task.Err() })
	}()
	<-started
	r.stopClaim()
	deadline, end := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer end()
	if err := r.close(deadline); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("forced shutdown returned %v", err)
	}
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("task still running after deadline")
	}
}
