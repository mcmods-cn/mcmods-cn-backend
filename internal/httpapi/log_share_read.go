package httpapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"mcmods-cn-backend/internal/security"
)

const (
	logShareChunkCursorVersion       = 3
	maxLogShareChunkRunes            = 32 << 10
	maxLogShareChunkResponseBytes    = 256 << 10
	maxLogShareMetadataResponseBytes = 256 << 10
	maxLogShareChunkCursorBytes      = 1024
	maxLogShareChunkOffset           = int(maxLogUncompressed)
	maxConcurrentLogShareBodyReads   = 8
)

type logShareChunkCursor struct {
	Version int    `json:"v"`
	Scope   string `json:"s"`
	Offset  int    `json:"o"`
}

type logShareEntryMetadata struct {
	Index       int    `json:"index"`
	Name        string `json:"name"`
	ContentType string `json:"contentType"`
	ByteSize    int64  `json:"byteSize"`
	LineCount   int64  `json:"lineCount"`
	Checksum    string `json:"checksum"`
}

type logShareChunkPage struct {
	Text            string `json:"text"`
	CharacterOffset int    `json:"characterOffset"`
	HasMore         bool   `json:"hasMore"`
	NextCursor      string `json:"nextCursor"`
}

type logShareRecord struct {
	ID               int64
	OwnerID          *int64
	SourceFileID     *int64
	CommentScopeID   *int64
	PublicCode       string
	SourceType       string
	Title            string
	OriginalName     string
	Status           string
	RedactionVersion int
	RedactionCounts  map[string]int
	CreatedAt        time.Time
	ExpiresAt        time.Time
}

type publicLogShareResponse struct {
	PublicCode       string                  `json:"publicCode"`
	SourceType       string                  `json:"sourceType"`
	Title            string                  `json:"title"`
	OriginalName     string                  `json:"originalName"`
	Status           string                  `json:"status"`
	RedactionVersion int                     `json:"redactionVersion"`
	RedactionCounts  map[string]int          `json:"redactionCounts"`
	CreatedAt        time.Time               `json:"createdAt"`
	ExpiresAt        time.Time               `json:"expiresAt"`
	Downloadable     bool                    `json:"downloadable"`
	Entries          []logShareEntryMetadata `json:"entries"`
}

var errLogContentChanged = errors.New("log content changed")

func logShareChunkCursorScope(code string, entryIndex int, checksum string) string {
	material, _ := json.Marshal(struct {
		Version    int    `json:"version"`
		PublicCode string `json:"publicCode"`
		EntryIndex int    `json:"entryIndex"`
	}{logShareChunkCursorVersion, strings.TrimSpace(code), entryIndex})
	digest := sha256.Sum256(material)
	return hex.EncodeToString(digest[:16]) + "." + sha256Hex([]byte(checksum))
}

func encodeLogShareChunkCursor(scope string, offset int) string {
	raw, _ := json.Marshal(logShareChunkCursor{Version: logShareChunkCursorVersion, Scope: scope, Offset: offset})
	return base64.RawURLEncoding.EncodeToString(raw)
}

func decodeLogShareChunkCursor(raw, scope string) (int, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, nil
	}
	if len(raw) > maxLogShareChunkCursorBytes {
		return 0, errors.New("invalid log share chunk cursor")
	}
	decoded, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return 0, errors.New("invalid log share chunk cursor")
	}
	decoder := json.NewDecoder(bytes.NewReader(decoded))
	decoder.DisallowUnknownFields()
	var cursor logShareChunkCursor
	if err = decoder.Decode(&cursor); err != nil {
		return 0, errors.New("invalid log share chunk cursor")
	}
	if cursor.Version == 2 {
		return 0, errLogContentChanged
	}
	entry, _, _ := strings.Cut(scope, ".")
	previous, sum, ok := strings.Cut(cursor.Scope, ".")
	if ok && len(sum) == sha256.Size*2 && entry == previous && cursor.Scope != scope {
		return 0, errLogContentChanged
	}
	if ensureJSONEOF(decoder) != nil || cursor.Version != logShareChunkCursorVersion ||
		cursor.Scope != scope || cursor.Offset%maxLogShareChunkRunes != 0 || cursor.Offset <= 0 || cursor.Offset > maxLogShareChunkOffset {
		return 0, errors.New("invalid log share chunk cursor")
	}
	return cursor.Offset, nil
}

