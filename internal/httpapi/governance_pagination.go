package httpapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	governancePageCursorVersion     = 1
	governanceMaximumPageLimit      = 100
	governanceMaximumPageCursorSize = 2048
)

type governancePageRequest struct {
	Viewer           int64
	Mine             bool
	UserID, RecordID string
	Scope            string
	Status           string
	Limit            int
	Cursor           *governancePageCursor
}

type governancePageCursor struct {
	Version   int       `json:"v"`
	Scope     string    `json:"scope"`
	CreatedAt time.Time `json:"createdAt"`
	ID        int64     `json:"id"`
}

type ownReportListItem struct {
	InternalID int64      `json:"-"`
	ID         string     `json:"id"`
	TargetType string     `json:"targetType"`
	TargetID   string     `json:"targetId"`
	ReasonCode string     `json:"reasonCode"`
	Status     string     `json:"status"`
	CreatedAt  time.Time  `json:"createdAt"`
	ResolvedAt *time.Time `json:"resolvedAt"`
}

type adminReportListItem struct {
	LockVersion          int64      `json:"lockVersion"`
	ClaimedByCurrentUser bool       `json:"claimedByCurrentUser"`
	ClaimedByName        *string    `json:"claimedByName"`
	ClaimedByID          *string    `json:"claimedById"`
	InternalID           int64      `json:"-"`
	ID                   string     `json:"id"`
	TargetType           string     `json:"targetType"`
	TargetID             string     `json:"targetId"`
	ReasonCode           string     `json:"reasonCode"`
	Status               string     `json:"status"`
	ReporterID           string     `json:"reporterId"`
	ReporterName         string     `json:"reporterName"`
	CreatedAt            time.Time  `json:"createdAt"`
	ClaimedAt            *time.Time `json:"claimedAt"`
}

type blackroomListItem struct {
	InternalID   int64      `json:"-"`
	ID           string     `json:"id"`
	UserID       string     `json:"userId"`
	Username     string     `json:"username"`
	AvatarURL    string     `json:"avatarUrl"`
	ReasonCode   string     `json:"reasonCode"`
	CustomReason string     `json:"customReason"`
	Status       string     `json:"status"`
	StartsAt     time.Time  `json:"startsAt"`
	EndsAt       *time.Time `json:"endsAt"`
	RevokedAt    *time.Time `json:"revokedAt"`
	CreatedAt    time.Time  `json:"-"`
}

type adminBlackroomListItem struct {
	InternalID           int64      `json:"-"`
	ID                   string     `json:"id"`
	UserID               string     `json:"userId"`
	Username             string     `json:"username"`
	AvatarURL            string     `json:"avatarUrl"`
	ReasonCode           string     `json:"reasonCode"`
	CustomReason         string     `json:"customReason"`
	Status               string     `json:"status"`
	StartsAt             time.Time  `json:"startsAt"`
	EndsAt               *time.Time `json:"endsAt"`
	RevokedAt            *time.Time `json:"revokedAt"`
	PublicRecordMarkdown string     `json:"publicRecordMarkdown"`
	InternalNote         string     `json:"internalNote"`
	ModeratorID          string     `json:"moderatorId"`
	ModeratorName        string     `json:"moderatorName"`
	RevokedByID          string     `json:"revokedById"`
	RevokedByName        string     `json:"revokedByName"`
	RevokeReason         string     `json:"revokeReason"`
	CreatedAt            time.Time  `json:"-"`
}

type ownReportPage struct {
	Items      []ownReportListItem `json:"items"`
	Limit      int                 `json:"limit"`
	HasMore    bool                `json:"hasMore"`
	NextCursor string              `json:"nextCursor"`
}

type adminReportPage struct {
	Items      []adminReportListItem `json:"items"`
	Limit      int                   `json:"limit"`
	HasMore    bool                  `json:"hasMore"`
	NextCursor string                `json:"nextCursor"`
}

