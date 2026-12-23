package httpapi

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"mcmods-cn-backend/internal/lifecycle"
	"mcmods-cn-backend/internal/querycache"
)

type unreadReconcileRequest struct {
	UserIDs []string `json:"userIds"`
}

const unreadReconcileMaxSampleSize = 16

func StartUnreadReconciliation(ctx context.Context, db *pgxpool.Pool, cache *querycache.Cache, enabled bool, interval time.Duration, batchSize int) {
	if !enabled || db == nil || cache == nil || interval <= 0 || batchSize <= 0 {
		return
	}
	lifecycle.Go(ctx, func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-lifecycle.Stopping(ctx):
				return
			case <-ticker.C:
				lifecycle.Run(ctx, func() {
					sampleSize := min(batchSize, unreadReconcileMaxSampleSize)
					userIDs := cache.UnreadReconciliationCandidates(sampleSize)
					if len(userIDs) == 0 {
						return
					}
					_, _, err := reconcileUnreadUsers(ctx, db, cache, userIDs)
					if err != nil {
						slog.Warn("reconcile unread cache", "module", "unread", "error", err)
					}
				})
			}
		}
	})
}

func reconcileUnreadUsers(ctx context.Context, db *pgxpool.Pool, cache *querycache.Cache, userIDs []int64) (int, int, error) {
	if len(userIDs) == 0 {
		return 0, 0, nil
	}
	items, err := loadUnreadTruth(ctx, db, unreadTruthInternalUsersSQL, userIDs)
	if err != nil {
		return 0, 0, err
	}
	processed, drifts := 0, 0
	for _, result := range reconcileUnreadItems(ctx, cache, items) {
		if result.Err != nil {
			err = errors.Join(err, result.Err)
			continue
		}
		processed++
		if result.Drifted {
			drifts++
		}
	}
	return processed, drifts, err
}

func reconcileUnreadItems(ctx context.Context, cache *querycache.Cache, items []unreadTruthItem) map[int64]querycache.UnreadReconciliation {
	facts := make(map[int64]querycache.UnreadSummary, len(items))
	for _, item := range items {
		facts[item.UserID] = item.Summary
	}
	return cache.ReconcileUnreadBatch(ctx, facts)
}

func (s *Server) adminReconcileUnread(w http.ResponseWriter, r *http.Request) {
	var request unreadReconcileRequest
	if decodeJSON(r, &request) != nil || len(request.UserIDs) == 0 || len(request.UserIDs) > 100 {
		writeError(w, http.StatusBadRequest, "between one and 100 user IDs are required")
		return
	}
	for i, v := range request.UserIDs {
		request.UserIDs[i] = strings.ToLower(strings.TrimSpace(v))
	}
	rows, err := s.db.Query(r.Context(), `select id from users where public_id=any($1::text[]) order by id`, request.UserIDs)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load unread truth")
		return
	}
	userIDs := make([]int64, 0, len(request.UserIDs))
	for rows.Next() {
		var userID int64
		if err = rows.Scan(&userID); err != nil {
			rows.Close()
			writeError(w, http.StatusInternalServerError, "failed to decode unread users")
			return
		}
		userIDs = append(userIDs, userID)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		writeError(w, http.StatusInternalServerError, "failed to decode unread users")
		return
	}
	rows.Close()
	truthItems, err := loadUnreadTruth(r.Context(), s.db, unreadTruthAnyInternalUsersSQL, userIDs)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load unread truth")
		return
	}
	items := make([]map[string]any, 0, len(request.UserIDs))
	results := reconcileUnreadItems(r.Context(), s.cache, truthItems)
	byID := make(map[string]unreadTruthItem, len(truthItems))
	for _, truth := range truthItems {
		byID[truth.PublicID] = truth
	}
	for index, id := range request.UserIDs {
		truth, found := byID[id]
		result, executed := results[truth.UserID]
		state := "found"
		switch {
		case !found:
			state = "missing"
		case !executed:
			state = "not_executed"
		case result.Err != nil:
			state = "failed"
		case result.Drifted:
			state = "drifted"
		}
		item := map[string]any{"index": index, "userId": id, "status": state, "found": found, "drifted": result.Drifted, "failed": result.Err != nil}
		if found {
			item["notifications"] = truth.Summary.Notifications
			item["messages"] = truth.Summary.Messages
		}
		items = append(items, item)
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}
