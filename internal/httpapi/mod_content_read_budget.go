package httpapi

import (
	"fmt"
	"net/http"
	"time"
)

func (s *Server) allowModContentRead(w http.ResponseWriter, r *http.Request, scope string, anonymousLimit int) bool {
	return s.allowExpensiveRead(w, r, scope, anonymousLimit, "MOD_CONTENT_READ_RATE_LIMIT", "mod content read rate exceeded")
}

func (s *Server) allowExpensiveRead(w http.ResponseWriter, r *http.Request, scope string, anonymousLimit int, code, message string) bool {
	if s.antiAbuse == nil || !s.antiAbuse.Enabled() {
		return true
	}
	claims := currentClaims(r)
	identity := s.requestClientLocation(r).IP
	limit := anonymousLimit
	if claims.Subject > 0 {
		identity += fmt.Sprintf(":user:%d", claims.Subject)
		limit *= 2
	}
	result := s.antiAbuse.ExpensiveReadLimit(r.Context(), scope, identity, limit, time.Minute)
	if result.Allowed {
		return true
	}
	writeRateLimitError(w, result, code, message)
	return false
}