type blackroomPage struct {
	Items      []blackroomListItem `json:"items"`
	Limit      int                 `json:"limit"`
	HasMore    bool                `json:"hasMore"`
	NextCursor string              `json:"nextCursor"`
}

type adminBlackroomPage struct {
	Items      []adminBlackroomListItem `json:"items"`
	Limit      int                      `json:"limit"`
	HasMore    bool                     `json:"hasMore"`
	NextCursor string                   `json:"nextCursor"`
}

const ownReportPageSQL = `select report.id,report.public_id,report.target_type,report.target_public_id,
	report.reason_code,report.status,report.created_at,report.resolved_at
from reports report
where report.reporter_id=$1
	and ($2::timestamptz is null or (report.created_at,report.id)<($2::timestamptz,$3::bigint))
order by report.created_at desc,report.id desc
limit $4`

const adminReportPageSQL = `select report.id,report.public_id,report.target_type,report.target_public_id,
	report.reason_code,report.status,reporter.public_id,reporter.username,report.created_at,report.claimed_at,report.lock_version,coalesce(report.claimed_by=$5,false),owner.public_id,owner.username
from reports report left join users owner on owner.id=report.claimed_by
join users reporter on reporter.id=report.reporter_id
where report.status=$1 and (not $6 or report.claimed_by=$5)
	and ($2::timestamptz is null or (report.created_at,report.id)>($2::timestamptz,$3::bigint))
order by report.created_at,report.id
limit $4`

const blackroomPageSQL = `select ban.id,ban.public_id,u.public_id,ban.username_snapshot,ban.avatar_snapshot,
	ban.reason_code,ban.custom_reason,ban.status,ban.starts_at,ban.ends_at,ban.revoked_at,ban.created_at,statement_timestamp()
from ban_records ban
join users u on u.id=ban.user_id
where ($1::timestamptz is null or (ban.created_at,ban.id)<($1::timestamptz,$2::bigint))
order by ban.created_at desc,ban.id desc
limit $3`

const adminBlackroomPageSQL = `select ban.id,ban.public_id,u.public_id,ban.username_snapshot,ban.avatar_snapshot,
	ban.reason_code,ban.custom_reason,ban.status,ban.starts_at,ban.ends_at,ban.revoked_at,ban.created_at,statement_timestamp(),
	ban.public_record_markdown,ban.internal_note,moderator.public_id,moderator.username,
	coalesce(revoker.public_id,''),coalesce(revoker.username,''),ban.revoke_reason
from ban_records ban
join users u on u.id=ban.user_id
join users moderator on moderator.id=ban.moderator_id
left join users revoker on revoker.id=ban.revoked_by
where ($4='' or u.public_id=$4) and ($5='' or ban.public_id=$5) and ($1::timestamptz is null or (ban.created_at,ban.id)<($1::timestamptz,$2::bigint))
order by ban.created_at desc,ban.id desc
limit $3`

func parseOwnReportPageRequest(values url.Values, reporterID int64) (governancePageRequest, error) {
	return parseGovernancePageRequest(values, "reports:own", strconv.FormatInt(reporterID, 10), 20, false)
}

func parseAdminReportPageRequest(values url.Values, viewers ...int64) (governancePageRequest, error) {
	var viewer int64
	if len(viewers) > 0 {
		viewer = viewers[0]
	}
	mine := values.Get("mine")
	if mine != "" && mine != "true" && mine != "false" {
		return governancePageRequest{}, errors.New("invalid mine filter")
	}
	status := strings.TrimSpace(values.Get("status"))
	if status == "" && mine == "true" {
		status = "in_review"
	}
	if status == "" {
		status = "pending"
	}
	if !validReportPageStatus(status) {
		return governancePageRequest{}, errors.New("举报状态不正确")
	}
	request, err := parseGovernancePageRequest(values, "reports:admin", status+":"+mine+":"+strconv.FormatInt(viewer, 10), 50, true)
	request.Viewer = viewer
	request.Mine = mine == "true"
	request.Status = status
	return request, err
}

