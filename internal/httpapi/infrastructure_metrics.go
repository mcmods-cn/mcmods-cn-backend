package httpapi

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"mcmods-cn-backend/internal/lifecycle"
	"mcmods-cn-backend/internal/observability"

	"mcmods-cn-backend/internal/queue"
)

var processStartedAt = time.Now().UTC()
var fallbackInstanceID, _ = queue.NewID()

func (s *Server) infrastructureMetrics(w http.ResponseWriter, r *http.Request) {
	durable, err := s.loadInfrastructureDurableMetrics(r.Context())
	if err != nil {
		slog.Error("failed to load durable infrastructure metrics", "error", err)
		writeError(w, http.StatusInternalServerError, "failed to load infrastructure metrics")
		return
	}
	connections, realtimeUsers := s.realtime.connectionCount()
	realtimeRejected, realtimeDropped := s.realtime.deliveryStats()
	queueStatus := s.queue.Status()
	realtimeHealth := s.realtimeHealth(queueStatus)
	pool := s.db.Stat()
	instance := s.natsInstance
	if instance == "" {
		instance = fallbackInstanceID
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"instanceId": instance, "role": s.cfg.Role, "startedAt": processStartedAt,
		"scopes": map[string][]string{
			"local":  {"health", "securityVersions", "redis", "accessLogs", "antiAbuse", "queue.enabled", "queue.connected", "queue.jetStream", "queue.taskRuns", "process", "ossWrites", "projectUpdateNotifications", "realtime", "workers"},
			"global": {"queue.stream", "outbox", "ossDeletion", "ossRehome", "ossMultipart", "banPublications"},
		},
		"workers":          map[string]uint64{"heartbeatFailures": natsHeartbeatFailures.Load(), "textureCleaned": textureCleaned.Load(), "textureFailures": textureCleanupFailures.Load(), "banPublishFailures": banPublishFailures.Load(), "statsLeaseLost": statsLost.Load(), "statsNotStarted": statsNotStarted.Load()},
		"banPublications":  map[string]int64{"pending": durable.BanPending, "retrying": durable.BanRetrying},
		"health":           s.HealthMetrics(),
		"securityVersions": map[string]any{"refreshFailures": s.securityVersionRefreshFailures.Load()},
		"redis":            s.cache.Metrics(),
		"accessLogs":       s.accessLogs.Metrics(),
		"antiAbuse":        s.antiAbuse.AsyncMetrics(),
		"queue": map[string]any{"enabled": queueStatus.Enabled, "connected": queueStatus.Connected, "jetStream": queueStatus.JetStream,
			"stream": s.queue.StreamUsage(r.Context()), "taskRuns": s.queue.TaskRuns()},
		"process": map[string]any{"goroutines": runtime.NumGoroutine(), "dbAcquired": pool.AcquiredConns(),
			"dbTotal": pool.TotalConns(), "dbMax": pool.MaxConns()},
		"outbox": map[string]any{
			"pending": durable.PendingOutbox, "oldestSeconds": durable.OldestSeconds, "deadLetters": durable.DeadLetters,
			"publishing": durable.Publishing, "awaitingRetry": durable.AwaitingRetry,
		},
		"ossDeletion":                map[string]any{"dead": durable.OSSDeletionDead},
		"ossRehome":                  map[string]any{"dead": durable.OSSRehomeDead},
		"ossMultipart":               map[string]any{"dead": durable.OSSMultipartDead},
		"ossWrites":                  s.ossWrites.snapshot(),
		"projectUpdateNotifications": projectUpdateNotificationObservability.snapshot(),
		"realtime": map[string]any{
			"localReady": realtimeHealth.LocalReady, "broadcastEnabled": realtimeHealth.BroadcastEnabled,
			"broadcastReady": realtimeHealth.BroadcastReady, "broadcastRecovering": realtimeHealth.BroadcastRecovering,
			"connections": connections, "users": realtimeUsers, "rejected": realtimeRejected, "dropped": realtimeDropped,
			"broadcastDisabled": broadcastDisabled.Load(), "broadcastFailed": broadcastFailed.Load(), "broadcastTimedOut": broadcastTimedOut.Load(),
			"limits": map[string]any{"total": maxRealtimeConnections, "perUser": maxRealtimeConnectionsPerUser, "perSession": maxRealtimeConnectionsPerSession, "lifetimeSeconds": int(maxRealtimeConnectionLifetime / time.Second)},
		},
		"sampledAt": time.Now().UTC(),
	})
}