func makeLogShareChunkPage(raw string, characterOffset int, scope string) logShareChunkPage {
	runes := []rune(raw)
	hasMore := len(runes) > maxLogShareChunkRunes
	if hasMore {
		runes = runes[:maxLogShareChunkRunes]
	}
	page := logShareChunkPage{Text: string(runes), CharacterOffset: characterOffset, HasMore: hasMore}
	if hasMore {
		page.NextCursor = encodeLogShareChunkCursor(scope, characterOffset+len(runes))
	}
	return page
}

func (s *Server) loadLogShareRecord(ctx context.Context, code string, viewer security.Claims) (logShareRecord, error) {
	code = strings.TrimSpace(code)
	var record logShareRecord
	var counts []byte
	err := s.db.QueryRow(ctx, `select id,owner_user_id,source_file_id,comment_scope_id,public_code,source_type,left(title,200),left(original_name,512),status,
		greatest(redaction_version,redaction_applied_version),redaction_counts,created_at,expires_at from log_shares where public_code=$1 and deleted_at is null and (source_file_id is null or exists(select from oss_files f where f.id=source_file_id and f.status='active' and f.scan_status<>'rejected'))`, code).
		Scan(&record.ID, &record.OwnerID, &record.SourceFileID, &record.CommentScopeID, &record.PublicCode, &record.SourceType, &record.Title, &record.OriginalName,
			&record.Status, &record.RedactionVersion, &counts, &record.CreatedAt, &record.ExpiresAt)
	if err != nil {
		return logShareRecord{}, err
	}
	if record.CommentScopeID != nil {
		if err = s.requireCommentLogShareVisibility(ctx, record, viewer); err != nil {
			return logShareRecord{}, err
		}
	}
	if record.Status != "ready" || !record.ExpiresAt.After(time.Now()) {
		return logShareRecord{}, errLogShareGone
	}
	if record.RedactionVersion < logRedactionVersion {
		if err = s.upgradeLogShareRedaction(ctx, record.ID); err != nil {
			return logShareRecord{}, err
		}
		return s.loadLogShareRecord(ctx, code, viewer)
	}
	if len(counts) > 16<<10 || json.Unmarshal(counts, &record.RedactionCounts) != nil {
		return logShareRecord{}, errors.New("invalid log share redaction counts")
	}
	if record.RedactionCounts == nil {
		record.RedactionCounts = map[string]int{}
	}
	return record, nil
}

func (s *Server) requireCommentLogShareVisibility(ctx context.Context, record logShareRecord, viewer security.Claims) error {
	if record.OwnerID == nil || record.SourceFileID == nil {
		return pgx.ErrNoRows
	}
	var target commentTargetInfo
	err := s.db.QueryRow(ctx, `select parent.target_type,parent.target_id,parent.target_version_id
		from comments parent
		join users author on author.id=parent.author_id and author.status='active'
		join comment_log_bindings binding on binding.comment_id=parent.id and binding.log_share_id=$2
		join comment_attachments attachment on attachment.comment_id=binding.comment_id and attachment.attachment_file_id=binding.attachment_file_id
		join oss_files file on file.id=attachment.attachment_file_id and file.status='active'
		where parent.id=$1 and binding.attachment_file_id=$3 and parent.author_id=$4 and parent.status='published'
		  and attachment.kind='log' and attachment.processing_status='ready'
		  and ($5::bigint=0 or not exists(select 1 from user_blocks block
			where block.blocker_id=$5 and block.blocked_id=parent.author_id))`,
		*record.CommentScopeID, record.ID, *record.SourceFileID, *record.OwnerID, viewer.Subject).
		Scan(&target.Type, &target.InternalID, &target.VersionID)
	if err != nil {
		return err
	}
	// Governance bans can leave the account active. Resolve the author's
	// current permissions so expiry takes effect without a cleanup job.
	_, permissions, err := s.resolveUserRootPermissionsUncached(ctx, *record.OwnerID)
	if err != nil {
		return err
	}
	author := security.Claims{Subject: *record.OwnerID, PermissionRules: permissions}
	if claimsExplicitlyAllow(author, "account.banned") {
		return pgx.ErrNoRows
	}
	_, err = s.resolveCommentTargetByInternal(ctx, target.Type, target.InternalID, target.VersionID, viewer)
	return err
}

