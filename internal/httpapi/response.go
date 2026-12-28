package httpapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"sync/atomic"

	"mcmods-cn-backend/internal/querycache"
)

const maxJSONRequestBodyBytes = int64(8 << 20)
const maxCatalogResponseBytes = 2 << 20

const backendResponseHeader = "X-MCMods-API-Response"

type apiResponse struct {
	Data       any    `json:"data,omitempty"`
	Error      string `json:"error,omitempty"`
	Code       string `json:"code,omitempty"`
	RetryAfter int    `json:"retryAfter,omitempty"`
	Details    any    `json:"details,omitempty"`
}

func writeJSON(w http.ResponseWriter, status int, data any) {
	writeEnvelope(w, status, apiResponse{Data: data})
}

var responseEncodeFailures, responseWriteFailures, requestPanics, presenceSnapshotFailures atomic.Uint64

func writeEnvelope(w http.ResponseWriter, status int, value apiResponse) {
	payload, err := json.Marshal(value)
	if err != nil {
		responseEncodeFailures.Add(1)
		status = http.StatusInternalServerError
		w.Header().Del("Retry-After")
		w.Header().Set("Cache-Control", "private, no-store")
		payload = []byte(`{"error":"failed to encode response","code":"internal_error"}`)
	}
	writeJSONBytes(w, status, append(payload, '\n'))
}

func writeJSONBytes(w http.ResponseWriter, status int, payload []byte) {
	markBackendResponse(w)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if status != http.StatusNoContent && status != http.StatusNotModified {
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
	}
	w.WriteHeader(status)
	if status == http.StatusNoContent || status == http.StatusNotModified {
		return
	}
	if n, err := w.Write(payload); err != nil || n != len(payload) {
		responseWriteFailures.Add(1)
	}
}

// writeBoundedCatalogJSON marshals before writing so an oversized catalog page
// cannot escape as a partial 200 response. Catalog card DTOs and their nested
// row caps keep the allocation that precedes this final invariant bounded.
func writeBoundedCatalogJSON(w http.ResponseWriter, data any) bool {
	return writeSizeCheckedResponse(w, data, maxCatalogResponseBytes, false)
}
func writeLimitedPage(w http.ResponseWriter, data any, budget int) bool {
	return writeSizeCheckedResponse(w, data, budget, true)
}
func writeSizeCheckedResponse(w http.ResponseWriter, data any, budget int, adjustable bool) bool {
	payload, err := json.Marshal(apiResponse{Data: data})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to encode catalog response")
		return false
	}
	if len(payload) > budget {
		if !adjustable {
			writeError(w, 500, "catalog response exceeds byte budget")
			return false
		}
		writeAPIError(w, 422, "PAGE_TOO_LARGE", "response exceeds byte budget, reduce the page size or expansion", 0, map[string]int{"maxBytes": budget})
		return false
	}
	writeJSONBytes(w, http.StatusOK, payload)
	return true
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeAPIError(w, status, "", message, 0, nil)
}

var rateLimitRejected atomic.Uint64

func writeRateLimitError(w http.ResponseWriter, limit querycache.RateLimitResult, code, message string) {
	w.Header().Set("Cache-Control", "no-store")
	retry := max(1, antiAbuseRetryAfterSeconds(limit.RetryAfter))
	if limit.Unavailable {
		writeAPIError(w, http.StatusServiceUnavailable, "rate_limit_unavailable", "rate limit service temporarily unavailable", retry, nil)
		return
	}
	rateLimitRejected.Add(1)
	writeAPIError(w, http.StatusTooManyRequests, code, message, retry, nil)
}

func writeAPIError(w http.ResponseWriter, status int, code, message string, retryAfter int, details any) {
	if code == "" {
		code = fmt.Sprintf("HTTP_%d", status)
	}
	if retryAfter > 0 {
		w.Header().Set("Retry-After", fmt.Sprintf("%d", retryAfter))
	}
	writeEnvelope(w, status, apiResponse{Error: message, Code: code, RetryAfter: retryAfter, Details: details})
}

func markBackendResponse(w http.ResponseWriter) {
	w.Header().Set(backendResponseHeader, "1")
}

func decodeJSON(r *http.Request, target any) error {
	limited := &io.LimitedReader{R: r.Body, N: maxJSONRequestBodyBytes + 1}
	decoder := json.NewDecoder(limited)
	if _, ok := target.(*catalogRecipeEdit); ok {
		decoder.UseNumber()
	}
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	if limited.N <= 0 {
		return fmt.Errorf("JSON request exceeds %d bytes", maxJSONRequestBodyBytes)
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		if err == nil {
			return errors.New("request body must contain one JSON value")
		}
		return err
	}
	if limited.N <= 0 {
		return fmt.Errorf("JSON request exceeds %d bytes", maxJSONRequestBodyBytes)
	}
	return nil
}
