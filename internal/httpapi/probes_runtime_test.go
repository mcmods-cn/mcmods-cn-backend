package httpapi

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"mcmods-cn-backend/internal/config"
)

func TestParallelProbeSamplesSingleFlightExpiryAndRecovery(t *testing.T) {
	s := &Server{cfg: config.Config{Redis: config.RedisConfig{Enabled: true, Required: true}}}
	ok := func(context.Context) error { return nil }
	s.sample(t.Context(), ok, ok)
	if !s.DependenciesReady() {
		t.Fatal("first verified sample unavailable")
	}
	entered := make(chan struct{}, 2)
	release, done := make(chan struct{}), make(chan struct{})
	blocked := func(ctx context.Context) error {
		entered <- struct{}{}
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	go func() { s.sample(t.Context(), blocked, blocked); close(done) }()
	for range 2 {
		select {
		case <-entered:
		case <-time.After(time.Second):
			t.Fatal("dependencies not sampled concurrently")
		}
	}
	s.sample(t.Context(), ok, ok)
	if s.health.pg.checks.Load() != 2 {
		t.Fatal("overlapping sampler")
	}
	for range 10 {
		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest("GET", "/ready", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("ready while sampling: %d", w.Code)
		}
	}
	close(release)
	<-done
	s.health.current.Store(&dependencySample{at: time.Now().Add(-probeExpiry), postgres: true, redis: true, consecutive: 2})
	if s.DependenciesReady() {
		t.Fatal("accepted a stale sample")
	}
	for _, want := range []bool{false, true} {
		s.sample(t.Context(), ok, ok)
		if s.DependenciesReady() != want {
			t.Fatal("recovery needs consecutive fresh samples")
		}
	}
	timeout := func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }
	s.sample(t.Context(), ok, timeout)
	if s.DependenciesReady() || s.health.redis.slow.Load() != 1 || s.health.pg.slow.Load() != 0 {
		t.Fatal(s.HealthMetrics())
	}
	s.cfg.Redis.Required = false
	fail := func(context.Context) error { return errors.New("offline") }
	s.sample(t.Context(), ok, fail)
	s.sample(t.Context(), ok, fail)
	if !s.DependenciesReady() {
		t.Fatal("optional Redis gated traffic")
	}
	s.sample(t.Context(), fail, ok)
	if s.DependenciesReady() {
		t.Fatal("primary failure did not gate traffic")
	}
}

func TestProviderBreakerSlowOriginAndSingleTrial(t *testing.T) {
	now := time.Now()
	b := providerBreakers{now: func() time.Time { return now }, origins: map[string]*providerCircuit{}}
	const host = "https://example.invalid"
	late, err := b.begin(host)
	if err != nil {
		t.Fatal(err)
	}
	for range providerFailures {
		finish, err := b.begin(host)
		if err != nil {
			t.Fatal(err)
		}
		now = now.Add(providerSlow)
		finish(false, false)
	}
	late(false, false)
	if _, err = b.begin(host); !errors.Is(err, errProviderCoolingDown) {
		t.Fatal("slow provider allowed")
	}
	other, err := b.begin("https://another.invalid")
	if err != nil {
		t.Fatal(err)
	}
	other(false, false)
	now = now.Add(providerCooldown)
	trial, err := b.begin(host)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = b.begin(host); !errors.Is(err, errProviderCoolingDown) {
		t.Fatal("concurrent half-open trial")
	}
	trial(false, false)
	finish, err := b.begin(host)
	if err != nil {
		t.Fatal(err)
	}
	finish(false, false)
}

func TestHungOptionalRedisDoesNotBlockPrimaryOrSpawnMoreChecks(t *testing.T) {
	s := &Server{cfg: config.Config{Redis: config.RedisConfig{Enabled: true}}}
	ok := func(context.Context) error { return nil }
	unblock := make(chan struct{})
	defer func() { close(unblock); s.health.operations.Wait() }()
	hung := func(context.Context) error { <-unblock; return nil }
	for range 3 {
		s.sample(t.Context(), ok, hung)
	}
	if !s.DependenciesReady() || s.health.pg.checks.Load() != 3 || s.health.redis.checks.Load() != 1 || s.health.redis.slow.Load() != 1 {
		t.Fatal(s.HealthMetrics())
	}
}