type infrastructureDurableMetrics struct {
	BanPending, BanRetrying int64
	PendingOutbox           int64
	Publishing              int64
	AwaitingRetry           int64
	OldestSeconds           float64
	DeadLetters             int64
	OSSDeletionDead         int64
	OSSRehomeDead           int64
	OSSMultipartDead        int64
}

func (s *Server) loadInfrastructureDurableMetrics(ctx context.Context) (infrastructureDurableMetrics, error) {
	return durableMetrics(ctx, s.db)
}
func durableMetrics(ctx context.Context, db interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}) (infrastructureDurableMetrics, error) {
	var metrics infrastructureDurableMetrics
	err := db.QueryRow(ctx, `select
		count(*),count(*) filter(where status='publishing'),count(*) filter(where status='failed'),
		coalesce(extract(epoch from now()-min(created_at)),0),
		(select count(*) from dead_letter_events where replayed_at is null),
		(select count(*) from oss_object_deletion_outbox where status='dead'),
		(select count(*) from oss_rehome_jobs where status='dead'),
		(select count(*) from oss_multipart_sessions where status='dead'),(select count(*) from expired_ban_publications),(select count(*) from expired_ban_publications where attempts>0)
		from nats_outbox where published_at is null and status in ('pending','failed','publishing')`).
		Scan(&metrics.PendingOutbox, &metrics.Publishing, &metrics.AwaitingRetry, &metrics.OldestSeconds, &metrics.DeadLetters, &metrics.OSSDeletionDead, &metrics.OSSRehomeDead, &metrics.OSSMultipartDead, &metrics.BanPending, &metrics.BanRetrying)
	if err != nil {
		return infrastructureDurableMetrics{}, fmt.Errorf("query durable infrastructure metrics: %w", err)
	}
	return metrics, nil
}

func (s *Server) adminDeadLetters(w http.ResponseWriter, r *http.Request) {
	page, err := parseDeadLetterPageRequest(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid dead letter page")
		return
	}
	query, arguments := deadLetterPageSQL(page)
	rows, err := s.db.Query(r.Context(), query, arguments...)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load dead letters")
		return
	}
	defer rows.Close()
	items := make([]deadLetterPageItem, 0, page.Limit+1)
	for rows.Next() {
		var item deadLetterPageItem
		if err = rows.Scan(&item.ID, &item.EventID, &item.EventType, &item.Subject, &item.FailureStage,
			&item.AggregateType, &item.AggregateID, &item.Attempts, &item.LastError, &item.FailedAt, &item.ReplayedAt); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to decode dead letters")
			return
		}
		if item.ReplayedAt == nil {
			item.Status = "unresolved"
		} else {
			item.Status = "replayed"
		}
		items = append(items, item)
	}
	if rows.Err() != nil {
		writeError(w, http.StatusInternalServerError, "failed to load dead letters")
		return
	}
	hasMore := len(items) > page.Limit
	if hasMore {
		items = items[:page.Limit]
	}
	nextCursor := ""
	if hasMore && len(items) > 0 {
		last := items[len(items)-1]
		nextCursor = encodeDeadLetterPageCursor(page, last.FailedAt, last.ID)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"items": items, "limit": page.Limit, "hasMore": hasMore, "nextCursor": nextCursor,
	})
}

