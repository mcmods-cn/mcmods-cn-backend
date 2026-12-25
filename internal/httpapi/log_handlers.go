package httpapi

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mcmods-cn-backend/internal/diagnostic"
	"net"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"mcmods-cn-backend/internal/database"

	"mcmods-cn-backend/internal/runtimelog"
)

type responseRecorder struct {
	http.ResponseWriter
	status                 int
	bytes                  int
	requestContext         context.Context
	canceledBeforeResponse bool
}

type logRetentionConfig struct {
	Revision     int64          `json:"revision"`
	Enabled      bool           `json:"enabled"`
	DefaultDays  int            `json:"defaultDays"`
	CategoryDays map[string]int `json:"categoryDays"`
}

type logRetentionConfigQueryer interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

// Snapshot cancellation at the first final write. Sampling at handler exit
// would label every normally opened SSE stream canceled when the tab closes.
// Keep the original status for access logs, metrics and activity accounting.
func (r *responseRecorder) observeStatus(status int) {
	if r.status != 0 || (status < 200 && status != http.StatusSwitchingProtocols) {
		return
	}
	r.status = status
	r.canceledBeforeResponse = r.requestContext != nil && errors.Is(r.requestContext.Err(), context.Canceled)
}

func (r *responseRecorder) WriteHeader(status int) {
	r.observeStatus(status)
	r.ResponseWriter.WriteHeader(status)
}

func (r *responseRecorder) Write(body []byte) (int, error) {
	r.observeStatus(http.StatusOK)
	size, err := r.ResponseWriter.Write(body)
	r.bytes += size
	return size, err
}

func (r *responseRecorder) Flush() { _ = r.FlushError() }

func (r *responseRecorder) FlushError() error {
	r.observeStatus(http.StatusOK)
	return http.NewResponseController(r.ResponseWriter).Flush()
}

func (r *responseRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return http.NewResponseController(r.ResponseWriter).Hijack()
}

func (r *responseRecorder) Push(target string, options *http.PushOptions) error {
	writer := r.ResponseWriter
	for writer != nil {
		if pusher, ok := writer.(http.Pusher); ok {
			return pusher.Push(target, options)
		}
		unwrapper, ok := writer.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			break
		}
		next := unwrapper.Unwrap()
		if next == writer {
			break
		}
		writer = next
	}
	return http.ErrNotSupported
}

func (r *responseRecorder) ReadFrom(source io.Reader) (int64, error) {
	r.observeStatus(http.StatusOK)
	if readerFrom, ok := r.ResponseWriter.(io.ReaderFrom); ok {
		size, err := readerFrom.ReadFrom(source)
		r.bytes += int(size)
		return size, err
	}
	return io.Copy(struct{ io.Writer }{r}, source)
}

func (r *responseRecorder) Unwrap() http.ResponseWriter {
	return r.ResponseWriter
}

