package httpapi

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/jackc/pgx/v5"

	"mcmods-cn-backend/internal/security"
)

const (
	maximumDraftRetentionSeconds   int32 = 365 * 24 * 60 * 60
	maximumDraftPayloadBytes             = 512 * 1024
	maximumActiveUserDrafts              = 64
	maximumCompletedUserDrafts           = 256
	maximumUserDraftStorageBytes         = 32 * 1024 * 1024
	userDraftWriteRateWindow             = 5 * time.Minute
	userDraftSharedWritesPerWindow       = 120
	userDraftLocalWritesPerWindow        = 30
	defaultUserDraftPageSize             = 30
	maximumUserDraftPageSize             = 50
	userDraftCategoryActive              = "active"
	userDraftCategoryCompleted           = "completed"
	userDraftReviewTargetServer          = "server"
)

var (
	errUserDraftPayloadTooLarge = errors.New("draft payload exceeds its byte budget")
	errUserDraftCountQuota      = errors.New("draft count quota exceeded")
	errUserDraftStorageQuota    = errors.New("draft storage quota exceeded")
)

type userDraftQuotaPolicy struct {
	MaximumActive    int64
	MaximumCompleted int64
	MaximumBytes     int64
}

var defaultUserDraftQuotaPolicy = userDraftQuotaPolicy{
	MaximumActive:    maximumActiveUserDrafts,
	MaximumCompleted: maximumCompletedUserDrafts,
	MaximumBytes:     maximumUserDraftStorageBytes,
}

type userDraftQuotaUsage struct {
	Active        int64
	Completed     int64
	Bytes         int64
	ExistingBytes int64
	HasExisting   bool
}

type upsertUserDraftRequest struct {
	Generation     int64           `json:"generation"`
	BaseRevision   int64           `json:"baseRevision"`
	ClientSequence int64           `json:"clientSequence"`
	DraftKey       string          `json:"draftKey"`
	ProjectKey     string          `json:"projectKey"`
	Kind           string          `json:"kind"`
	Title          string          `json:"title"`
	EditURL        string          `json:"editUrl"`
	Payload        json.RawMessage `json:"payload"`
}

type completeUserDraftRequest struct {
	upsertUserDraftRequest
	ProjectTitle         string `json:"projectTitle"`
	TargetURL            string `json:"targetUrl"`
	ChangeRequestID      string `json:"changeRequestId"`
	ReviewTargetType     string `json:"reviewTargetType"`
	ReviewTargetPublicID string `json:"reviewTargetPublicId"`
}

type userDraftSummary struct {
	Generation     int64 `json:"generation"`
	Revision       int64 `json:"revision"`
	ClientSequence int64 `json:"clientSequence"`
	internalID     int64
	ID             string     `json:"id"`
	DraftKey       string     `json:"draftKey"`
	ProjectKey     string     `json:"projectKey"`
	ProjectTitle   string     `json:"projectTitle"`
	Kind           string     `json:"kind"`
	Title          string     `json:"title"`
	EditURL        string     `json:"editUrl"`
	TargetURL      string     `json:"targetUrl"`
	Status         string     `json:"status"`
	StatusAt       time.Time  `json:"statusAt"`
	SubmittedAt    *time.Time `json:"submittedAt,omitempty"`
	ExpiresAt      time.Time  `json:"expiresAt"`
	CreatedAt      time.Time  `json:"createdAt"`
	UpdatedAt      time.Time  `json:"updatedAt"`
}

type userDraftDetail struct {
	userDraftSummary
	Payload json.RawMessage `json:"payload"`
}

type userDraftCursor struct {
	Category string    `json:"category"`
	StatusAt time.Time `json:"statusAt"`
	ID       int64     `json:"id"`
}

type userDraftListRequest struct {
	Category string
	Limit    int
	Cursor   *userDraftCursor
}

type userDraftQueryer interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}

type resolvedUserDraftAuthority struct {
	ChangeRequestID  any
	ReviewTargetType string
	ReviewTargetID   any
	Status           string
}