func deadLetterPageSQL(page deadLetterPageRequest) (string, []any) {
	query := `select id,event_id,event_type,subject,failure_stage,aggregate_type,aggregate_id,
		attempts,left(last_error,1000),failed_at,replayed_at from dead_letter_events`
	clauses := make([]string, 0, 4)
	arguments := make([]any, 0, 6)
	switch page.Status {
	case "unresolved":
		clauses = append(clauses, "replayed_at is null")
	case "replayed":
		clauses = append(clauses, "replayed_at is not null")
	}
	if page.AggregateType != "" {
		arguments = append(arguments, page.AggregateType)
		clauses = append(clauses, fmt.Sprintf("aggregate_type=$%d", len(arguments)))
	}
	if page.AggregateID != "" {
		arguments = append(arguments, page.AggregateID)
		clauses = append(clauses, fmt.Sprintf("aggregate_id=$%d", len(arguments)))
	}
	if page.AfterID > 0 {
		arguments = append(arguments, page.AfterFailedAt, page.AfterID)
		clauses = append(clauses, fmt.Sprintf("(failed_at,id)<($%d,$%d)", len(arguments)-1, len(arguments)))
	}
	if len(clauses) > 0 {
		query += " where " + strings.Join(clauses, " and ")
	}
	arguments = append(arguments, page.Limit+1)
	query += fmt.Sprintf(" order by failed_at desc,id desc limit $%d", len(arguments))
	return query, arguments
}

type deadLetterPageRequest struct {
	Status                     string
	AggregateType, AggregateID string
	Limit                      int
	AfterID                    int64
	AfterFailedAt              time.Time
}

type deadLetterPageCursor struct {
	Version  int    `json:"v"`
	FailedAt string `json:"failedAt"`
	ID       int64  `json:"id"`
	Scope    string `json:"scope"`
}

type deadLetterPageItem struct {
	ID            int64      `json:"id"`
	EventID       string     `json:"eventId"`
	EventType     string     `json:"eventType"`
	Subject       string     `json:"subject"`
	FailureStage  string     `json:"failureStage"`
	AggregateType string     `json:"aggregateType"`
	AggregateID   string     `json:"aggregateId"`
	Attempts      int64      `json:"attempts"`
	LastError     string     `json:"lastError"`
	FailedAt      time.Time  `json:"failedAt"`
	ReplayedAt    *time.Time `json:"replayedAt"`
	Status        string     `json:"status"`
}

func parseDeadLetterPageRequest(r *http.Request) (deadLetterPageRequest, error) {
	page := deadLetterPageRequest{Status: "unresolved", Limit: 50}
	values := r.URL.Query()
	allowed := map[string]bool{"status": true, "aggregateType": true, "aggregateId": true, "limit": true, "cursor": true}
	for key, entries := range values {
		if !allowed[key] || len(entries) != 1 {
			return deadLetterPageRequest{}, errors.New("unknown or repeated dead-letter page parameter")
		}
	}
	if entries, ok := values["status"]; ok {
		page.Status = entries[0]
	}
	if page.Status != "unresolved" && page.Status != "replayed" && page.Status != "all" {
		return deadLetterPageRequest{}, errors.New("invalid dead-letter status")
	}
	page.AggregateType = strings.TrimSpace(values.Get("aggregateType"))
	page.AggregateID = strings.TrimSpace(values.Get("aggregateId"))
	if page.AggregateType != values.Get("aggregateType") || page.AggregateID != values.Get("aggregateId") ||
		len(page.AggregateType) > 100 || len(page.AggregateID) > 200 || (page.AggregateID != "" && page.AggregateType == "") {
		return deadLetterPageRequest{}, errors.New("invalid dead-letter aggregate filter")
	}
	if value, ok := values["limit"]; ok {
		parsed, parseErr := strconv.Atoi(value[0])
		if parseErr != nil || parsed < 1 || parsed > 100 {
			return deadLetterPageRequest{}, errors.New("invalid dead-letter page limit")
		}
		page.Limit = parsed
	}
	scope := deadLetterPageScope(page)
	if value, ok := values["cursor"]; ok {
		cursor, parseErr := decodeDeadLetterPageCursor(value[0])
		if parseErr != nil || cursor.Scope != scope {
			return deadLetterPageRequest{}, errors.New("invalid dead-letter page cursor")
		}
		page.AfterFailedAt, parseErr = time.Parse(time.RFC3339Nano, cursor.FailedAt)
		if parseErr != nil || page.AfterFailedAt.Location() != time.UTC ||
			page.AfterFailedAt.Format(time.RFC3339Nano) != cursor.FailedAt || cursor.ID <= 0 {
			return deadLetterPageRequest{}, errors.New("invalid dead-letter page cursor position")
		}
		page.AfterID = cursor.ID
	}
	return page, nil
}