func (s *Server) logAccess(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		isAPI := strings.HasPrefix(r.URL.Path, "/api/")
		r = r.WithContext(diagnostic.RequestTrace(r.Context(), r.Header.Get("traceparent"), r.Header.Get("X-Request-ID")))
		tr := diagnostic.From(r.Context())
		w.Header().Set("X-Request-ID", tr.Request)
		r.Header = r.Header.Clone()
		r.Header.Set("X-Request-ID", tr.Request)
		annotation := &requestActivity{}
		r = r.WithContext(context.WithValue(r.Context(), requestActivityContextKey, annotation))
		started := time.Now()
		recorder := &responseRecorder{ResponseWriter: w, requestContext: r.Context()}
		if s.Metrics != nil {
			finish := s.Metrics.BeginRequest(r.Method == http.MethodGet && r.URL.Path == "/api/v1/realtime/events")
			defer func() {
				status := recorder.status
				if status == 0 {
					status = 200
				}
				finish(status)
			}()
		}
		abort := false
		func() {
			defer func() {
				if failure := recover(); failure != nil {
					requestPanics.Add(1)
					slog.Error("request aborted", "request_id", tr.Request, "committed", recorder.status != 0)
					if recorder.status != 0 || failure == http.ErrAbortHandler {
						recorder.status = http.StatusInternalServerError
						abort = true
						return
					}
					for _, key := range []string{"Content-Length", "Content-Encoding", "Content-Disposition", "Location", "ETag", "Set-Cookie"} {
						w.Header().Del(key)
					}
					w.Header().Set("Cache-Control", "private, no-store")
					writeAPIError(recorder, 500, "internal_error", "internal server error", 0, nil)
				}
			}()
			next.ServeHTTP(recorder, r)
		}()
		if abort {
			defer func() { panic(http.ErrAbortHandler) }()
		}
		if !isAPI {
			return
		}
		// Bot classification can attach a child context to a cloned request.
		// Resolve the pattern without dispatching again or storing a raw path.
		if r.Pattern == "" && s.mux != nil {
			_, r.Pattern = s.mux.Handler(r)
		}
		// Runtime-log polling is intentionally absent from API access logs. The
		// endpoint reads an in-memory ring buffer; recording every poll would turn
		// observability into a continuous PostgreSQL write source.
		if r.Method == http.MethodGet && r.URL.Path == "/api/v1/admin/runtime-logs" {
			return
		}
		status := recorder.status
		if status == 0 {
			status = http.StatusOK
		}
		if status >= 400 || r.Method != http.MethodGet {
			slog.Info("request completed", "trace_id", tr.ID, "span_id", tr.Span, "request_id", tr.Request, "route", r.Pattern, "status", status, "canceled_before_response", recorder.canceledBeforeResponse, "duration_ms", time.Since(started).Milliseconds())
		}
		if s.accessLogs != nil {
			s.accessLogs.captureLazy(r.Method, r.URL.Path, status, func() accessLogRecord { return s.accessLogRecord(r, status, time.Since(started), recorder) })
		}
		if status >= http.StatusOK && status < http.StatusBadRequest {
			s.recordRequestActivity(r, annotation)
		}
	})
}

func (s *Server) accessLogRecord(r *http.Request, status int, latency time.Duration, recorder *responseRecorder) accessLogRecord {
	payload := struct {
		diagnostic.Trace
		QueryPresent           bool `json:"queryPresent"`
		Bytes                  int  `json:"bytes"`
		CanceledBeforeResponse bool `json:"canceledBeforeResponse,omitempty"`
	}{Trace: diagnostic.From(r.Context()), QueryPresent: r.URL.RawQuery != "", Bytes: recorder.bytes,
		CanceledBeforeResponse: recorder.canceledBeforeResponse}
	raw, err := json.Marshal(payload)
	if err != nil {
		raw = []byte(`{}`)
	}
	pathValue := strings.TrimPrefix(r.Pattern, r.Method+" ")
	if pathValue == "" {
		pathValue = "/api/unmatched"
	}
	return accessLogRecord{
		Category: "api_access", Level: levelForStatus(status), Action: boundedAccessLogText(r.Method, 16),
		Target: pathValue, IP: boundedAccessLogText(s.requestClientLocation(r).IP, 64),
		UserAgent: "", Method: boundedAccessLogText(r.Method, 16),
		Path: pathValue, Status: status, LatencyMS: latency.Milliseconds(), Payload: raw, CreatedAt: time.Now().UTC(),
	}
}

func boundedAccessLogText(value string, maximumBytes int) string {
	if maximumBytes <= 0 {
		return ""
	}
	value = strings.ToValidUTF8(value, "�")
	if len(value) <= maximumBytes {
		return value
	}
	end := maximumBytes
	for end > 0 && !utf8.RuneStart(value[end]) {
		end--
	}
	return value[:end]
}

