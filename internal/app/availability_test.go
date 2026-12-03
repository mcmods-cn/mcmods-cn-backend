package app

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"mcmods-cn-backend/internal/config"
	"mcmods-cn-backend/internal/httpapi"
)

func TestAvailabilityHandlerServesReadinessDuringStartup(t *testing.T) {
	handler := newAvailabilityHandler(config.Config{Env: "test", FrontendOrigin: "https://frontend.example"})
	request := httptest.NewRequest(http.MethodGet, "/ready", nil)
	request.Header.Set("Origin", "https://frontend.example")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("startup readiness status = %d, want %d", response.Code, http.StatusServiceUnavailable)
	}
	if got := response.Header().Get("Access-Control-Allow-Origin"); got != "https://frontend.example" {
		t.Fatalf("readiness CORS origin = %q", got)
	}
	if got := response.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("readiness cache policy = %q", got)
	}
	var envelope struct {
		Data  runtimeHealthSnapshot `json:"data"`
		Error string                `json:"error"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &envelope); err != nil {
		t.Fatal(err)
	}
	if envelope.Data.Ready || envelope.Data.Status != "error" || len(envelope.Data.Issues) != 1 {
		t.Fatalf("unexpected startup readiness payload: %+v", envelope.Data)
	}
	if envelope.Error != availabilityErrorMessage {
		t.Fatalf("startup readiness error = %q", envelope.Error)
	}
}

func TestAvailabilityHandlerGatesTrafficAndRecovers(t *testing.T) {
	forwarded := 0
	handler := newAvailabilityHandler(config.Config{Env: "test"})
	handler.reportIssue("redis", "redis_required_unavailable", "required cache service is unavailable")
	handler.reportIssue("nats", "nats_configuration_unavailable", "queue settings are unavailable")
	handler.completeInitialization(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		forwarded++
		w.WriteHeader(http.StatusNoContent)
	}))

	request := httptest.NewRequest(http.MethodGet, "/api/v1/mods", nil)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusNoContent || forwarded != 1 {
		t.Fatalf("ready request status=%d forwarded=%d", response.Code, forwarded)
	}

	handler.reportIssue("database", "database_unavailable", "database is unavailable")
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusServiceUnavailable || forwarded != 1 {
		t.Fatalf("degraded request status=%d forwarded=%d", response.Code, forwarded)
	}
	if got := response.Header().Get("Retry-After"); got != "5" {
		t.Fatalf("Retry-After = %q", got)
	}

	handler.resolveIssue("database")
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusNoContent || forwarded != 2 {
		t.Fatalf("recovered request status=%d forwarded=%d", response.Code, forwarded)
	}
}

func TestRuntimeRetryDelayIsBounded(t *testing.T) {
	tests := []struct {
		attempt int
		want    time.Duration
	}{{1, 2 * time.Second}, {2, 4 * time.Second}, {3, 8 * time.Second}, {5, 30 * time.Second}, {20, 30 * time.Second}}
	for _, test := range tests {
		if got := runtimeRetryDelay(test.attempt); got != test.want {
			t.Errorf("runtimeRetryDelay(%d) = %s, want %s", test.attempt, got, test.want)
		}
	}
}

func TestAvailabilityCORSFollowsReadyServer(t *testing.T) {
	cfg := config.Config{FrontendOrigin: "https://frontend.example"}
	h := newAvailabilityHandler(cfg)
	ready := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		httpapi.SetCORSHeaders(w.Header(), r.Header.Get("Origin"), cfg.FrontendOrigin)
		w.WriteHeader(http.StatusNoContent)
	})
	for _, phase := range []string{"startup", "ready", "dependency lost", "recovered"} {
		switch phase {
		case "ready":
			h.completeInitialization(ready)
		case "dependency lost":
			h.reportIssue("database", "database_unavailable", "unavailable")
		case "recovered":
			h.resolveIssue("database")
		}
		for _, origin := range []string{"", cfg.FrontendOrigin, "https://other.example"} {
			for _, method := range []string{http.MethodOptions, http.MethodPost} {
				r := httptest.NewRequest(method, "/api/v1/users/me/economy/transfer", nil)
				r.Header.Set("Origin", origin)
				r.Header.Set("Access-Control-Request-Headers", "x-client-id,idempotency-key,x-anti-abuse-form")
				response := httptest.NewRecorder()
				h.ServeHTTP(response, r)
				want := http.StatusNoContent
				if method == http.MethodPost && (phase == "startup" || phase == "dependency lost") {
					want = http.StatusServiceUnavailable
					if response.Header().Get("Retry-After") != "5" {
						t.Fatalf("%s: missing retry delay", phase)
					}
				}
				headers := response.Header()
				if response.Code != want || headers.Get("Vary") != "Origin" ||
					(headers.Get("Access-Control-Allow-Origin") == cfg.FrontendOrigin) != (origin == cfg.FrontendOrigin) ||
					(headers.Get("Access-Control-Allow-Credentials") == "true") != (origin == cfg.FrontendOrigin) ||
					!strings.Contains(headers.Get("Access-Control-Expose-Headers"), "Retry-After") ||
					!strings.Contains(headers.Get("Access-Control-Expose-Headers"), "X-MCMods-Project-ACL-Version") {
					t.Fatalf("%s %s origin=%q status=%d headers=%v", phase, method, origin, response.Code, headers)
				}
				for _, requested := range strings.Split(r.Header.Get("Access-Control-Request-Headers"), ",") {
					if !strings.Contains(strings.ToLower(headers.Get("Access-Control-Allow-Headers")), requested) {
						t.Fatalf("%s: missing preflight header %s", phase, requested)
					}
				}
			}
		}
	}
}
