package httpapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	logPageCursorVersion = 1
	logPageDefaultLimit  = 100
	logPageMaximumLimit  = 500
	logCleanupBatchSize  = 1000
)

type logPageCursor struct {
	Version   int       `json:"v"`
	Scope     string    `json:"scope"`
	CreatedAt time.Time `json:"createdAt"`
	ID        int64     `json:"id"`
}

type logPageRequest struct {
	Category string
	Query    string
	Level    string
	Status   string
	From     *time.Time
	To       *time.Time
	Limit    int
	Scope    string
	Cursor   *logPageCursor
}

type logPage struct {
	Items      []map[string]any
	HasMore    bool
	NextCursor string
}

type logCleanupStatement struct {
	Label string
	Table string
	SQL   string
	Args  []any
}

func parseLogPageRequest(values url.Values) (logPageRequest, error) {
	allowed := map[string]bool{
		"category": true, "q": true, "level": true, "status": true,
		"from": true, "to": true, "limit": true, "cursor": true,
	}
	for key, items := range values {
		if !allowed[key] {
			return logPageRequest{}, fmt.Errorf("unsupported log query parameter %q", key)
		}
		if len(items) != 1 {
			return logPageRequest{}, fmt.Errorf("log query parameter %q must appear exactly once", key)
		}
	}

	request := logPageRequest{
		Category: strings.TrimSpace(values.Get("category")),
		Query:    strings.TrimSpace(values.Get("q")),
		Level:    strings.ToLower(strings.TrimSpace(values.Get("level"))),
		Status:   strings.ToLower(strings.TrimSpace(values.Get("status"))),
	}
	if request.Category == "" {
		request.Category = "system"
	}
	if !validLogCategory(request.Category) {
		return logPageRequest{}, errors.New("invalid log category")
	}
	if utf8.RuneCountInString(request.Query) > 200 || len(request.Query) > 800 {
		return logPageRequest{}, errors.New("log search query is too long")
	}
	if request.Level != "" && request.Level != "info" && request.Level != "warn" && request.Level != "error" {
		return logPageRequest{}, errors.New("invalid log level")
	}
	if len(request.Status) > 64 {
		return logPageRequest{}, errors.New("invalid log status")
	}
	limit, validLimit := parsePageLimit(values.Get("limit"), logPageDefaultLimit, logPageMaximumLimit)
	if !validLimit {
		return logPageRequest{}, errors.New("invalid log page limit")
	}
	request.Limit = limit
	if rawFrom := strings.TrimSpace(values.Get("from")); rawFrom != "" {
		from, ok := parseLogTime(rawFrom, false)
		if !ok {
			return logPageRequest{}, errors.New("invalid log start time")
		}
		from = from.UTC()
		request.From = &from
	}
	if rawTo := strings.TrimSpace(values.Get("to")); rawTo != "" {
		to, ok := parseLogTime(rawTo, true)
		if !ok {
			return logPageRequest{}, errors.New("invalid log end time")
		}
		to = to.UTC()
		request.To = &to
	}
	if request.From != nil && request.To != nil && !request.From.Before(*request.To) {
		return logPageRequest{}, errors.New("log time range is reversed")
	}
	if err := validateLogSourceFilters(request); err != nil {
		return logPageRequest{}, err
	}

	request.Scope = logPageScope(request)
	if rawCursor := strings.TrimSpace(values.Get("cursor")); rawCursor != "" {
		cursor, err := decodeLogPageCursor(rawCursor, request.Scope)
		if err != nil {
			return logPageRequest{}, err
		}
		request.Cursor = &cursor
	}
	return request, nil
}

type logSource struct {
	label, table string
	days         int
	readable     bool
}

var logSources = []logSource{
	{"system", "app_logs", 180, true}, {"user_interaction", "app_logs", 180, true}, {"admin_operation", "app_logs", 365, true}, {"api_access", "app_logs", 90, true}, {"ai_call", "app_logs", 180, true}, {"download", "app_logs", 90, true},
	{"security", "app_logs", 0, true}, {"permission_change", "permission_audit_logs", 1095, true}, {"login_security", "user_login_logs", 365, true}, {"file_upload", "oss_upload_logs", 365, true}, {"file_scan", "oss_scan_logs", 365, false},
}

