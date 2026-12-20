package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"mcmods-cn-backend/internal/config"
	"mcmods-cn-backend/internal/httpapi"
)

func TestMain(m *testing.M) { os.Exit(config.RunIntegrationTests(m)) }

func TestProbeChainBypassesBusinessHandler(t *testing.T) {
	cfg := config.Config{Env: "test", FrontendOrigin: "https://app.example"}
	h := newAvailabilityHandler(cfg)
	request := func(method, path string, want int) {
		t.Helper()
		w := httptest.NewRecorder()
		r := httptest.NewRequest(method, path, nil)
		r.Header.Set("Origin", cfg.FrontendOrigin)
		r.Header.Set("User-Agent", "Googlebot/2.1")
		h.ServeHTTP(w, r)
		if w.Code != want || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Access-Control-Allow-Origin") != cfg.FrontendOrigin {
			t.Fatalf("%s %s status=%d headers=%v", method, path, w.Code, w.Header())
		}
		if method == "GET" && !json.Valid(w.Body.Bytes()) || method == "HEAD" && w.Body.Len() != 0 {
			t.Fatalf("invalid probe body %q", w.Body.String())
		}
		if want == 503 && w.Header().Get("Retry-After") == "" {
			t.Fatal("missing retry interval")
		}
	}
	for _, phase := range []string{"startup", "no-sample", "unavailable", "drain"} {
		ready := 503
		switch phase {
		case "no-sample":
			h.completeInitialization(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				t.Fatalf("probe reached business handler: %s", r.URL.Path)
			}))
			// A handler without a dependency sample must stay out of rotation.
		case "unavailable":
			api := httpapi.NewServer(t.Context(), cfg, nil, nil, nil, nil, nil)
			t.Cleanup(func() {
				if err := api.Shutdown(context.Background()); err != nil {
					t.Error(err)
				}
			})
			h.completeInitialization(api)
		case "drain":
			h.reportIssue("shutdown", "draining", "stopping")
		}
		for path, want := range map[string]int{"/live": 200, "/ready": ready} {
			request("GET", path+"?x=1", want)
			request("HEAD", path, want)
			request("OPTIONS", path, 204)
			request("POST", path, 405)
		}
	}
	_, handler := h.snapshot()
	metrics := handler.(*httpapi.Server).HealthMetrics()
	if metrics["databasePings"] != uint64(0) || metrics["liveRequests"] != uint64(4) || metrics["readyRequests"] != uint64(4) {
		t.Fatalf("probe metrics: %v", metrics)
	}
	h.completeInitialization(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(418) }))
	for _, path := range []string{"/live/", "/readyz", "/READY", "/health"} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Code != 418 {
			t.Errorf("non-exact probe %s was intercepted", path)
		}
	}
}

func TestRetryJitter(t *testing.T) {
	cap := runtimeRetryDelay(100)
	seen := map[time.Duration]bool{}
	for range 20 {
		d := jitterRetry(cap)
		if d < cap/2 || d > cap {
			t.Fatalf("retry out of bounds %v", d)
		}
		seen[d] = true
	}
	if len(seen) < 2 {
		t.Fatal("retry jitter is constant")
	}
}

func TestHealthyOuterChainAndSharedOutageIntegration(t *testing.T) {
	cfg, redis := integrationRuntimeConfig(t, "api")
	ctx, signal := context.WithCancel(t.Context())
	defer signal()
	r, err := initializeApplicationRuntime(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	signal()
	defer func() {
		r.stopClaim()
		shutdown, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		if err := r.close(shutdown); err != nil {
			t.Error(err)
		}
	}()
	h := newAvailabilityHandler(cfg)
	h.completeInitialization(r.api)
	check := func(path string, want int) {
		t.Helper()
		req := httptest.NewRequest("GET", path, nil)
		req.Header.Set("User-Agent", "Googlebot/2.1")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("%s status=%d body=%s", path, w.Code, w.Body.String())
		}
	}
	before := r.api.HealthMetrics()["databasePings"]
	for range 50 {
		check("/ready", 200)
		check("/live", 200)
	}
	if r.api.HealthMetrics()["databasePings"] != before || r.api.HealthMetrics()["readyRequests"] != uint64(50) {
		t.Fatalf("unexpected sampler metrics %v", r.api.HealthMetrics())
	}
	if r.workerDB != nil || r.canClaim() {
		t.Fatal("API process created a worker pool or can claim")
	}
	redis.Close()
	r.api.SampleDependencies(t.Context())
	check("/live", 200)
	check("/ready", 503)
	check("/api/v1/reports/reasons", 503)
	if err = redis.Restart(); err != nil {
		t.Fatal(err)
	}
	for range 4 {
		r.api.SampleDependencies(t.Context())
		if r.api.DependenciesReady() {
			break
		}
	}
	check("/ready", 200)
}
