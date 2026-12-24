package app

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"sort"
	"sync"
	"time"

	"mcmods-cn-backend/internal/config"
	"mcmods-cn-backend/internal/httpapi"
)

const availabilityErrorMessage = "backend service is temporarily unavailable"

type runtimeHealthIssue struct {
	Component string    `json:"component"`
	Code      string    `json:"code"`
	Message   string    `json:"message"`
	Since     time.Time `json:"since"`
}

type runtimeHealthSnapshot struct {
	Ready   bool                 `json:"ready"`
	Status  string               `json:"status"`
	App     string               `json:"app"`
	Env     string               `json:"env"`
	Issues  []runtimeHealthIssue `json:"issues"`
	Checked time.Time            `json:"checkedAt"`
}

type availabilityHandler struct {
	cfg            config.Config
	startup        *httpapi.Server
	requests       sync.WaitGroup
	cancelRequests context.CancelFunc

	mu      sync.RWMutex
	handler http.Handler
	issues  map[string]runtimeHealthIssue
}

func newAvailabilityHandler(cfg config.Config) *availabilityHandler {
	handler := &availabilityHandler{cfg: cfg, startup: httpapi.NewProbeServer(cfg), issues: make(map[string]runtimeHealthIssue)}
	handler.reportIssue("startup", "backend_initializing", "backend dependencies are initializing")
	return handler
}

// Publish the business handler only after all required registrations succeed.
func (h *availabilityHandler) completeInitialization(handler http.Handler) {
	h.mu.Lock()
	h.handler = handler
	clear(h.issues)
	h.mu.Unlock()
}

func (h *availabilityHandler) reportIssue(component, code, message string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if current, ok := h.issues[component]; ok && current.Code == code && current.Message == message {
		return
	}
	h.issues[component] = runtimeHealthIssue{
		Component: component,
		Code:      code,
		Message:   message,
		Since:     time.Now().UTC(),
	}
}

func (h *availabilityHandler) resolveIssue(component string) {
	h.mu.Lock()
	delete(h.issues, component)
	h.mu.Unlock()
}

func (h *availabilityHandler) snapshot() (runtimeHealthSnapshot, http.Handler) {
	h.mu.RLock()
	issues := make([]runtimeHealthIssue, 0, len(h.issues))
	for _, issue := range h.issues {
		issues = append(issues, issue)
	}
	handler := h.handler
	h.mu.RUnlock()
	sort.Slice(issues, func(left, right int) bool { return issues[left].Component < issues[right].Component })
	ready := handler != nil && len(issues) == 0
	status := "ok"
	if !ready {
		status = "error"
	}
	return runtimeHealthSnapshot{
		Ready: ready, Status: status, App: "mcmods-cn-backend", Env: h.cfg.Env,
		Issues: issues, Checked: time.Now().UTC(),
	}, handler
}

func (h *availabilityHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	snapshot, handler := h.snapshot()
	api, _ := handler.(*httpapi.Server)
	if httpapi.IsProbe(r) {
		responder := api
		if responder == nil {
			responder = h.startup
		}
		var unavailable []byte
		if !snapshot.Ready && r.URL.Path == "/ready" {
			var err error
			unavailable, err = json.Marshal(map[string]any{"error": availabilityErrorMessage, "data": snapshot})
			if err != nil {
				log.Printf("encode readiness status: %v", err)
				unavailable = []byte(`{"error":"backend service is temporarily unavailable"}`)
			}
		}
		responder.ServeProbe(w, r, unavailable)
		return
	}
	if !h.cfg.HasAPI() {
		http.NotFound(w, r)
		return
	}
	if snapshot.Ready && (api == nil || api.DependenciesReady() && !api.Draining()) {
		// Serialize admission with the shutdown issue. No Add can race the
		// coordinator's Wait, even if a request previously saw a healthy snapshot.
		h.mu.RLock()
		_, draining := h.issues["shutdown"]
		if !draining {
			h.requests.Add(1)
		}
		h.mu.RUnlock()
		if !draining {
			defer h.requests.Done()
			handler.ServeHTTP(w, r)
			return
		}
	}

	h.setAvailabilityResponseHeaders(w, r)
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if snapshot.Ready {
		snapshot.Ready = false
		snapshot.Status = "error"
		snapshot.Issues = append(snapshot.Issues, runtimeHealthIssue{Component: "dependencies", Code: "dependency_unavailable", Message: "required dependencies are unavailable", Since: snapshot.Checked})
	}
	w.Header().Set("Retry-After", "5")
	writeAvailabilityJSON(w, http.StatusServiceUnavailable, map[string]any{"error": availabilityErrorMessage, "data": snapshot})
}

func (h *availabilityHandler) setAvailabilityResponseHeaders(w http.ResponseWriter, r *http.Request) {
	httpapi.SetCORSHeaders(w.Header(), r.Header.Get("Origin"), h.cfg.FrontendOrigin)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Referrer-Policy", "strict-origin-when-cross-origin")
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
}

func writeAvailabilityJSON(w http.ResponseWriter, status int, value any) {
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(value); err != nil {
		log.Printf("write availability status: %v", err)
	}
}

// Initialization stops at the first failed dependency. Only this attempt's
// failure belongs to the new probe snapshot.
func (h *availabilityHandler) replaceStartupIssue(component, code, message string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	since := time.Now().UTC()
	if old, ok := h.issues[component]; ok && old.Code == code {
		since = old.Since
	}
	h.issues = map[string]runtimeHealthIssue{component: {Component: component, Code: code, Message: message, Since: since}}
}