func logSourceFor(name string) logSource {
	for _, s := range logSources {
		if s.label == name {
			return s
		}
	}
	return logSource{}
}

var appLogRetentionCategories = func() []string {
	var out []string
	for _, s := range logSources {
		if s.days > 0 && s.table == "app_logs" {
			out = append(out, s.label)
		}
	}
	return out
}()

func validLogCategory(category string) bool { return logSourceFor(category).readable }
func validateLogSourceFilters(request logPageRequest) error {
	isAppLog := logSourceFor(request.Category).table == "app_logs"
	if request.Level != "" && !isAppLog {
		return errors.New("level is only supported for application logs")
	}
	if request.Status == "" {
		return nil
	}
	switch logSourceFor(request.Category).table {
	case "permission_audit_logs":
		return errors.New("status is not supported for permission logs")
	case "user_login_logs":
		if request.Status != "success" && request.Status != "failed" && request.Status != "fail" {
			return errors.New("invalid login log status")
		}
	case "oss_upload_logs":
		// Upload result codes are provider-defined and are always bound as values.
	default:
		status, err := strconv.Atoi(request.Status)
		if err != nil || status < 0 || status > 999 {
			return errors.New("invalid HTTP log status")
		}
	}
	return nil
}

func logPageScope(request logPageRequest) string {
	type scopeDocument struct {
		Category string `json:"category"`
		Query    string `json:"q"`
		Level    string `json:"level"`
		Status   string `json:"status"`
		From     string `json:"from"`
		To       string `json:"to"`
		Limit    int    `json:"limit"`
	}
	document := scopeDocument{
		Category: request.Category, Query: request.Query, Level: request.Level,
		Status: request.Status, Limit: request.Limit,
	}
	if request.From != nil {
		document.From = request.From.UTC().Format(time.RFC3339Nano)
	}
	if request.To != nil {
		document.To = request.To.UTC().Format(time.RFC3339Nano)
	}
	raw, _ := json.Marshal(document)
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:])
}

func encodeLogPageCursor(cursor logPageCursor) string {
	raw, _ := json.Marshal(cursor)
	return base64.RawURLEncoding.EncodeToString(raw)
}

func decodeLogPageCursor(raw string, scope string) (logPageCursor, error) {
	if len(raw) > 2048 {
		return logPageCursor{}, errors.New("log page cursor is too long")
	}
	decoded, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil || len(decoded) == 0 || len(decoded) > 1536 {
		return logPageCursor{}, errors.New("invalid log page cursor")
	}
	decoder := json.NewDecoder(bytes.NewReader(decoded))
	decoder.DisallowUnknownFields()
	var cursor logPageCursor
	if err = decoder.Decode(&cursor); err != nil {
		return logPageCursor{}, errors.New("invalid log page cursor")
	}
	if ensureJSONEOF(decoder) != nil {
		return logPageCursor{}, errors.New("invalid log page cursor")
	}
	if cursor.Version != logPageCursorVersion || cursor.Scope != scope || cursor.ID <= 0 || cursor.CreatedAt.IsZero() {
		return logPageCursor{}, errors.New("log page cursor does not match this query")
	}
	cursor.CreatedAt = cursor.CreatedAt.UTC()
	return cursor, nil
}