type runtimeLogResponse struct {
	InstanceID   string             `json:"instanceId"`
	BootID       string             `json:"bootId"`
	HasMore      bool               `json:"hasMore"`
	OmittedCount int                `json:"omittedCount"`
	ResetReason  string             `json:"resetReason,omitempty"`
	Items        []runtimelog.Entry `json:"items"`
	LastID       uint64             `json:"lastId"`
	OldestID     uint64             `json:"oldestId"`
	ResetNeeded  bool               `json:"resetNeeded"`
}

func (s *Server) adminRuntimeLogs(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	query := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("q")))
	level := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("level")))
	if level != "" && level != "info" && level != "warn" && level != "error" {
		writeError(w, http.StatusBadRequest, "invalid runtime log level")
		return
	}
	v := r.URL.Query()
	for k, values := range v {
		switch k {
		case "limit", "afterId", "from", "to", "targetInstanceId", "instanceId", "bootId", "q", "level":
		default:
			writeError(w, 400, "invalid parameter "+k)
			return
		}
		if len(values) != 1 {
			writeError(w, 400, "duplicate "+k)
			return
		}
	}
	if target := v.Get("targetInstanceId"); target != "" && target != runtimeInstance {
		writeAPIError(w, 409, "LOG_INSTANCE_MISMATCH", "当前副本与目标实例不匹配", 0, map[string]string{"instanceId": runtimeInstance, "bootId": runtimeBoot})
		return
	}
	var after uint64
	var err error
	if v.Has("afterId") {
		after, err = strconv.ParseUint(v.Get("afterId"), 10, 64)
		if err != nil {
			writeError(w, 400, "invalid afterId")
			return
		}
	}
	limit, ok := parsePageLimit(v.Get("limit"), 300, 1000)
	if !ok || v.Has("limit") && v.Get("limit") == "" {
		writeError(w, 400, "invalid limit")
		return
	}
	if len(query) > 800 {
		writeError(w, 400, "invalid q")
		return
	}
	from, hasFrom := parseLogTime(v.Get("from"), false)
	to, hasTo := parseLogTime(v.Get("to"), true)
	if v.Has("from") && !hasFrom {
		writeError(w, 400, "invalid from")
		return
	}
	if v.Has("to") && !hasTo || hasFrom && hasTo && !from.Before(to) {
		writeError(w, 400, "invalid to")
		return
	}
	resp := runtimePage(runtimelog.Entries(), after, limit, v.Get("instanceId"), v.Get("bootId"), func(e runtimelog.Entry) bool {
		return (level == "" || level == e.Level) && (!hasFrom || !e.CreatedAt.Before(from)) && (!hasTo || e.CreatedAt.Before(to))
	}, query)
	writeJSON(w, 200, resp)
}

var runtimeBoot = rand.Text()
var runtimeInstance = func() string {
	if p := os.Getenv("POD_NAME"); p != "" {
		return p
	}
	host, _ := os.Hostname()
	return host
}()
var runtimeRedactions struct {
	sync.Mutex
	entries [1024]struct {
		id      uint64
		version int
		line    string
		at      time.Time
	}
}

func runtimeLine(e runtimelog.Entry) string {
	c := &runtimeRedactions
	slot := &c.entries[e.ID%uint64(len(c.entries))]
	c.Lock()
	if slot.id == e.ID && slot.version == logRedactionVersion && slot.at.Equal(e.CreatedAt) {
		line := slot.line
		c.Unlock()
		return line
	}
	c.Unlock()
	line, _ := redactLogText(e.Line)
	c.Lock()
	slot.id, slot.version, slot.line, slot.at = e.ID, logRedactionVersion, line, e.CreatedAt
	c.Unlock()
	return line
}