func deadLetterPageScope(page deadLetterPageRequest) string {
	digest := sha256.Sum256([]byte(strings.Join([]string{
		page.Status, page.AggregateType, page.AggregateID, strconv.Itoa(page.Limit),
	}, "\x00")))
	return hex.EncodeToString(digest[:])
}

func encodeDeadLetterPageCursor(page deadLetterPageRequest, failedAt time.Time, id int64) string {
	payload, _ := json.Marshal(deadLetterPageCursor{
		Version: 1, FailedAt: failedAt.UTC().Format(time.RFC3339Nano), ID: id, Scope: deadLetterPageScope(page),
	})
	return base64.RawURLEncoding.EncodeToString(payload)
}

func decodeDeadLetterPageCursor(value string) (deadLetterPageCursor, error) {
	if value == "" || len(value) > 2048 {
		return deadLetterPageCursor{}, errors.New("invalid dead-letter cursor length")
	}
	payload, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil {
		return deadLetterPageCursor{}, err
	}
	decoder := json.NewDecoder(strings.NewReader(string(payload)))
	decoder.DisallowUnknownFields()
	var cursor deadLetterPageCursor
	if err = decoder.Decode(&cursor); err != nil {
		return deadLetterPageCursor{}, err
	}
	if ensureJSONEOF(decoder) != nil || cursor.Version != 1 || len(cursor.Scope) != 64 {
		return deadLetterPageCursor{}, errors.New("invalid dead-letter cursor payload")
	}
	return cursor, nil
}

func (s *Server) adminReplayDeadLetter(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusBadRequest, "invalid dead letter id")
		return
	}
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to begin dead letter replay")
		return
	}
	defer tx.Rollback(r.Context())
	var eventID, eventType, subject, stage, operation, delivery string
	var payload []byte
	var replayedAt *time.Time
	err = tx.QueryRow(r.Context(), `select event_id,event_type,subject,payload,failure_stage,replayed_at,coalesce(operation_id,event_id),coalesce(nullif(delivery_id,''),event_id)
		from dead_letter_events where id=$1 for update`, id).Scan(&eventID, &eventType, &subject, &payload, &stage, &replayedAt, &operation, &delivery)
	if err == pgx.ErrNoRows {
		writeError(w, http.StatusNotFound, "dead letter not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load dead letter")
		return
	}
	if replayedAt != nil {
		writeError(w, http.StatusConflict, "dead letter was already replayed")
		return
	}
	nextDelivery, err := restoreDeadLetter(r.Context(), tx, eventID, operation, delivery, eventType, subject, stage, payload)
	if err != nil {
		switch {
		case errors.Is(err, errReplayBlocked):
			writeAPIError(w, http.StatusConflict, "REPLAY_BLOCKED", "operation already handled, unverifiable or requires reconciliation", 0, nil)
		default:
			writeError(w, http.StatusInternalServerError, "replay verification unavailable")
		}
		return
	}
	claims := currentClaims(r)
	if _, err = tx.Exec(r.Context(), `update dead_letter_events set replayed_at=now() where id=$1`, id); err == nil {
		_, err = tx.Exec(r.Context(), `insert into app_logs(category,level,actor_id,action,target,payload)
			values('security','warn',$2,'dead_letter_replayed',$1,jsonb_build_object(
				'actorUserId',$2::bigint,'eventId',$3::text,'operationId',$4::text,'previousDeliveryId',$5::text,'deliveryId',$6::text,'stage',$7::text))`,
			strconv.FormatInt(id, 10), claims.Subject, eventID, operation, delivery, nextDelivery, stage)
	}
	if err != nil {
		slog.Error("failed to record dead letter replay", "dead_letter_id", id, "error", err)
		writeError(w, http.StatusInternalServerError, "failed to commit dead letter replay")
		return
	}
	if err = enqueueRequestActivityTx(r, tx); err != nil {
		writeError(w, 500, "failed to persist replay activity")
		return
	}
	if err = tx.Commit(r.Context()); err != nil {
		slog.Error("failed to commit dead letter replay", "dead_letter_id", id, "error", err)
		writeError(w, http.StatusInternalServerError, "failed to commit dead letter replay")
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"queued": true, "eventId": eventID, "operationId": operation, "previousDeliveryId": delivery, "deliveryId": nextDelivery, "stage": stage})
}

var errReplayBlocked = errors.New("operation cannot be replayed")