func parsePublicBlackroomPageRequest(values url.Values) (governancePageRequest, error) {
	return parseGovernancePageRequest(values, "blackroom", "public", 30, false)
}

func parseAdminBlackroomPageRequest(values url.Values) (governancePageRequest, error) {
	user, id := values.Get("userId"), values.Get("id")
	if user != "" && !validCatalogPublicID(user) || id != "" && !validCatalogPublicID(id) {
		return governancePageRequest{}, errors.New("invalid ban filter")
	}
	req, err := parseGovernancePageRequest(values, "blackroom:admin", user+":"+id, 30, false)
	req.UserID, req.RecordID = user, id
	return req, err
}

func parseGovernancePageRequest(values url.Values, kind, qualifier string, defaultLimit int, allowStatus bool) (governancePageRequest, error) {
	allowed := map[string]bool{"limit": true, "cursor": true}
	if kind == "blackroom:admin" {
		allowed["userId"] = true
		allowed["id"] = true
	}
	if allowStatus {
		allowed["status"] = true
		allowed["mine"] = true
	}
	for name, entries := range values {
		if !allowed[name] || len(entries) != 1 {
			return governancePageRequest{}, errors.New("治理列表分页参数不正确")
		}
	}
	limit, validLimit := parsePageLimit(values.Get("limit"), defaultLimit, governanceMaximumPageLimit)
	if !validLimit {
		return governancePageRequest{}, errors.New("治理列表分页大小不正确")
	}
	scope := governancePageScope(kind, qualifier, limit)
	cursor, err := decodeGovernancePageCursor(values.Get("cursor"), scope)
	if err != nil {
		return governancePageRequest{}, err
	}
	return governancePageRequest{Scope: scope, Limit: limit, Cursor: cursor}, nil
}

func validReportPageStatus(status string) bool {
	switch status {
	case "pending", "in_review", "resolved_valid", "resolved_invalid", "cancelled":
		return true
	default:
		return false
	}
}

func governancePageScope(kind, qualifier string, limit int) string {
	payload, _ := json.Marshal(struct {
		Version   int    `json:"version"`
		Kind      string `json:"kind"`
		Qualifier string `json:"qualifier"`
		Limit     int    `json:"limit"`
	}{governancePageCursorVersion, kind, qualifier, limit})
	digest := sha256.Sum256(payload)
	return hex.EncodeToString(digest[:16])
}

func encodeGovernancePageCursor(cursor governancePageCursor) string {
	payload, _ := json.Marshal(cursor)
	return base64.RawURLEncoding.EncodeToString(payload)
}

func decodeGovernancePageCursor(raw, scope string) (*governancePageCursor, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	if len(raw) > governanceMaximumPageCursorSize*2 {
		return nil, errors.New("治理列表分页游标不正确")
	}
	payload, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil || len(payload) == 0 || len(payload) > governanceMaximumPageCursorSize {
		return nil, errors.New("治理列表分页游标不正确")
	}
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.DisallowUnknownFields()
	var cursor governancePageCursor
	if err = decoder.Decode(&cursor); err != nil {
		return nil, errors.New("治理列表分页游标不正确")
	}
	if ensureJSONEOF(decoder) != nil || cursor.Version != governancePageCursorVersion ||
		cursor.Scope != scope || cursor.CreatedAt.IsZero() || cursor.ID <= 0 {
		return nil, errors.New("治理列表分页游标不正确")
	}
	cursor.CreatedAt = cursor.CreatedAt.UTC()
	return &cursor, nil
}

func governancePagePosition(request governancePageRequest) (any, int64) {
	if request.Cursor == nil {
		return nil, 0
	}
	return request.Cursor.CreatedAt, request.Cursor.ID
}

