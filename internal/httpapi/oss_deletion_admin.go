package httpapi

import (
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

const ossDeletionProjection = `select public_id,(select public_id from oss_files where id=oss_file_id),bucket,object_key,reason,status,attempts,max_attempts,
		failure_class,left(last_error,1000),created_at,updated_at,deleted_at,dead_at,replay_count,last_replayed_at,(select public_id from users where id=last_replayed_by),id,next_attempt_at,raw_hold_reason,outcome from oss_object_deletion_outbox`
const ossDeletionReplaySQL = `update oss_object_deletion_outbox set status='pending',attempts=0,next_attempt_at=now(),
		locked_at=null,raw_hold_reason='',outcome='',locked_by='',last_error='',failure_class='',dead_at=null,deleted_at=null,
		replay_count=replay_count+1,last_replayed_at=now(),last_replayed_by=$2,updated_at=now()
		where id=$1 and status='dead'`

func ossDeletionPageQuery(status string, limit int) (string, []any) {
	page := ossQueuePage{status: status, limit: limit}
	return page.query(ossDeletionProjection)
}

func (s *Server) adminOSSDeletionJobs(w http.ResponseWriter, r *http.Request) {
	status := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("status")))
	if status == "" {
		status = "dead"
	}
	if !stringSet("pending", "processing", "completed", "dead")[status] {
		writeError(w, http.StatusBadRequest, "invalid OSS deletion status")
		return
	}
	const projection = ossDeletionProjection
	page, ok := parseOSSQueuePage(w, r, "deletion", status)
	if !ok {
		return
	}
	limit := page.limit
	query, args := page.query(projection)
	rows, err := s.db.Query(r.Context(), query, args...)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load OSS deletion jobs")
		return
	}
	defer rows.Close()
	items := make([]map[string]any, 0, limit)
	for rows.Next() {
		if len(items) == limit {
			page.next = page.last.encode(page.scope)
			break
		}
		var id string
		var fileID, lastReplayedBy *string
		var bucket, objectKey, reason, itemStatus, failureClass, lastError string
		var attempts, maxAttempts, replayCount int
		var createdAt, updatedAt time.Time
		var deletedAt, deadAt, lastReplayedAt *time.Time
		if err = rows.Scan(&id, &fileID, &bucket, &objectKey, &reason, &itemStatus, &attempts, &maxAttempts,
			&failureClass, &lastError, &createdAt, &updatedAt, &deletedAt, &deadAt, &replayCount, &lastReplayedAt, &lastReplayedBy, &page.last.ID, &page.due, &page.hold, &page.outcome); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to decode OSS deletion jobs")
			return
		}
		page.last.At = updatedAt
		if status == "dead" {
			if deadAt != nil {
				page.last.At = *deadAt
			} else {
				page.last.Kind = "undated"
			}
		}
		items = append(items, map[string]any{"nextAttemptAt": page.due, "rawHoldReason": page.hold, "outcome": page.outcome,
			"id": id, "fileId": fileID, "bucket": bucket, "objectKey": objectKey, "reason": reason, "status": itemStatus,
			"attempts": attempts, "maxAttempts": maxAttempts, "failureClass": failureClass, "lastError": lastError,
			"createdAt": createdAt, "updatedAt": updatedAt, "deletedAt": deletedAt, "deadAt": deadAt,
			"replayCount": replayCount, "lastReplayedAt": lastReplayedAt, "lastReplayedBy": lastReplayedBy,
		})
	}
	if rows.Err() != nil {
		writeError(w, http.StatusInternalServerError, "failed to load OSS deletion jobs")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "hasMore": page.next != "", "nextCursor": page.next})
}

func (s *Server) adminReplayOSSDeletion(w http.ResponseWriter, r *http.Request) {
	publicID := strings.ToLower(strings.TrimSpace(r.PathValue("id")))
	if !validCatalogPublicID(publicID) {
		writeError(w, http.StatusBadRequest, "invalid OSS deletion job id")
		return
	}
	ctx := r.Context()
	fail := func(err error) {
		slog.Error("replay OSS deletion job", "job", publicID, "class", classifyOSSDeletionFailure(err).class)
		writeError(w, http.StatusInternalServerError, "failed to replay OSS deletion job")
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		fail(err)
		return
	}
	defer tx.Rollback(ctx)
	var id int64
	var status, failureClass, lastError string
	var attempts, maxAttempts int
	err = tx.QueryRow(ctx, `select id,status,attempts,max_attempts,failure_class,last_error
		from oss_object_deletion_outbox where public_id=$1 for update`, publicID).
		Scan(&id, &status, &attempts, &maxAttempts, &failureClass, &lastError)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "OSS deletion job not found")
		return
	}
	if err != nil {
		fail(err)
		return
	}
	actor, ok := requireCurrentWritePermission(w, r, tx, "admin.config.write")
	if !ok {
		return
	}
	if status != "dead" {
		writeError(w, http.StatusConflict, "OSS deletion job is not dead")
		return
	}
	tag, err := tx.Exec(ctx, ossDeletionReplaySQL, id, actor.Subject)
	if err != nil {
		fail(err)
		return
	}
	if tag.RowsAffected() != 1 {
		writeError(w, http.StatusConflict, "OSS deletion job is not dead")
		return
	}
	_, err = tx.Exec(ctx, `insert into app_logs(category,level,actor_id,action,target,payload)
		values('security','warn',$2,'oss_deletion_replayed',$1::text,jsonb_build_object(
			'actorUserId',$2::bigint,'attempts',$3::integer,'maxAttempts',$4::integer,
			'failureClass',$5::text,'lastError',$6::text))`,
		strconv.FormatInt(id, 10), actor.Subject, attempts, maxAttempts, failureClass, lastError)
	if err == nil {
		err = enqueueRequestActivityTx(r, tx)
	}
	if err == nil {
		err = tx.Commit(ctx)
	}
	if err != nil {
		fail(err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"queued": true, "id": publicID})
}