func logPageSQL(request logPageRequest) (string, []any) {
	args := make([]any, 0, 8)
	where := make([]string, 0, 8)
	selectClause := ""
	fromClause := ""

	switch logSourceFor(request.Category).table {
	case "permission_audit_logs":
		selectClause = `select l.id, operator.public_id as operator_id,
		        operator.username as operator_username,
		        target.public_id as target_user_id,
		        target.username as target_username,
		        l.action, l.created_at`
		fromClause = `from permission_audit_logs l
		 left join users operator on operator.id = l.operator_id
		 left join users target on target.id = l.target_user_id`
	case "user_login_logs":
		selectClause = `select l.id, u.public_id as user_id, u.username,
		        l.success, l.created_at`
		fromClause = `from user_login_logs l left join users u on u.id = l.user_id`
		if request.Status == "success" {
			where = append(where, "l.success = true")
		} else if request.Status == "failed" || request.Status == "fail" {
			where = append(where, "l.success = false")
		}
	case "oss_upload_logs":
		selectClause = `select l.id, file.public_id as file_id, uploader.public_id as uploader_id,
		        uploader.username as uploader_username,
		        l.size_bytes,l.result, l.created_at`
		fromClause = `from oss_upload_logs l
		 left join users uploader on uploader.id = l.uploader_id
		 left join oss_files file on file.id = l.file_id`
		if request.Status != "" {
			args = append(args, request.Status)
			where = append(where, fmt.Sprintf("l.result = $%d", len(args)))
		}
	default:
		selectClause = `select l.id, l.category, case when l.level='warning' then 'warn' else l.level end as level, actor.public_id as actor_id,
		        actor.username as actor_username,
		        l.action, l.method,l.status,l.latency_ms, l.created_at`
		fromClause = `from app_logs l left join users actor on actor.id = l.actor_id`
		args = append(args, request.Category)
		if request.Category == "admin_operation" {
			where = append(where, "(l.category = $1 or l.category = 'security')")
		} else {
			where = append(where, "l.category = $1")
		}
		if request.Level != "" {
			args = append(args, request.Level)
			if request.Level == "warn" {
				where = append(where, fmt.Sprintf("(l.level = $%d or l.level = 'warning')", len(args)))
			} else {
				where = append(where, fmt.Sprintf("l.level = $%d", len(args)))
			}
		}
		if request.Status != "" {
			status, _ := strconv.Atoi(request.Status)
			args = append(args, status)
			where = append(where, fmt.Sprintf("l.status = $%d", len(args)))
		}
	}

	if request.Query != "" {
		args = append(args, request.Query)
		where = append(where, fmt.Sprintf("l.search_document @@ websearch_to_tsquery('simple',$%d)", len(args)))
	}
	if request.From != nil {
		args = append(args, *request.From)
		where = append(where, fmt.Sprintf("l.created_at >= $%d", len(args)))
	}
	if request.To != nil {
		args = append(args, *request.To)
		where = append(where, fmt.Sprintf("l.created_at < $%d", len(args)))
	}
	if request.Cursor != nil {
		args = append(args, request.Cursor.CreatedAt, request.Cursor.ID)
		where = append(where, fmt.Sprintf("(l.created_at,l.id)<($%d,$%d)", len(args)-1, len(args)))
	}
	if len(where) == 0 {
		where = append(where, "true")
	}
	args = append(args, request.Limit+1)
	query := selectClause + "\n " + fromClause + "\n where " + strings.Join(where, " and ") +
		"\n order by l.created_at desc,l.id desc\n limit $" + strconv.Itoa(len(args))
	return query, args
}

func (s *Server) loadLogPage(ctx context.Context, request logPageRequest) (logPage, error) {
	query, args := logPageSQL(request)
	rows, err := s.db.Query(ctx, query, args...)
	if err != nil {
		return logPage{}, err
	}
	items, err := collectSimpleRows(rows)
	if err != nil {
		return logPage{}, err
	}

	page := logPage{Items: items}
	if len(page.Items) > request.Limit {
		page.HasMore = true
		page.Items = page.Items[:request.Limit]
	}
	if page.HasMore && len(page.Items) > 0 {
		last := page.Items[len(page.Items)-1]
		createdAt, createdOK := last["created_at"].(time.Time)
		id, idOK := logRowID(last["id"])
		if !createdOK || !idOK {
			return logPage{}, errors.New("log page row is missing its stable key")
		}
		page.NextCursor = encodeLogPageCursor(logPageCursor{
			Version: logPageCursorVersion, Scope: request.Scope,
			CreatedAt: createdAt.UTC(), ID: id,
		})
	}
	return page, nil
}