const userDraftSummaryColumns = `draft.id,draft.public_id,draft.draft_key,draft.project_key,draft.project_title,
	draft.kind,draft.title,draft.edit_url,draft.target_url,
	case
		when draft.submitted_at is null then 'draft'
 when coalesce(request.status,draft.submitted_status) in ('withdrawn','conflicted') then coalesce(request.status,draft.submitted_status)
		when request.status='approved' or (request.id is null and server.review_status='approved') or
			(request.id is null and server.id is null and draft.submitted_status='approved') then 'approved'
		when request.status='pending' or (request.id is null and server.review_status='pending') or
			(request.id is null and server.id is null and draft.submitted_status='pending') then 'reviewing'
		else 'rejected'
	end,
	coalesce(request.resolved_at,draft.submitted_at,draft.updated_at),draft.submitted_at,
	draft.expires_at,draft.created_at,draft.updated_at,draft.generation,draft.revision,draft.client_sequence`

const userDraftReviewTables = ` from user_drafts draft
	left join change_requests request on request.id=draft.change_request_id
	left join minecraft_servers server on draft.review_target_type='server' and server.id=draft.review_target_id`

func (item *userDraftSummary) scanDestinations() []any {
	return []any{&item.internalID, &item.ID, &item.DraftKey, &item.ProjectKey, &item.ProjectTitle, &item.Kind, &item.Title,
		&item.EditURL, &item.TargetURL, &item.Status, &item.StatusAt, &item.SubmittedAt,
		&item.ExpiresAt, &item.CreatedAt, &item.UpdatedAt, &item.Generation, &item.Revision, &item.ClientSequence}
}

func (s *Server) userDrafts(w http.ResponseWriter, r *http.Request) {
	claims := currentClaims(r)
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		request, err := parseUserDraftListRequest(r.URL.Query())
		if err != nil {
			writeAPIError(w, http.StatusBadRequest, "DRAFT_LIST_INVALID", "invalid draft list category, limit, or cursor", 0, nil)
			return
		}
		items, nextCursor, err := loadUserDraftPage(r.Context(), s.db, claims.Subject, request)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to load drafts")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"items":            items,
			"category":         request.Category,
			"nextCursor":       nextCursor,
			"retentionSeconds": draftRetentionSeconds(claims),
		})
	case http.MethodPost:
		retentionSeconds := draftRetentionSeconds(claims)
		if retentionSeconds <= 0 {
			writeError(w, http.StatusForbidden, "draft storage permission required")
			return
		}
		if !s.consumeUserDraftWriteBudget(w, r, claims.Subject) {
			return
		}
		var request upsertUserDraftRequest
		if err := decodeJSON(r, &request); err != nil {
			writeError(w, http.StatusBadRequest, "invalid draft payload")
			return
		}
		if len(request.Payload) > maximumDraftPayloadBytes {
			writeAPIError(w, http.StatusRequestEntityTooLarge, "DRAFT_PAYLOAD_TOO_LARGE", "draft payload exceeds its byte limit", 0, nil)
			return
		}
		normalizeUserDraftRequest(&request)
		if !validDraftRequest(request) {
			writeError(w, http.StatusBadRequest, "invalid draft fields")
			return
		}
		item, err := s.upsertActiveUserDraft(r, claims.Subject, request, retentionSeconds)
		if err != nil {
			if writeUserDraftQuotaError(w, err) {
				return
			}
			writeError(w, http.StatusInternalServerError, "failed to save draft")
			return
		}
		writeJSON(w, http.StatusOK, item)
	default:
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func parseUserDraftListRequest(values url.Values) (userDraftListRequest, error) {
	request := userDraftListRequest{
		Category: strings.ToLower(strings.TrimSpace(values.Get("category"))),
		Limit:    defaultUserDraftPageSize,
	}
	if request.Category == "" {
		request.Category = userDraftCategoryActive
	}
	if request.Category != userDraftCategoryActive && request.Category != userDraftCategoryCompleted {
		return userDraftListRequest{}, errors.New("invalid draft category")
	}
	if rawLimit := strings.TrimSpace(values.Get("limit")); rawLimit != "" {
		limit, err := strconv.Atoi(rawLimit)
		if err != nil || limit < 1 || limit > maximumUserDraftPageSize {
			return userDraftListRequest{}, errors.New("invalid draft page size")
		}
		request.Limit = limit
	}
	if rawCursor := strings.TrimSpace(values.Get("cursor")); rawCursor != "" {
		cursor, err := decodeUserDraftCursor(rawCursor)
		if err != nil || cursor.Category != request.Category {
			return userDraftListRequest{}, errors.New("invalid draft cursor")
		}
		request.Cursor = &cursor
	}
	return request, nil
}