func governanceNextCursor(request governancePageRequest, createdAt time.Time, id int64) string {
	return encodeGovernancePageCursor(governancePageCursor{
		Version: governancePageCursorVersion, Scope: request.Scope, CreatedAt: createdAt.UTC(), ID: id,
	})
}

func (s *Server) queryOwnReportPage(ctx context.Context, reporterID int64, request governancePageRequest) (ownReportPage, error) {
	createdAt, id := governancePagePosition(request)
	rows, err := s.db.Query(ctx, ownReportPageSQL, reporterID, createdAt, id, request.Limit+1)
	if err != nil {
		return ownReportPage{}, err
	}
	items, err := collectOwnReportRows(rows, request.Limit+1)
	if err != nil {
		return ownReportPage{}, err
	}
	items, hasMore, nextCursor := governancePageTail(items, request, func(v ownReportListItem) (time.Time, int64) { return v.CreatedAt, v.InternalID })

	return ownReportPage{Items: items, Limit: request.Limit, HasMore: hasMore, NextCursor: nextCursor}, nil
}

func collectOwnReportRows(rows checkedRows, capacity int) ([]ownReportListItem, error) {
	defer rows.Close()
	items := make([]ownReportListItem, 0, capacity)
	for rows.Next() {
		var item ownReportListItem
		if err := rows.Scan(&item.InternalID, &item.ID, &item.TargetType, &item.TargetID, &item.ReasonCode,
			&item.Status, &item.CreatedAt, &item.ResolvedAt); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

func (s *Server) queryAdminReportPage(ctx context.Context, request governancePageRequest) (adminReportPage, error) {
	createdAt, id := governancePagePosition(request)
	rows, err := s.db.Query(ctx, adminReportPageSQL, request.Status, createdAt, id, request.Limit+1, request.Viewer, request.Mine)
	if err != nil {
		return adminReportPage{}, err
	}
	items, err := collectAdminReportRows(rows, request.Limit+1)
	if err != nil {
		return adminReportPage{}, err
	}
	items, hasMore, nextCursor := governancePageTail(items, request, func(v adminReportListItem) (time.Time, int64) { return v.CreatedAt, v.InternalID })

	return adminReportPage{Items: items, Limit: request.Limit, HasMore: hasMore, NextCursor: nextCursor}, nil
}

func collectAdminReportRows(rows checkedRows, capacity int) ([]adminReportListItem, error) {
	defer rows.Close()
	items := make([]adminReportListItem, 0, capacity)
	for rows.Next() {
		var item adminReportListItem
		if err := rows.Scan(&item.InternalID, &item.ID, &item.TargetType, &item.TargetID, &item.ReasonCode,
			&item.Status, &item.ReporterID, &item.ReporterName, &item.CreatedAt, &item.ClaimedAt, &item.LockVersion, &item.ClaimedByCurrentUser, &item.ClaimedByID, &item.ClaimedByName); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

// The moderation record keeps the original URL. Both list audiences display a
// historical avatar only while it is still available to a public viewer.
func (s *Server) resolveBlackroomAvatars(ctx context.Context, fields []*string) error {
	var targets []*string
	for _, field := range fields {
		if *field != "" {
			targets = append(targets, field)
		}
	}
	if len(targets) == 0 {
		return nil
	}
	cfg, err := s.ossConfigFromSettingsStrictWithQueryer(ctx, s.db)
	if err != nil {
		return err
	}
	return resolveImageFields(targets, func(urls []string) ([]string, error) {
		return s.resolveStoredOSSImageURLsForViewer(ctx, cfg, urls, 0)
	})
}

func (s *Server) queryPublicBlackroomPage(ctx context.Context, request governancePageRequest) (blackroomPage, error) {
	createdAt, id := governancePagePosition(request)
	rows, err := s.db.Query(ctx, blackroomPageSQL, createdAt, id, request.Limit+1)
	if err != nil {
		return blackroomPage{}, err
	}
	items, err := collectPublicBlackroomRows(rows, request.Limit+1)
	if err != nil {
		return blackroomPage{}, err
	}
	items, hasMore, nextCursor := governancePageTail(items, request, func(v blackroomListItem) (time.Time, int64) { return v.CreatedAt, v.InternalID })
	avatarFields := pageAvatarFields(items, func(v *blackroomListItem) *string { return &v.AvatarURL })
	if err := s.resolveBlackroomAvatars(ctx, avatarFields); err != nil {
		return blackroomPage{}, err
	}
	return blackroomPage{Items: items, Limit: request.Limit, HasMore: hasMore, NextCursor: nextCursor}, nil
}

func collectPublicBlackroomRows(rows checkedRows, capacity int) ([]blackroomListItem, error) {
	defer rows.Close()
	items := make([]blackroomListItem, 0, capacity)
	for rows.Next() {
		var item blackroomListItem
		var storedStatus string
		var asOf time.Time
		if err := rows.Scan(&item.InternalID, &item.ID, &item.UserID, &item.Username, &item.AvatarURL,
			&item.ReasonCode, &item.CustomReason, &storedStatus, &item.StartsAt, &item.EndsAt, &item.RevokedAt,
			&item.CreatedAt, &asOf); err != nil {
			return nil, err
		}
		item.Status = publicBanStatus(storedStatus, item.EndsAt, item.RevokedAt, asOf)
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

func (s *Server) queryAdminBlackroomPage(ctx context.Context, request governancePageRequest) (adminBlackroomPage, error) {
	createdAt, id := governancePagePosition(request)
	rows, err := s.db.Query(ctx, adminBlackroomPageSQL, createdAt, id, request.Limit+1, request.UserID, request.RecordID)
	if err != nil {
		return adminBlackroomPage{}, err
	}
	items, err := collectAdminBlackroomRows(rows, request.Limit+1)
	if err != nil {
		return adminBlackroomPage{}, err
	}
	items, hasMore, nextCursor := governancePageTail(items, request, func(v adminBlackroomListItem) (time.Time, int64) { return v.CreatedAt, v.InternalID })
	avatarFields := pageAvatarFields(items, func(v *adminBlackroomListItem) *string { return &v.AvatarURL })
	if err := s.resolveBlackroomAvatars(ctx, avatarFields); err != nil {
		return adminBlackroomPage{}, err
	}
	return adminBlackroomPage{Items: items, Limit: request.Limit, HasMore: hasMore, NextCursor: nextCursor}, nil
}

func collectAdminBlackroomRows(rows checkedRows, capacity int) ([]adminBlackroomListItem, error) {
	defer rows.Close()
	items := make([]adminBlackroomListItem, 0, capacity)
	for rows.Next() {
		var item adminBlackroomListItem
		var storedStatus string
		var asOf time.Time
		if err := rows.Scan(&item.InternalID, &item.ID, &item.UserID, &item.Username, &item.AvatarURL,
			&item.ReasonCode, &item.CustomReason, &storedStatus, &item.StartsAt, &item.EndsAt, &item.RevokedAt,
			&item.CreatedAt, &asOf, &item.PublicRecordMarkdown, &item.InternalNote, &item.ModeratorID, &item.ModeratorName,
			&item.RevokedByID, &item.RevokedByName, &item.RevokeReason); err != nil {
			return nil, err
		}
		item.Status = publicBanStatus(storedStatus, item.EndsAt, item.RevokedAt, asOf)
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

func governancePageTail[T any](items []T, r governancePageRequest, key func(T) (time.Time, int64)) ([]T, bool, string) {
	if len(items) <= r.Limit || r.Limit <= 0 {
		return items, false, ""
	}
	items = items[:r.Limit]
	at, id := key(items[len(items)-1])
	return items, true, governanceNextCursor(r, at, id)
}
func pageAvatarFields[T any](items []T, get func(*T) *string) []*string {
	fields := make([]*string, len(items))
	for i := range items {
		fields[i] = get(&items[i])
	}
	return fields
}