func (s *Server) loadLogShareMetadata(ctx context.Context, code string, viewer security.Claims) (publicLogShareResponse, logShareRecord, error) {
	record, err := s.loadLogShareRecord(ctx, code, viewer)
	if err != nil {
		return publicLogShareResponse{}, logShareRecord{}, err
	}
	return queryLogShareMetadata(ctx, s.db, record)
}
func queryLogShareMetadata(ctx context.Context, db simpleRowQueryer, record logShareRecord) (publicLogShareResponse, logShareRecord, error) {
	rows, err := db.Query(ctx, `select entry_index,left(safe_display_name,512),left(content_type,128),byte_size,line_count,left(checksum,128),sanitized_text is not null
		from log_share_entries where log_share_id=$1 and status='ready' order by entry_index limit $2`, record.ID, maxLogArchiveFiles+1)
	if err != nil {
		return publicLogShareResponse{}, logShareRecord{}, err
	}
	defer rows.Close()
	entries := make([]logShareEntryMetadata, 0)
	downloadable := record.SourceType == "file"
	for rows.Next() {
		var entry logShareEntryMetadata
		var inline bool
		if err = rows.Scan(&entry.Index, &entry.Name, &entry.ContentType, &entry.ByteSize, &entry.LineCount, &entry.Checksum, &inline); err != nil {
			return publicLogShareResponse{}, logShareRecord{}, err
		}
		entries = append(entries, entry)
		downloadable = downloadable && inline
	}
	if err = rows.Err(); err != nil {
		return publicLogShareResponse{}, logShareRecord{}, err
	}
	if len(entries) == 0 || len(entries) > maxLogArchiveFiles {
		return publicLogShareResponse{}, logShareRecord{}, errors.New("invalid log share entry count")
	}
	response := publicLogShareResponse{
		PublicCode: record.PublicCode, SourceType: record.SourceType, Title: record.Title, OriginalName: record.OriginalName,
		Status: record.Status, RedactionVersion: record.RedactionVersion, RedactionCounts: record.RedactionCounts,
		CreatedAt: record.CreatedAt, ExpiresAt: record.ExpiresAt, Downloadable: downloadable, Entries: entries,
	}
	return response, record, nil
}

