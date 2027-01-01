package httpapi

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"mcmods-cn-backend/internal/config"
)

func TestCORSPreflightAllowsWriteRequestHeaders(t *testing.T) {
	t.Parallel()

	server := &Server{cfg: config.Config{FrontendOrigin: "http://localhost:3000"}}
	nextCalled := false
	handler := server.cors(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		nextCalled = true
	}))

	request := httptest.NewRequest(http.MethodOptions, "/api/v1/comment-targets/recipe_type/puzsju8dk/comments", nil)
	request.Header.Set("Origin", "http://localhost:3000")
	request.Header.Set("Access-Control-Request-Method", http.MethodPost)
	request.Header.Set("Access-Control-Request-Headers", "authorization,content-type,idempotency-key")
	response := httptest.NewRecorder()

	handler.ServeHTTP(response, request)

	if response.Code != http.StatusNoContent {
		t.Fatalf("expected status %d, got %d", http.StatusNoContent, response.Code)
	}
	if nextCalled {
		t.Fatal("preflight request reached the application handler")
	}
	if got := response.Header().Get("Access-Control-Allow-Origin"); got != "http://localhost:3000" {
		t.Fatalf("unexpected allowed origin %q", got)
	}
	if got := response.Header().Get("Access-Control-Allow-Credentials"); got != "true" {
		t.Fatalf("unexpected credentials setting %q", got)
	}

	allowedHeaders := make(map[string]bool)
	for _, header := range strings.Split(response.Header().Get("Access-Control-Allow-Headers"), ",") {
		allowedHeaders[strings.ToLower(strings.TrimSpace(header))] = true
	}
	for _, required := range []string{"authorization", "content-type", "idempotency-key"} {
		if !allowedHeaders[required] {
			t.Errorf("required header %q is not allowed; got %q", required, response.Header().Get("Access-Control-Allow-Headers"))
		}
	}
}

func TestCORSPreflightAllowsUploadRelay(t *testing.T) {
	t.Parallel()

	const origin = "https://www.example.test"
	server := &Server{cfg: config.Config{FrontendOrigin: origin}}
	handler := server.cors(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Fatal("preflight reached the upload handler")
	}))
	for _, path := range []string{"/api/v1/blueprints/uploads/content", "/api/v1/mods/mekanism/catalog-imports/uploads/content"} {
		req := httptest.NewRequest(http.MethodOptions, path, nil)
		req.Header.Set("Origin", origin)
		req.Header.Set("Access-Control-Request-Method", http.MethodPut)
		req.Header.Set("Access-Control-Request-Headers", "content-type,x-upload-ticket")
		res := httptest.NewRecorder()
		handler.ServeHTTP(res, req)
		h := res.Header()
		if res.Code != http.StatusNoContent || h.Get("Access-Control-Allow-Origin") != origin || h.Get("Access-Control-Allow-Credentials") != "true" {
			t.Fatalf("%s: credentialed preflight rejected", path)
		}
		for name, required := range map[string][]string{
			"Access-Control-Allow-Methods": {http.MethodPut},
			"Access-Control-Allow-Headers": {"content-type", "x-upload-ticket"},
		} {
			tokens := "," + strings.ToLower(strings.ReplaceAll(h.Get(name), " ", "")) + ","
			for _, token := range required {
				if !strings.Contains(tokens, ","+strings.ToLower(token)+",") {
					t.Errorf("%s: %s missing %q", path, name, token)
				}
			}
		}
	}
}

func TestCORSExposesBackendResponseMarker(t *testing.T) {
	t.Parallel()

	server := &Server{cfg: config.Config{FrontendOrigin: "http://localhost:3000"}}
	handler := server.cors(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusServiceUnavailable, "optional dependency unavailable")
	}))
	request := httptest.NewRequest(http.MethodGet, "/api/v1/example", nil)
	request.Header.Set("Origin", "http://localhost:3000")
	response := httptest.NewRecorder()

	handler.ServeHTTP(response, request)

	if got := response.Header().Get(backendResponseHeader); got != "1" {
		t.Fatalf("backend response marker = %q, want 1", got)
	}
	exposed := make(map[string]bool)
	for _, header := range strings.Split(response.Header().Get("Access-Control-Expose-Headers"), ",") {
		exposed[strings.ToLower(strings.TrimSpace(header))] = true
	}
	for _, required := range []string{backendResponseHeader, authStateHeader, permissionVersionHeader, rbacVersionHeader, projectACLVersionHeader, "X-Has-More", "X-Next-Cursor"} {
		if !exposed[strings.ToLower(required)] {
			t.Fatalf("response header %q is not exposed to browsers; got %q", required, response.Header().Get("Access-Control-Expose-Headers"))
		}
	}
}