func runtimePage(all []runtimelog.Entry, after uint64, limit int, instance, boot string, match func(runtimelog.Entry) bool, q string) runtimeLogResponse {
	out := runtimeLogResponse{InstanceID: runtimeInstance, BootID: runtimeBoot, Items: []runtimelog.Entry{}}
	if len(all) > 0 {
		out.OldestID = all[0].ID
		out.LastID = all[len(all)-1].ID
	}
	switch {
	case (after > 0 || instance != "" || boot != "") && (instance != runtimeInstance || boot != runtimeBoot):
		out.ResetReason = "source_changed"
	case after > out.LastID:
		out.ResetReason = "ahead"
	case after > 0 && out.OldestID > after+1:
		out.ResetReason = "evicted"
	}
	out.ResetNeeded = out.ResetReason != ""
	initial := out.ResetNeeded || after == 0 && boot == ""
	for _, e := range all {
		if !initial && e.ID <= after || !match(e) {
			continue
		}
		if q != "" {
			e.Line = runtimeLine(e)
			if !strings.Contains(strings.ToLower(e.Line), q) {
				continue
			}
		}
		if !initial && len(out.Items) == limit {
			out.LastID = out.Items[limit-1].ID
			out.HasMore = true
			break
		}
		out.Items = append(out.Items, e)
	}
	if len(out.Items) > limit {
		out.OmittedCount = len(out.Items) - limit
		out.Items = out.Items[out.OmittedCount:]
	}
	if q == "" {
		for i, e := range out.Items {
			out.Items[i].Line = runtimeLine(e)
		}
	}
	return out
}

func (s *Server) adminLogs(w http.ResponseWriter, r *http.Request) {
	request, err := parseLogPageRequest(r.URL.Query())
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	page, err := s.loadLogPage(r.Context(), request)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取日志失败")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"items": page.Items, "limit": request.Limit,
		"hasMore": page.HasMore, "nextCursor": page.NextCursor,
	})
}

func (s *Server) getLogConfig(w http.ResponseWriter, r *http.Request) {
	payload, err := loadLogRetentionConfig(r.Context(), s.db)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "LOG_RETENTION_CONFIG_READ_FAILED", "读取日志清理配置失败", 0, nil)
		return
	}
	writeJSON(w, http.StatusOK, payload)
}

func (s *Server) updateLogConfig(w http.ResponseWriter, r *http.Request) {
	var payload logRetentionConfig
	if err := decodeJSON(r, &payload); err != nil {
		writeError(w, http.StatusBadRequest, "请求格式不正确")
		return
	}
	payload = normalizeLogConfig(payload)
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, 500, "failed to start log configuration update")
		return
	}
	defer tx.Rollback(r.Context())
	if _, err = tx.Exec(r.Context(), `select pg_advisory_xact_lock(hashtext('mcmods-log-retention'))`); err != nil {
		writeError(w, 503, "log policy lock unavailable")
		return
	}
	current, err := loadLogRetentionConfig(r.Context(), tx)
	if err != nil {
		writeAPIError(w, 500, "LOG_RETENTION_CONFIG_READ_FAILED", "读取日志清理配置失败", 0, nil)
		return
	}
	if payload.Revision <= 0 {
		writeAPIError(w, 428, "LOG_RETENTION_REVISION_REQUIRED", "请先读取日志保留策略", 0, nil)
		return
	}
	if current.Revision != payload.Revision {
		writeAPIError(w, 409, "LOG_RETENTION_CONFLICT", "日志保留策略已更新", 0, current)
		return
	}
	payload.Revision++
	raw, err := json.Marshal(payload)
	if err != nil {
		writeError(w, 400, "invalid log policy")
		return
	}
	_, err = tx.Exec(
		r.Context(),
		`insert into system_settings (key, value, updated_by, updated_at)
		 values ('logs.retention', $1::jsonb, $2, now())
		 on conflict (key) do update
		 set value = excluded.value, updated_by = excluded.updated_by, updated_at = now()`,
		string(raw),
		currentClaims(r).Subject,
	)
	if err == nil {
		_, err = tx.Exec(r.Context(), `insert into app_logs(category,level,actor_id,action,target,payload)
			values ('admin_operation','info',$1,'update_log_retention','logs.retention',$2::jsonb)`, currentClaims(r).Subject, string(raw))
	}
	if err == nil {
		err = enqueueRequestActivityTx(r, tx)
	}
	if err == nil {
		err = tx.Commit(r.Context())
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "保存日志清理配置失败")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"config": payload})
}