func encodeUserDraftCursor(cursor userDraftCursor) string {
	raw, _ := json.Marshal(cursor)
	return base64.RawURLEncoding.EncodeToString(raw)
}

func decodeUserDraftCursor(value string) (userDraftCursor, error) {
	if len(value) > 512 {
		return userDraftCursor{}, errors.New("draft cursor is too large")
	}
	raw, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil {
		return userDraftCursor{}, err
	}
	var cursor userDraftCursor
	if err = json.Unmarshal(raw, &cursor); err != nil {
		return userDraftCursor{}, err
	}
	if (cursor.Category != userDraftCategoryActive && cursor.Category != userDraftCategoryCompleted) ||
		cursor.StatusAt.IsZero() || cursor.ID <= 0 {
		return userDraftCursor{}, errors.New("draft cursor fields are invalid")
	}
	return cursor, nil
}

func loadUserDraftPage(ctx context.Context, queryer userDraftQueryer, userID int64, request userDraftListRequest) ([]userDraftSummary, string, error) {
	var cursorAt any
	var cursorID int64
	if request.Cursor != nil {
		cursorAt = request.Cursor.StatusAt
		cursorID = request.Cursor.ID
	}
	rows, err := queryer.Query(ctx, "select "+userDraftSummaryColumns+userDraftReviewTables+`
		where draft.user_id=$1 and draft.expires_at>now()
		  and (($2='active' and draft.submitted_at is null) or ($2='completed' and draft.submitted_at is not null))
		  and ($3::timestamptz is null or
			(coalesce(request.resolved_at,draft.submitted_at,draft.updated_at),draft.id)<($3,$4::bigint))
		order by coalesce(request.resolved_at,draft.submitted_at,draft.updated_at) desc,draft.id desc
		limit $5`, userID, request.Category, cursorAt, cursorID, request.Limit+1)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	items := make([]userDraftSummary, 0, request.Limit+1)
	for rows.Next() {
		var item userDraftSummary
		if err = rows.Scan(item.scanDestinations()...); err != nil {
			return nil, "", err
		}
		items = append(items, item)
	}
	if err = rows.Err(); err != nil {
		return nil, "", err
	}
	if len(items) <= request.Limit {
		return items, "", nil
	}
	last := items[request.Limit-1]
	nextCursor := encodeUserDraftCursor(userDraftCursor{Category: request.Category, StatusAt: last.StatusAt, ID: last.internalID})
	return items[:request.Limit], nextCursor, nil
}

func (s *Server) upsertActiveUserDraft(r *http.Request, userID int64, request upsertUserDraftRequest, retentionSeconds int32) (userDraftSummary, error) {
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		return userDraftSummary{}, err
	}
	defer tx.Rollback(r.Context())
	if err = enforceUserDraftQuota(r.Context(), tx, userID, request.DraftKey, request.Payload, false, defaultUserDraftQuotaPolicy); err != nil {
		return userDraftSummary{}, err
	}
	if err = checkDraftVersion(r.Context(), tx, userID, &request); err != nil {
		return userDraftSummary{}, err
	}
	var item userDraftSummary
	row := tx.QueryRow(r.Context(), `insert into user_drafts(user_id,draft_key,project_key,kind,title,edit_url,payload,expires_at,generation,client_sequence)
 values($1,$2,$3,$4,$5,$6,$7::jsonb,clock_timestamp()+($8::bigint*interval '1 second'),$9,$10)
 on conflict(user_id,draft_key) where submitted_at is null do update set project_key=excluded.project_key,
 kind=excluded.kind,title=excluded.title,edit_url=excluded.edit_url,payload=excluded.payload,
 expires_at=excluded.expires_at,updated_at=clock_timestamp(),revision=user_drafts.revision+1,client_sequence=excluded.client_sequence
 returning id,public_id,draft_key,project_key,project_title,kind,title,edit_url,target_url,
 'draft',updated_at,submitted_at,expires_at,created_at,updated_at,generation,revision,client_sequence`,
		userID, request.DraftKey, request.ProjectKey, request.Kind, request.Title, request.EditURL, request.Payload, retentionSeconds, request.Generation, request.ClientSequence)
	if err = row.Scan(item.scanDestinations()...); err != nil {
		return userDraftSummary{}, err
	}
	if err = tx.Commit(r.Context()); err != nil {
		return userDraftSummary{}, err
	}
	return item, nil
}