func (s *Server) publicLogShareEntryContent(w http.ResponseWriter, r *http.Request) {
	setPrivateLogShareReadHeaders(w)
	release, ok := s.acquireLogShareBodyRead(w, r, "log-share-chunk", 60)
	if !ok {
		return
	}
	defer release()
	entryIndex, err := strconv.Atoi(strings.TrimSpace(r.PathValue("entryIndex")))
	if err != nil || entryIndex < 0 || entryIndex >= maxLogArchiveFiles {
		writeAPIError(w, http.StatusBadRequest, "LOG_SHARE_ENTRY_INVALID", "invalid log share entry", 0, nil)
		return
	}
	values := r.URL.Query()
	for key, entries := range values {
		if key != "cursor" || len(entries) != 1 {
			writeAPIError(w, http.StatusBadRequest, "LOG_SHARE_CHUNK_QUERY_INVALID", "invalid log share chunk query", 0, nil)
			return
		}
	}
	code := strings.TrimSpace(r.PathValue("code"))
	if _, err = s.loadLogShareRecord(r.Context(), code, currentClaims(r)); err != nil {
		writeLogShareReadError(w, err)
		return
	}
	var checksum string
	if err = s.db.QueryRow(r.Context(), `select e.checksum from log_share_entries e join log_shares s on s.id=e.log_share_id where s.public_code=$1 and e.entry_index=$2 and e.status='ready'`, code, entryIndex).Scan(&checksum); err != nil {
		writeLogShareReadError(w, err)
		return
	}
	scope := logShareChunkCursorScope(code, entryIndex, checksum)
	offset, err := decodeLogShareChunkCursor(values.Get("cursor"), scope)
	if errors.Is(err, errLogContentChanged) {
		writeAPIError(w, 409, "LOG_SHARE_CHANGED", "reload metadata and restart reading", 0, nil)
		return
	}
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, "LOG_SHARE_CHUNK_CURSOR_INVALID", "invalid log share chunk cursor", 0, nil)
		return
	}
	var raw string
	err = s.db.QueryRow(r.Context(), `select part.body||coalesce(left(following.body,1),'')
 from log_shares share join log_share_entries entry on entry.log_share_id=share.id
 join log_share_chunks part on (part.log_share_id,part.entry_index,part.part)=(entry.log_share_id,entry.entry_index,$3)
 left join log_share_chunks following on (following.log_share_id,following.entry_index,following.part)=(part.log_share_id,part.entry_index,part.part+1)
		where (share.source_file_id is null or exists(select from oss_files f where f.id=share.source_file_id and f.status='active' and f.scan_status<>'rejected')) and share.public_code=$1 and share.status='ready' and share.deleted_at is null and share.expires_at>now()
		 and greatest(share.redaction_version,share.redaction_applied_version)>=$4 and entry.entry_index=$2 and entry.checksum=$5 and entry.status='ready' and entry.sanitized_text is not null`,
		code, entryIndex, offset/maxLogShareChunkRunes, logRedactionVersion, checksum).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) && offset > 0 {
		writeAPIError(w, 409, "LOG_SHARE_CHANGED", "reload metadata and restart reading", 0, nil)
		return
	}
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "日志不存在、已失效或条目不可读")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取脱敏日志分块失败")
		return
	}
	page := makeLogShareChunkPage(raw, offset, scope)
	payload, err := json.Marshal(apiResponse{Data: page})
	if err != nil || len(payload)+1 > maxLogShareChunkResponseBytes {
		writeAPIError(w, http.StatusRequestEntityTooLarge, "LOG_SHARE_CHUNK_RESPONSE_BUDGET", "log share chunk exceeds response budget", 0, nil)
		return
	}
	writeJSONBytes(w, http.StatusOK, append(payload, '\n'))
}

func setPrivateLogShareReadHeaders(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Robots-Tag", "noindex, nofollow, noarchive")
}

func (s *Server) allowLogShareRead(w http.ResponseWriter, r *http.Request, scope string, anonymousLimit int) bool {
	return s.allowExpensiveRead(w, r, scope, anonymousLimit, "LOG_SHARE_READ_RATE_LIMIT", "log share read rate exceeded")
}

func (s *Server) acquireLogShareBodyRead(w http.ResponseWriter, r *http.Request, scope string, anonymousLimit int) (func(), bool) {
	if !s.allowLogShareRead(w, r, scope, anonymousLimit) {
		return nil, false
	}
	if s.logShareBodyReads == nil {
		return func() {}, true
	}
	select {
	case s.logShareBodyReads <- struct{}{}:
		return func() { <-s.logShareBodyReads }, true
	default:
		writeAPIError(w, http.StatusServiceUnavailable, "LOG_SHARE_READ_BUSY", "too many concurrent log share reads", 1, nil)
		return nil, false
	}
}