func restoreDeadLetter(ctx context.Context, tx pgx.Tx, id, op, previousDelivery, kind, task, stage string, payload []byte) (string, error) {
	var handled bool
	if err := tx.QueryRow(ctx, `select exists(select 1 from processed_events where event_id=any($1)
 and not (consumer='notification.email' and event_type='explicitly_rejected')) or
 exists(select 1 from nats_outbox where subject=$2 and coalesce(operation_id,event_id)=$3 and (event_id<>$4 or consumed_at is not null))`, []string{id, op}, task, op, id).Scan(&handled); err != nil {
		return "", err
	}
	if handled {
		return "", errReplayBlocked
	}
	if stage == "publish" {
		tag, err := tx.Exec(ctx, `update nats_outbox set status='pending',published_at=null,attempts=0,last_error='',
 available_at=now(),locked_at=null,locked_by='',updated_at=now() where event_id=$1 and status='dead' and subject=$2 and event_type=$3
 and consumed_at is null and coalesce(operation_id,event_id)=$4 and payload=$5::jsonb and coalesce(nullif(delivery_id,''),event_id)=$6`, id, task, kind, op, string(payload), previousDelivery)
		if err != nil {
			return "", err
		}
		if tag.RowsAffected() != 1 {
			return "", errReplayBlocked
		}
		return previousDelivery, nil
	}
	body, e, err := queue.UnwrapEvent(payload)
	if err != nil || stage != "consumer:"+task || e.EventID != id || e.OperationID != op || e.DeliveryID != previousDelivery || e.EventType != kind {
		return "", errReplayBlocked
	}
	// Only the broker deduplication key changes. The immutable business operation
	// and original event survive even if the broker dedup window is still open.
	delivery, err := queue.NewID()
	if err != nil {
		return "", err
	}
	// A DLQ payload is evidence, never authority to manufacture a new intent.
	tag, err := tx.Exec(ctx, `update nats_outbox set delivery_id=$3,status='pending',attempts=0,available_at=now(),published_at=null,
 check_after=null,last_error='',locked_at=null,locked_by='',updated_at=now()
 where event_id=$1 and operation_id=$2 and status in ('published','dead') and consumed_at is null
 and coalesce(nullif(delivery_id,''),event_id)=$11 and subject=$5 and event_type=$4
 and aggregate_type=$6 and aggregate_id=$7 and trace_id=$8 and payload=$9::jsonb and occurred_at=$10 and schema_version=$12`,
		id, op, delivery, kind, task, e.AggregateType, e.AggregateID, e.TraceID, string(body), e.OccurredAt, e.DeliveryID, e.SchemaVersion)
	if err != nil {
		return "", err
	}
	if tag.RowsAffected() != 1 {
		return "", errReplayBlocked
	}
	return delivery, nil
}