func (s *Server) completeUserDraft(w http.ResponseWriter, r *http.Request) {
	claims := currentClaims(r)
	retentionSeconds := draftRetentionSeconds(claims)
	if retentionSeconds <= 0 {
		writeError(w, http.StatusForbidden, "draft storage permission required")
		return
	}
	if !s.consumeUserDraftWriteBudget(w, r, claims.Subject) {
		return
	}
	var request completeUserDraftRequest
	if err := decodeJSON(r, &request); err != nil {
		writeError(w, http.StatusBadRequest, "invalid draft payload")
		return
	}
	if len(request.Payload) > maximumDraftPayloadBytes {
		writeAPIError(w, http.StatusRequestEntityTooLarge, "DRAFT_PAYLOAD_TOO_LARGE", "draft payload exceeds its byte limit", 0, nil)
		return
	}
	normalizeCompleteUserDraftRequest(&request)
	if !validDraftRequest(request.upsertUserDraftRequest) || !validCompleteUserDraftRequest(request) {
		writeError(w, http.StatusBadRequest, "invalid draft completion fields")
		return
	}

	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to complete draft")
		return
	}
	defer tx.Rollback(r.Context())

	authority, err := resolveUserDraftAuthority(r.Context(), tx, claims.Subject, request)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeError(w, http.StatusBadRequest, "review authority does not belong to the current user")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to resolve draft review authority")
		return
	}
	if err = lockUserDraftQuota(r.Context(), tx, claims.Subject); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to lock draft storage")
		return
	}
	// Every accepted server submission creates its own minecraft_servers row,
	// including a new submission for an address that was previously rejected.
	completionKey := "server:" + request.ReviewTargetPublicID
	if request.ChangeRequestID != "" {
		completionKey = "change:" + request.ChangeRequestID
	}
	var completed bool
	if err = tx.QueryRow(r.Context(), `select exists(select 1 from user_drafts
		where user_id=$1 and submitted_at is not null and expires_at>now() and
			(completion_key=$2 or (completion_key is null and (change_request_id=$3 or review_target_id=$4))))`,
		claims.Subject, completionKey, authority.ChangeRequestID, authority.ReviewTargetID).Scan(&completed); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to check draft completion")
		return
	}
	if completed {
		skipRequestActivity(r)
		writeJSON(w, http.StatusOK, map[string]any{"completed": true})
		return
	}
	if err = checkLockedUserDraftQuota(r.Context(), tx, claims.Subject, request.DraftKey, request.Payload, true, defaultUserDraftQuotaPolicy); err != nil {
		if writeUserDraftQuotaError(w, err) {
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to reserve submitted draft storage")
		return
	}

	if err = checkDraftVersion(r.Context(), tx, claims.Subject, &request.upsertUserDraftRequest); err != nil {
		if !writeUserDraftQuotaError(w, err) {
			writeError(w, 503, "failed to validate draft revision")
		}
		return
	}
	_, err = tx.Exec(r.Context(), `with saved as (
 update user_drafts set project_key=$3,kind=$4,title=$5,edit_url=$6,payload=$7::jsonb,expires_at=clock_timestamp()+($8::bigint*interval '1 second'),
 project_title=$9,target_url=$10,change_request_id=$11,review_target_type=$12,review_target_id=$13,submitted_status=$14,completion_key=$15,
 submitted_at=clock_timestamp(),updated_at=clock_timestamp(),revision=revision+1,client_sequence=$17
 where user_id=$1 and draft_key=$2 and submitted_at is null returning id)
 insert into user_drafts(user_id,draft_key,project_key,kind,title,edit_url,payload,expires_at,project_title,target_url,change_request_id,review_target_type,review_target_id,
 submitted_status,completion_key,generation,client_sequence,submitted_at)
 select $1,$2,$3,$4,$5,$6,$7::jsonb,clock_timestamp()+($8::bigint*interval '1 second'),$9,$10,$11,$12,$13,$14,$15,$16,$17,clock_timestamp()
 where not exists(select from saved)`, claims.Subject, request.DraftKey, request.ProjectKey, request.Kind, request.Title, request.EditURL, request.Payload, retentionSeconds,
		request.ProjectTitle, request.TargetURL, authority.ChangeRequestID, authority.ReviewTargetType, authority.ReviewTargetID, authority.Status, completionKey, request.Generation, request.ClientSequence)
	if err != nil {
		writeError(w, 500, "failed to complete draft")
		return
	}
	if err = tx.Commit(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to complete draft")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"completed": true})
}

func resolveUserDraftAuthority(ctx context.Context, tx pgx.Tx, userID int64, request completeUserDraftRequest) (resolvedUserDraftAuthority, error) {
	if request.ChangeRequestID != "" {
		var internalID int64
		var status string
		err := tx.QueryRow(ctx, `select id,status from change_requests where public_id=$1 and submitted_by=$2`,
			request.ChangeRequestID, userID).Scan(&internalID, &status)
		if err != nil {
			return resolvedUserDraftAuthority{}, err
		}
		return resolvedUserDraftAuthority{ChangeRequestID: internalID, Status: normalizeDraftAuthorityStatus(status)}, nil
	}
	var internalID int64
	var status string
	err := tx.QueryRow(ctx, `select id,review_status from minecraft_servers where public_id=$1 and submitted_by=$2`,
		request.ReviewTargetPublicID, userID).Scan(&internalID, &status)
	if err != nil {
		return resolvedUserDraftAuthority{}, err
	}
	return resolvedUserDraftAuthority{
		ReviewTargetType: userDraftReviewTargetServer,
		ReviewTargetID:   internalID,
		Status:           normalizeDraftAuthorityStatus(status),
	}, nil
}

func (s *Server) userDraftItem(w http.ResponseWriter, r *http.Request) {
	claims := currentClaims(r)
	draftID := strings.TrimSpace(r.PathValue("draftId"))
	if !validCatalogPublicID(draftID) {
		writeError(w, http.StatusNotFound, "draft not found")
		return
	}
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		var item userDraftDetail
		row := s.db.QueryRow(r.Context(), "select "+userDraftSummaryColumns+",draft.payload"+userDraftReviewTables+`
			where draft.public_id=$1 and draft.user_id=$2 and draft.expires_at>now()`, draftID, claims.Subject)
		err := row.Scan(append(item.scanDestinations(), &item.Payload)...)
		if err == pgx.ErrNoRows {
			writeError(w, http.StatusNotFound, "draft not found")
			return
		}
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to load draft")
			return
		}
		writeJSON(w, http.StatusOK, item)
	case http.MethodDelete:
		tx, err := s.db.Begin(r.Context())
		if err != nil {
			writeError(w, 503, "draft unavailable")
			return
		}
		defer tx.Rollback(r.Context())
		if err = lockUserDraftQuota(r.Context(), tx, claims.Subject); err != nil {
			writeError(w, 503, "draft unavailable")
			return
		}
		command, err := tx.Exec(r.Context(), `delete from user_drafts where public_id=$1 and user_id=$2`, draftID, claims.Subject)
		if err == nil {
			err = tx.Commit(r.Context())
		}
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to delete draft")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"deleted": command.RowsAffected() > 0})
	default:
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func normalizeUserDraftRequest(request *upsertUserDraftRequest) {
	request.DraftKey = strings.TrimSpace(request.DraftKey)
	request.ProjectKey = strings.TrimSpace(request.ProjectKey)
	request.Kind = strings.TrimSpace(request.Kind)
	request.Title = strings.TrimSpace(request.Title)
	request.EditURL = strings.TrimSpace(request.EditURL)
}

func normalizeCompleteUserDraftRequest(request *completeUserDraftRequest) {
	normalizeUserDraftRequest(&request.upsertUserDraftRequest)
	request.ProjectTitle = strings.TrimSpace(request.ProjectTitle)
	request.TargetURL = strings.TrimSpace(request.TargetURL)
	request.ChangeRequestID = strings.ToLower(strings.TrimSpace(request.ChangeRequestID))
	request.ReviewTargetType = strings.ToLower(strings.TrimSpace(request.ReviewTargetType))
	request.ReviewTargetPublicID = strings.ToLower(strings.TrimSpace(request.ReviewTargetPublicID))
}

func normalizeDraftAuthorityStatus(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "approved":
		return "approved"
	case "pending", "conflicted", "withdrawn":
		return strings.ToLower(strings.TrimSpace(value))
	default:
		return "rejected"
	}
}

