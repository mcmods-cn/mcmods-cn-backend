package httpapi

import (
	"context"
	"net/http"
	"time"

	"mcmods-cn-backend/internal/activity"
)

func (s *Server) activityIngestionStatus(w http.ResponseWriter, r *http.Request) {
	if s.activity == nil {
		writeJSON(w, http.StatusOK, map[string]any{"status": "disabled", "degraded": false, "backlogged": false})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	snapshot := s.activity.Snapshot(ctx)
	status, degraded, backlogged := activityIngestionHealth(snapshot, time.Now())
	writeJSON(w, http.StatusOK, map[string]any{"status": status, "ingestion": snapshot, "degraded": degraded, "backlogged": backlogged})
}

func activityIngestionHealth(snapshot activity.Snapshot, now time.Time) (string, bool, bool) {
	status := "healthy"
	degraded := snapshot.BacklogQueryError != "" || snapshot.LastError != ""
	backlogged := snapshot.OldestDurableAt != nil && now.Sub(*snapshot.OldestDurableAt) > 5*time.Minute
	if degraded {
		status = "degraded"
	} else if backlogged {
		status = "backlogged"
	}
	return status, degraded, backlogged
}