func (s *Server) CollectGlobal(ctx context.Context, conn *pgxpool.Conn) (observability.Values, error) {
	d, err := durableMetrics(ctx, conn)
	if err != nil {
		return nil, err
	}
	var activity, search int64
	var age float64
	var delayed, quarantined, exceptions, unapplied, overdue, isolated int64
	var completionAge, probeAge, activityAge float64
	err = conn.QueryRow(ctx, `select (select count(*) from activity_event_outbox),
 count(*) filter(where available_at<=now()),
 coalesce(extract(epoch from now()-min(created_at) filter(where available_at<=now())),0),
 count(*) filter(where available_at>now() and isfinite(available_at)),
 count(*) filter(where not isfinite(available_at)),
 (select count(*) from queue_recovery_exceptions where resolved_at is null),
 (select count(*) from activity_reward_exceptions where applied_at is null),
 (select coalesce(extract(epoch from now()-min(published_at)),0) from nats_outbox where status='published' and consumed_at is null),
 (select count(*) from minecraft_servers where review_status='approved' and next_probe_at<=now()),
 (select coalesce(extract(epoch from now()-min(next_probe_at)),0) from minecraft_servers where review_status='approved' and next_probe_at<=now()),
 (select count(*) from activity_event_outbox where attempts>0),
 (select coalesce(extract(epoch from now()-min(created_at)),0) from activity_event_outbox where attempts>0)
 from search_index_queue`).Scan(&activity, &search, &age, &delayed, &quarantined, &exceptions, &unapplied, &completionAge, &overdue, &probeAge, &isolated, &activityAge)
	if err != nil {
		return nil, err
	}
	v := observability.Values{"expired_ban_publications": float64(d.BanPending), "expired_ban_retries": float64(d.BanRetrying), "outbox_pending": float64(d.PendingOutbox), "outbox_oldest_seconds": d.OldestSeconds, "outbox_retry": float64(d.AwaitingRetry), "dead_letters": float64(d.DeadLetters), "oss_deletion_dead": float64(d.OSSDeletionDead), "oss_rehome_dead": float64(d.OSSRehomeDead), "oss_multipart_dead": float64(d.OSSMultipartDead), "activity_pending": float64(activity), "search_pending": float64(search), "search_oldest_seconds": age}
	v["search_delayed"] = float64(delayed)
	v["search_quarantined"] = float64(quarantined)
	v["recovery_exceptions"] = float64(exceptions)
	v["reward_exceptions"] = float64(unapplied)
	v["activity_isolated"] = float64(isolated)
	v["activity_isolated_age_seconds"] = activityAge
	v["unconsumed_seconds"] = completionAge
	v["server_overdue"] = float64(overdue)
	v["server_overdue_seconds"] = probeAge
	// Restrict task names to code-owned labels. Avoid exporting arbitrary subjects.
	for _, task := range queue.DefaultTaskConfigs() {
		var seconds float64
		if e := conn.QueryRow(ctx, `select coalesce(extract(epoch from now()-min(published_at)),0) from nats_outbox where subject=$1 and status='published' and consumed_at is null`, task.Code).Scan(&seconds); e != nil {
			return nil, e
		}
		v["unconsumed_"+task.Code+"_seconds"] = seconds
	}
	main, dead := s.queue.StreamSamples(ctx)
	streamMetrics(v, main, dead)
	return v, nil
}

func streamMetrics(v observability.Values, main, dead *queue.StreamUsage) {
	for prefix, sample := range map[string]*queue.StreamUsage{"stream": main, "dlq_stream": dead} {
		v[prefix+"_sample_up"] = observability.Bool(sample != nil && sample.MaxBytes > 0)
		if sample != nil && sample.MaxBytes > 0 {
			v[prefix+"_messages"] = float64(sample.Messages)
			v[prefix+"_max_messages"] = float64(sample.MaxMessages)
			v[prefix+"_bytes"] = float64(sample.Bytes)
			v[prefix+"_max_bytes"] = float64(sample.MaxBytes)
		}
	}
}