func (s *Server) runLogCleanup(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Revision int64 `json:"revision"`
	}
	if r.ContentLength != 0 {
		if err := decodeJSON(r, &request); err != nil {
			writeError(w, 400, "invalid revision")
			return
		}
	}
	c, cancel := context.WithTimeout(r.Context(), logRetentionRunBudget)
	defer cancel()
	result := newLogCleanupResult()
	var cfg logRetentionConfig
	var configErr error
	err := database.WithAdvisoryLock(c, s.db, "mcmods-log-retention", true, func(conn *pgxpool.Conn) error {
		cfg, configErr = loadLogRetentionConfig(c, conn)
		if configErr != nil {
			return configErr
		}
		result.Config = cfg
		if request.Revision != cfg.Revision {
			return errLogRetentionConflict
		}
		if !cfg.Enabled {
			result.Disabled = true
			return nil
		}
		statements := logCleanupStatements(cfg, logCleanupBatchSize)
		batchErr := runLogBatches(c, conn, statements, &result)
		return errors.Join(batchErr, measureLogBacklog(c, conn, statements, &result))
	})
	switch {
	case configErr != nil:
		writeAPIError(w, 500, "LOG_RETENTION_CONFIG_READ_FAILED", "读取日志清理配置失败", 0, nil)
	case errors.Is(err, errLogRetentionConflict) && request.Revision <= 0:
		writeAPIError(w, 428, "LOG_RETENTION_REVISION_REQUIRED", "请先读取日志保留策略", 0, nil)
	case errors.Is(err, errLogRetentionConflict):
		writeAPIError(w, 409, "LOG_RETENTION_CONFLICT", "日志保留策略已更新", 0, cfg)
	case err != nil:
		result.HasMore = true
		writeAPIError(w, 500, "LOG_CLEANUP_FAILED", "部分日志清理失败", 0, result)
	default:
		writeJSON(w, 200, result)
	}
}

func (s *Server) writeAppLog(ctx context.Context, category string, level string, action string, target string, actorID int64, r *http.Request, status int, latency time.Duration, payload any) {
	if s.db == nil {
		return
	}
	raw := diagnostic.JSON(payload)
	target = diagnostic.Safe(target)
	var actor any
	if actorID > 0 {
		actor = actorID
	}
	method, pathValue, ip, userAgent := "", "", "", ""
	if r != nil {
		method = r.Method
		pathValue = strings.TrimPrefix(r.Pattern, r.Method+" ")
		if pathValue == "" && s.mux != nil {
			_, pattern := s.mux.Handler(r)
			pathValue = strings.TrimPrefix(pattern, r.Method+" ")
		}
		if target == r.URL.Path {
			target = pathValue
		}
		ip = s.requestClientLocation(r).IP
	}
	timeoutCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	_, err := s.db.Exec(
		timeoutCtx,
		`insert into app_logs (category, level, actor_id, action, target, ip, user_agent, method, path, status, latency_ms, payload)
		 values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12::jsonb)`,
		category,
		level,
		actor,
		action,
		target,
		ip,
		userAgent,
		method,
		pathValue,
		status,
		latency.Milliseconds(),
		string(raw),
	)
	if err != nil {
		s.appLogFailures.Add(1)
		slog.Error("application log write failed", "error_code", "app_log_write_failed", "category", category)
	}
}

func (s *Server) querySimpleRows(r *http.Request, sql string, args ...any) ([]map[string]any, error) {
	return querySimpleRowsWithContext(r.Context(), s.db, sql, args...)
}

type simpleRowQueryer interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}

func querySimpleRowsWithContext(ctx context.Context, query simpleRowQueryer, sql string, args ...any) ([]map[string]any, error) {
	rows, err := query.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	return collectSimpleRows(rows)
}