func logRowID(value any) (int64, bool) {
	switch typed := value.(type) {
	case int64:
		return typed, typed > 0
	case int32:
		return int64(typed), typed > 0
	case int:
		return int64(typed), typed > 0
	default:
		return 0, false
	}
}

func logCleanupStatements(cfg logRetentionConfig, requestedBatchSize int) []logCleanupStatement {
	batchSize := requestedBatchSize
	if batchSize <= 0 || batchSize > logCleanupBatchSize {
		batchSize = logCleanupBatchSize
	}
	daysFor := func(category string) int {
		if days, ok := cfg.CategoryDays[category]; ok && days > 0 {
			return days
		}
		return cfg.DefaultDays
	}
	statements := make([]logCleanupStatement, 0, len(appLogRetentionCategories)+4)
	for _, category := range appLogRetentionCategories {
		statements = append(statements, logCleanupStatement{
			Label: category, Table: "app_logs",
			SQL: `delete from app_logs where id in (
				select id from app_logs
				where category = $1 and created_at < now() - make_interval(days => $2::int)
				order by created_at,id limit $3 for update skip locked
			)`,
			Args: []any{category, daysFor(category), batchSize},
		})
	}
	for _, source := range logSources {
		if source.days == 0 || source.table == "app_logs" {
			continue
		}
		statements = append(statements, logCleanupStatement{
			Label: source.label, Table: source.table,
			SQL: `delete from ` + source.table + ` where id in (
				select id from ` + source.table + `
				where created_at < now() - make_interval(days => $1::int)
				order by created_at,id limit $2 for update skip locked
			)`,
			Args: []any{daysFor(source.label), batchSize},
		})
	}
	return statements
}

// A single privileged read carries an audited purpose. Never expose entire
// historical rows through the polling projection.
func (s *Server) adminLogDetail(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	var q struct {
		Category string `json:"category"`
		ID       int64  `json:"id"`
		Purpose  string `json:"purpose"`
	}
	if decodeJSON(r, &q) != nil || !validLogCategory(q.Category) || q.ID <= 0 || len(strings.TrimSpace(q.Purpose)) < 3 || len(q.Purpose) > 256 {
		writeError(w, 400, "invalid log detail request")
		return
	}
	src := logSourceFor(q.Category)
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, 503, "log unavailable")
		return
	}
	defer tx.Rollback(r.Context())
	actor, ok := requireCurrentWriteActor(w, r, tx)
	if !ok {
		return
	}
	if !claimsAllow(actor, "log.read") || !claimsAllow(actor, "log.write") {
		writeError(w, 403, "permission denied")
		return
	}
	fields := map[string]string{"app_logs": "target,ip,user_agent,path,payload", "permission_audit_logs": "payload", "user_login_logs": "account,ip,user_agent,reason", "oss_upload_logs": "object_key,original_name,ip,user_agent,message"}[src.table]
	sql := "select " + fields + " from " + src.table + " where id=$1"
	args := []any{q.ID}
	if src.table == "app_logs" {
		sql += " and category=$2"
		args = append(args, q.Category)
	}
	rows, err := querySimpleRowsWithContext(r.Context(), tx, sql, args...)
	if err != nil {
		writeError(w, 500, "log unavailable")
		return
	}
	if len(rows) == 0 {
		writeError(w, 404, "log not found")
		return
	}
	purpose, _ := redactLogText(q.Purpose)
	if recordAdminOperation(r, tx, "read_log_detail", fmt.Sprintf("%s/%d", q.Category, q.ID), 200, map[string]any{"purpose": purpose}) != nil || tx.Commit(r.Context()) != nil {
		writeError(w, 500, "audit failed")
		return
	}
	writeJSON(w, 200, rows[0])
}