func validCompleteUserDraftRequest(request completeUserDraftRequest) bool {
	if request.ProjectTitle == "" || len([]rune(request.ProjectTitle)) > 200 || !validDraftEditURL(request.TargetURL) {
		return false
	}
	if request.ChangeRequestID != "" && !validCatalogPublicID(request.ChangeRequestID) {
		return false
	}
	if request.ChangeRequestID != "" {
		return request.ReviewTargetType == "" && request.ReviewTargetPublicID == ""
	}
	return request.ReviewTargetType == userDraftReviewTargetServer && validCatalogPublicID(request.ReviewTargetPublicID)
}

func draftRetentionSeconds(claims security.Claims) int32 {
	value := claimsNumericPermissionValue(claims, "user.draft.retention_seconds")
	if value <= 0 {
		return 0
	}
	if value > maximumDraftRetentionSeconds {
		return maximumDraftRetentionSeconds
	}
	return value
}

func validDraftRequest(request upsertUserDraftRequest) bool {
	if request.DraftKey == "" || len(request.DraftKey) > 255 || containsControlCharacter(request.DraftKey) ||
		request.ProjectKey == "" || len(request.ProjectKey) > 255 || containsControlCharacter(request.ProjectKey) ||
		request.Kind == "" || len(request.Kind) > 64 || containsControlCharacter(request.Kind) ||
		len([]rune(request.Title)) > 200 || !validDraftEditURL(request.EditURL) || len(request.Payload) > maximumDraftPayloadBytes {
		return false
	}
	var payload map[string]json.RawMessage
	return len(request.Payload) > 0 && json.Unmarshal(request.Payload, &payload) == nil && payload != nil
}