func collectSimpleRows(rows pgx.Rows) ([]map[string]any, error) {
	defer rows.Close()
	fields := rows.FieldDescriptions()
	items := make([]map[string]any, 0)
	for rows.Next() {
		values, err := rows.Values()
		if err != nil {
			return nil, err
		}
		item := make(map[string]any, len(values))
		for index, value := range values {
			key := string(fields[index].Name)
			if raw, ok := value.([]byte); ok {
				var decoded any
				if err := json.Unmarshal(raw, &decoded); err == nil {
					value = decoded
				} else {
					value = string(raw)
				}
			}
			item[key] = value
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

func parseLogTime(value string, endOfDay bool) (time.Time, bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return time.Time{}, false
	}
	if parsed, err := time.Parse(time.RFC3339, value); err == nil {
		return parsed, true
	}
	if parsed, err := time.Parse("2006-01-02", value); err == nil {
		if endOfDay {
			parsed = parsed.AddDate(0, 0, 1)
		}
		return parsed, true
	}
	return time.Time{}, false
}

func loadLogRetentionConfig(ctx context.Context, queryer logRetentionConfigQueryer) (logRetentionConfig, error) {
	payload := defaultLogConfig()
	var raw []byte
	err := queryer.QueryRow(ctx, `select value from system_settings where key = 'logs.retention'`).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return payload, nil
	}
	if err != nil {
		return logRetentionConfig{}, fmt.Errorf("read logs.retention: %w", err)
	}
	if _, err = decodeStoredJSONObject(raw, "logs.retention"); err != nil {
		return logRetentionConfig{}, err
	}
	if err = json.Unmarshal(raw, &payload); err != nil {
		return logRetentionConfig{}, fmt.Errorf("decode logs.retention: %w", err)
	}
	return normalizeLogConfig(payload), nil
}

func defaultLogConfig() logRetentionConfig {
	out := logRetentionConfig{Enabled: true, Revision: 1, DefaultDays: 180, CategoryDays: map[string]int{}}
	for _, source := range logSources {
		if source.days > 0 {
			out.CategoryDays[source.label] = source.days
		}
	}
	return out
}

func normalizeLogConfig(payload logRetentionConfig) logRetentionConfig {
	defaults := defaultLogConfig()
	if payload.DefaultDays <= 0 {
		payload.DefaultDays = defaults.DefaultDays
	}
	if payload.DefaultDays > 3650 {
		payload.DefaultDays = 3650
	}
	normalized := defaults.CategoryDays
	keys := make([]string, 0, len(payload.CategoryDays))
	for category := range payload.CategoryDays {
		keys = append(keys, category)
	}
	slices.Sort(keys)
	seen := make(map[string]bool, len(keys))
	for _, rawCategory := range keys {
		category := strings.TrimSpace(rawCategory)
		if category == "" || category == "security" || seen[category] {
			continue
		}
		// Explicit canonical keys take precedence over whitespace aliases. If
		// only aliases exist, sorted input gives a stable choice on every load.
		days, canonical := payload.CategoryDays[category]
		if !canonical {
			days = payload.CategoryDays[rawCategory]
		}
		seen[category] = true
		if days <= 0 {
			// Persist inheritance for built-in categories. Omitting the key
			// would restore its factory period the next time the worker reads it.
			if _, builtIn := defaults.CategoryDays[category]; builtIn {
				normalized[category] = 0
			}
			continue
		}
		normalized[category] = min(days, 3650)
	}
	payload.CategoryDays = normalized
	return payload
}

func boundedLimit(raw string, fallback int, max int) int {
	value, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || value <= 0 {
		return fallback
	}
	if value > max {
		return max
	}
	return value
}

func levelForStatus(status int) string {
	switch {
	case status >= 500:
		return "error"
	case status >= 400:
		return "warn"
	default:
		return "info"
	}
}

func requestIP(r *http.Request) string {
	return normalizeIPAddress(remoteIP(r.RemoteAddr))
}