func (s *Server) ProcessMetrics() observability.Values {
	c := s.cache.Metrics()
	a := s.activity.LocalSnapshot()
	q := s.queue.Status()
	var active, finished, failed float64
	for _, run := range s.queue.TaskRuns() {
		active += float64(run.Active)
		finished += float64(run.Finished)
		failed += float64(run.Failed)
	}
	connections, _ := s.realtime.connectionCount()
	rejected, dropped := s.realtime.deliveryStats()
	logs := s.accessLogs.Metrics()
	return observability.Values{
		"nats_heartbeat_failures_total": float64(natsHeartbeatFailures.Load()), "texture_cleaned_total": float64(textureCleaned.Load()), "texture_cleanup_failures_total": float64(textureCleanupFailures.Load()), "ban_publish_failures_total": float64(banPublishFailures.Load()), "stats_lease_lost_total": float64(statsLost.Load()), "stats_not_started_total": float64(statsNotStarted.Load()),
		"probe_live_total": float64(s.liveRequests.Load()), "probe_ready_total": float64(s.readyRequests.Load()),
		"probe_pg_failures_total": float64(s.health.pg.failures.Load()), "probe_redis_failures_total": float64(s.health.redis.failures.Load()),
		"ready": observability.Bool(s.DependenciesReady() && !s.Draining() && (s.cfg.Role != "worker" || q.DeliveryReady)), "pool_timeouts_total": float64(s.health.poolTimeouts.Load()),
		"sse_connections": float64(connections), "sse_rejected_total": float64(rejected), "sse_dropped_total": float64(dropped),
		"rate_limit_unavailable_total": float64(c.RateLimitFailClosed), "provider_download_stalls_total": float64(providerStalls.Load()),
		"provider_download_header_milliseconds_total": float64(providerHeaderMillis.Load()),
		"provider_download_milliseconds_total":        float64(providerDownloadMillis.Load()),
		"http_response_encode_failures_total":         float64(responseEncodeFailures.Load()),
		"http_response_write_failures_total":          float64(responseWriteFailures.Load()),
		"http_request_panics_total":                   float64(requestPanics.Load()),
		"presence_admitted_total":                     float64(presenceAccepted.Load()),
		"presence_rate_limited_total":                 float64(presenceRejected.Load()),
		"sse_reconnect_recovered_total":               float64(realtimeRecovered.Load()),
		"sse_lease_release_microseconds_total":        float64(realtimeReleaseMicros.Load()),
		"community_cover_failures_total":              float64(s.coverFailures.Load()),
		"sse_session_statements_total":                float64(sessionQueries.Load()),
		"sse_session_pool_wait_microseconds_total":    float64(sessionPoolMicros.Load()),
		"sse_session_query_microseconds_total":        float64(sessionQueryMicros.Load()),
		"sse_lease_releases_total":                    float64(realtimeReleases.Load()),
		"sse_cache_session_limits_total":              float64(realtimeCacheLimits.session.Load()),
		"sse_cache_user_limits_total":                 float64(realtimeCacheLimits.user.Load()),
		"sse_cache_global_limits_total":               float64(realtimeCacheLimits.global.Load()),
		"sse_db_session_limits_total":                 float64(realtimeDatabaseLimits.session.Load()),
		"sse_db_user_limits_total":                    float64(realtimeDatabaseLimits.user.Load()),
		"sse_db_global_limits_total":                  float64(realtimeDatabaseLimits.global.Load()),
		"presence_snapshot_failures_total":            float64(presenceSnapshotFailures.Load()),
		"route_permission_missing":                    float64(s.permissionCatalogMissing.Load()),
		"route_permission_failures_total":             float64(s.permissionCatalogFailures.Load()),
		"credential_rejected_total":                   float64(credentialRejected.Load()), "login_audit_failures_total": float64(loginAuditFailures.Load()), "login_update_failures_total": float64(loginUpdateFailures.Load()), "login_avatar_failures_total": float64(loginAvatarFailures.Load()), "code_delivery_failures_total": float64(deliveryFailures.Load()), "rate_limit_rejected_total": float64(rateLimitRejected.Load()),
		"worker_active": active, "worker_finished_total": finished, "worker_failed_total": failed,
		"cache_hits_total": float64(c.Hits), "cache_misses_total": float64(c.Misses), "cache_errors_total": float64(c.Errors), "cache_origin_total": float64(c.PostgresLoads), "unread_drift_total": float64(c.UnreadDrifts),
		"search_ready": observability.Bool(s.search.Ready()), "search_fallback_total": float64(searchFallbacks.Load()), "search_busy_total": float64(searchRejected.Load()), "search_timeout_total": float64(searchTimeouts.Load()),
		"stream_monitoring_enabled": observability.Bool(s.queue.StreamMonitoringEnabled()),
		"worker_panics_total":       float64(lifecycle.Recovered.Load()), "credential_impossible_total": float64(credentialImpossible.Load()),
		"queue_delivery_ready": observability.Bool(q.DeliveryReady), "queue_local_ready": observability.Bool(q.LocalReady),
		"queue_expected": float64(q.ExpectedTasks), "queue_bound": float64(q.BoundTasks), "queue_pending_acks": float64(q.PendingACKs),
		"broadcast_rejected_total": float64(q.BroadcastRejected), "broadcast_late_total": float64(q.BroadcastLate),
		"queue_connected": observability.Bool(q.Connected), "queue_paused": observability.Bool(q.DispatchPaused), "queue_recovering": observability.Bool(q.Recovering),
		"oss_blocked": observability.Bool(s.cfg.OSSGate.Blocked()), "app_log_failures_total": float64(s.appLogFailures.Load()), "access_dropped_total": float64(logs.OverflowDropped + logs.Failed), "activity_dropped_total": float64(a.DroppedBestEffort), "activity_enqueue_failed_total": float64(a.DurableEnqueueFailures),
	}
}