func writeUserDraftQuotaError(w http.ResponseWriter, err error) bool {
	var e *draftWriteError
	var details any
	if errors.As(err, &e) {
		details = e.details
	}
	if errors.Is(err, errDraftChanged) {
		writeAPIError(w, 409, "DRAFT_CONFLICT", "草稿已更新或已结束，请保留本地副本", 0, details)
		return true
	}
	switch {
	case errors.Is(err, errUserDraftPayloadTooLarge):
		writeAPIError(w, http.StatusRequestEntityTooLarge, "DRAFT_PAYLOAD_TOO_LARGE", "draft payload exceeds its byte limit", 0, nil)
	case errors.Is(err, errUserDraftCountQuota):
		writeAPIError(w, http.StatusConflict, "DRAFT_COUNT_LIMIT", "draft count limit reached", 0, details)
	case errors.Is(err, errUserDraftStorageQuota):
		writeAPIError(w, http.StatusConflict, "DRAFT_STORAGE_LIMIT", "draft storage limit reached", 0, details)
	default:
		return false
	}
	return true
}

func (s *Server) consumeUserDraftWriteBudget(w http.ResponseWriter, r *http.Request, userID int64) bool {
	limit := s.cache.ConsumeRateLimitPolicy(r.Context(), "user-draft-write:"+strconv.FormatInt(userID, 10),
		userDraftSharedWritesPerWindow, userDraftLocalWritesPerWindow, userDraftWriteRateWindow)
	if limit.Allowed {
		return true
	}
	writeRateLimitError(w, limit, "DRAFT_WRITE_RATE_LIMIT", "draft write rate exceeded")
	return false
}

func enforceUserDraftQuota(ctx context.Context, tx pgx.Tx, userID int64, draftKey string, payload json.RawMessage,
	completing bool, policy userDraftQuotaPolicy) error {
	if err := lockUserDraftQuota(ctx, tx, userID); err != nil {
		return err
	}
	return checkLockedUserDraftQuota(ctx, tx, userID, draftKey, payload, completing, policy)
}

func lockUserDraftQuota(ctx context.Context, tx pgx.Tx, userID int64) error {
	_, err := tx.Exec(ctx, `select pg_advisory_xact_lock(hashtextextended('user-draft-quota:'||$1::bigint::text,0))`, userID)
	return err
}

func checkLockedUserDraftQuota(ctx context.Context, tx pgx.Tx, userID int64, draftKey string, payload json.RawMessage,
	completing bool, policy userDraftQuotaPolicy) error {
	if len(payload) == 0 || len(payload) > maximumDraftPayloadBytes {
		return errUserDraftPayloadTooLarge
	}
	if _, err := tx.Exec(ctx, `delete from user_drafts where user_id=$1 and expires_at<=clock_timestamp()`, userID); err != nil {
		return err
	}
	var usage userDraftQuotaUsage
	var incomingBytes int64
	err := tx.QueryRow(ctx, `select
		count(*) filter(where submitted_at is null),
		count(distinct coalesce(substring(completion_key from '^[^:]+:[^:]+'),
 (select 'change:'||public_id from change_requests where id=user_drafts.change_request_id),
 (select 'server:'||public_id from minecraft_servers where id=user_drafts.review_target_id))) filter(where submitted_at is not null),
		coalesce(sum(payload_bytes),0),
		coalesce(max(payload_bytes) filter(where submitted_at is null and draft_key=$2),0),
		coalesce(bool_or(submitted_at is null and draft_key=$2),false),
		octet_length($3::jsonb::text)
		from user_drafts where user_id=$1`, userID, draftKey, payload).Scan(
		&usage.Active, &usage.Completed, &usage.Bytes, &usage.ExistingBytes, &usage.HasExisting, &incomingBytes)
	if err != nil {
		return err
	}
	if incomingBytes > maximumDraftPayloadBytes {
		return errUserDraftPayloadTooLarge
	}
	if err = evaluateUserDraftQuota(usage, incomingBytes, completing, policy); err != nil {
		category, used, limit, delta := "storage", usage.Bytes, policy.MaximumBytes, incomingBytes-usage.ExistingBytes
		if errors.Is(err, errUserDraftCountQuota) {
			category, used, limit, delta = "active", usage.Active, policy.MaximumActive, 1
			if completing {
				category, used, limit = "completed", usage.Completed, policy.MaximumCompleted
			}
		}
		return &draftWriteError{err, map[string]any{"category": category, "used": used, "limit": limit, "excess": used + delta - limit, "active": usage.Active, "completed": usage.Completed}}
	}
	return nil
}

func evaluateUserDraftQuota(usage userDraftQuotaUsage, incomingBytes int64, completing bool, policy userDraftQuotaPolicy) error {
	if usage.HasExisting {
		usage.Active--
		usage.Bytes -= usage.ExistingBytes
	}
	if completing {
		usage.Completed++
	} else {
		usage.Active++
	}
	usage.Bytes += incomingBytes
	if usage.Active > policy.MaximumActive || usage.Completed > policy.MaximumCompleted {
		return errUserDraftCountQuota
	}
	if usage.Bytes > policy.MaximumBytes {
		return errUserDraftStorageQuota
	}
	return nil
}

func validDraftEditURL(value string) bool {
	if value == "" || len(value) > 1000 || !strings.HasPrefix(value, "/") || strings.HasPrefix(value, "//") || strings.Contains(value, "\\") {
		return false
	}
	parsed, err := url.Parse(value)
	return err == nil && !parsed.IsAbs() && parsed.Host == ""
}

func containsControlCharacter(value string) bool {
	return strings.IndexFunc(value, unicode.IsControl) >= 0
}

var errDraftChanged = errors.New("draft changed")

type draftWriteError struct {
	cause   error
	details any
}

func (e *draftWriteError) Error() string { return e.cause.Error() }
func (e *draftWriteError) Unwrap() error { return e.cause }

// Caller holds the owner quota lock. A compact generation survives deletion
// and retention cleanup so stale first saves cannot resurrect closed drafts.
func checkDraftVersion(ctx context.Context, tx pgx.Tx, uid int64, req *upsertUserDraftRequest) error {
	if _, err := tx.Exec(ctx, `insert into draft_generations(user_id,draft_key) values($1,$2) on conflict do nothing`, uid, req.DraftKey); err != nil {
		return err
	}
	var gen, rev, seq int64
	var id string
	err := tx.QueryRow(ctx, `select g.generation,coalesce(d.revision,0),coalesce(d.client_sequence,0),coalesce(d.public_id,'')
 from draft_generations g left join user_drafts d on d.user_id=g.user_id and d.draft_key=g.draft_key and d.submitted_at is null
 where g.user_id=$1 and g.draft_key=$2 for update of g`, uid, req.DraftKey).Scan(&gen, &rev, &seq, &id)
	if err != nil {
		return err
	}
	if req.Generation == 0 {
		req.Generation = 1
	}
	if req.ClientSequence == 0 && rev == 0 {
		req.ClientSequence = 1
	}
	if req.Generation != gen || req.BaseRevision != rev || req.ClientSequence <= seq {
		return &draftWriteError{errDraftChanged, map[string]any{"generation": gen, "revision": rev, "clientSequence": seq, "id": id, "recoveryPayload": req.Payload}}
	}
	return nil
}
