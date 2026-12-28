package httpapi

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log"
	"mcmods-cn-backend/internal/database"
	"net/http"
	"path"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

type markdownPlaygroundDraftRequest struct {
	Content        string `json:"content"`
	BaseRevision   int64  `json:"baseRevision"`
	SaveSessionID  string `json:"saveSessionId"`
	ClientSequence int64  `json:"clientSequence"`
}

type markdownPlaygroundDraftRecord struct {
	Content        string    `json:"content"`
	Revision       int64     `json:"revision"`
	UpdatedAt      time.Time `json:"updatedAt"`
	ClientSequence int64     `json:"clientSequence,omitempty"`
}

type markdownDraftQuerier interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

type userOSSFileQuotaQuerier interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

type userOSSFileQuotaUsage struct {
	DailySourceUsed int64
	DailyStoredUsed int64
	TotalSourceUsed int64
	TotalStoredUsed int64
}

var errMarkdownDraftConflict = errors.New("Markdown draft revision conflict")

type userFileRequest struct {
	ObjectKey string `json:"objectKey"`
}

func (s *Server) getMarkdownPlaygroundDraft(w http.ResponseWriter, r *http.Request) {
	claims := currentClaims(r)
	record, err := loadMarkdownPlaygroundDraftRecord(r.Context(), s.db, claims.Subject)
	w.Header().Set("Cache-Control", "private, no-store")
	writeMarkdownPlaygroundDraftReadResult(w, record, err)
}

func writeMarkdownPlaygroundDraftReadResult(w http.ResponseWriter, record markdownPlaygroundDraftRecord, err error) {
	if errors.Is(err, pgx.ErrNoRows) {
		writeJSON(w, http.StatusOK, map[string]any{"content": "", "revision": 0, "updatedAt": nil})
		return
	}
	if err != nil {
		writeAPIError(w, http.StatusServiceUnavailable, "MARKDOWN_DRAFT_READ_FAILED", "failed to read Markdown playground draft", 0, nil)
		return
	}
	writeJSON(w, http.StatusOK, record)
}

func (s *Server) saveMarkdownPlaygroundDraft(w http.ResponseWriter, r *http.Request) {
	var req markdownPlaygroundDraftRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "请求格式不正确")
		return
	}
	if err := validateMarkdownPlaygroundDraftRequest(req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "MARKDOWN_DRAFT_INVALID", err.Error(), 0, nil)
		return
	}
	claims := currentClaims(r)
	record, err := saveMarkdownPlaygroundDraftRecord(r.Context(), s.db, claims.Subject, req)
	if errors.Is(err, errMarkdownDraftConflict) {
		current, currentErr := loadMarkdownPlaygroundDraftRecord(r.Context(), s.db, claims.Subject)
		if currentErr != nil && !errors.Is(currentErr, pgx.ErrNoRows) {
			writeError(w, http.StatusInternalServerError, "读取 Markdown 试验场冲突内容失败")
			return
		}
		current.ClientSequence = req.ClientSequence
		writeAPIError(w, http.StatusConflict, "MARKDOWN_DRAFT_CONFLICT", "Markdown draft changed in another editor", 0, current)
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "保存 Markdown 试验场内容失败")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"saved": true, "revision": record.Revision, "updatedAt": record.UpdatedAt, "clientSequence": req.ClientSequence})
}

func validateMarkdownPlaygroundDraftRequest(req markdownPlaygroundDraftRequest) error {
	const maxMarkdownDraftBytes = 2 << 20
	if len([]byte(req.Content)) > maxMarkdownDraftBytes {
		return errors.New("Markdown content is too large")
	}
	if req.BaseRevision < 0 {
		return errors.New("baseRevision must be non-negative")
	}
	if req.ClientSequence <= 0 {
		return errors.New("clientSequence must be positive")
	}
	if len(req.SaveSessionID) < 8 || len(req.SaveSessionID) > 128 {
		return errors.New("saveSessionId length is invalid")
	}
	for _, character := range req.SaveSessionID {
		if (character >= 'a' && character <= 'z') || (character >= 'A' && character <= 'Z') ||
			(character >= '0' && character <= '9') || character == '-' || character == '_' {
			continue
		}
		return errors.New("saveSessionId contains invalid characters")
	}
	return nil
}

func saveMarkdownPlaygroundDraftRecord(ctx context.Context, db markdownDraftQuerier, userID int64, req markdownPlaygroundDraftRequest) (markdownPlaygroundDraftRecord, error) {
	var record markdownPlaygroundDraftRecord
	err := db.QueryRow(ctx, `insert into markdown_playground_drafts as draft
		(user_id,content,revision,save_session_id,client_sequence,updated_at)
		select $1,$2,1,$4,$5,now()
		where $3=0 or exists(select 1 from markdown_playground_drafts current where current.user_id=$1)
		on conflict (user_id) do update set
		content=excluded.content,
		revision=draft.revision+1,
		save_session_id=excluded.save_session_id,
		client_sequence=excluded.client_sequence,
		updated_at=now()
		where (draft.save_session_id=excluded.save_session_id and excluded.client_sequence>draft.client_sequence)
		   or (draft.save_session_id<>excluded.save_session_id and draft.revision=$3)
		returning revision,updated_at`, userID, req.Content, req.BaseRevision, req.SaveSessionID, req.ClientSequence).
		Scan(&record.Revision, &record.UpdatedAt)
	record.Content = req.Content
	if errors.Is(err, pgx.ErrNoRows) {
		return markdownPlaygroundDraftRecord{}, errMarkdownDraftConflict
	}
	return record, err
}

func loadMarkdownPlaygroundDraftRecord(ctx context.Context, db markdownDraftQuerier, userID int64) (markdownPlaygroundDraftRecord, error) {
	var record markdownPlaygroundDraftRecord
	err := db.QueryRow(ctx, `select content,revision,updated_at from markdown_playground_drafts where user_id=$1`, userID).
		Scan(&record.Content, &record.Revision, &record.UpdatedAt)
	return record, err
}

// A completed upload can use a public CDN endpoint. Only a matching
// committed receipt proves the storage provider behind that display URL.
const userFileStorageEndpoint = `coalesce((select b.endpoint from oss_upload_byte_bindings b
 where b.file_id=file.id and b.status='committed' and b.owner_id=file.uploader_id
 and b.bucket=file.bucket and b.file_endpoint=file.endpoint and b.stored_object_key=file.object_key
 and b.stored_verified_sha256=file.stored_sha256 and b.stored_verified_size_bytes=file.size_bytes),nullif(file.api_endpoint,''),file.endpoint)`
const userFileLocks = `case
 when exists(select from creator_claim_attachments a join creator_claims c on c.id=a.claim_id where a.oss_file_id=file.id and c.status='pending') then 'creator_claim_review'
 when exists(select from minecraft_server_proof_files p join minecraft_servers s on s.id=p.server_id where p.oss_file_id=file.id and s.review_status='pending') then 'server_review'
 when exists(select from project_editor_application_attachments a join project_editor_applications e on e.id=a.application_id where a.oss_file_id=file.id and e.status='pending') then 'project_editor_application_review'
 when jobs.job_id is not null then 'catalog_import'
 else '' end`
const userFileJobJoin = ` left join lateral (
 select job.id job_id,m.slug mod_slug,job.created_by from catalog_import_packages p
 join catalog_import_jobs job on job.package_id=p.id join mods m on m.id=job.mod_id
 where p.archive_file_id=file.id and job.status in ('queued','validating','confirmation_required','importing')
 order by job.created_at desc,job.id desc limit 1
 ) jobs on true `

func fileMatchesConfig(cfg ossConfigPayload, bucket, endpoint, region string) bool {
	return cfg.Enabled && bucket != "" && endpoint != "" && region != "" && storageLocation(bucket, endpoint) == storageLocation(cfg.Bucket, cfg.Endpoint) && strings.EqualFold(region, cfg.Region)
}
func writeFileLookupFailure(w http.ResponseWriter, err error) {
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, 403, "只能操作自己的用户文件")
		return
	}
	log.Print(database.RedactedError("file ownership lookup", err))
	writeAPIError(w, 503, "FILE_LOOKUP_FAILED", "文件信息暂时不可用", 1, nil)
}
func (s *Server) userOSSFiles(w http.ResponseWriter, r *http.Request) {
	claims := currentClaims(r)
	q := r.URL.Query()
	name, category := strings.TrimSpace(q.Get("name")), strings.TrimSpace(q.Get("category"))
	scope := fmt.Sprintf("files/%d/%q/%q", claims.Subject, name, category)
	cursor, err := parseUserCursor(q.Get("cursor"), scope)
	limit, ok := parsePageLimit(q.Get("limit"), 100, 500)
	if !ok || err != nil || len(name) > 256 || len(category) > 256 || strings.ContainsRune(name+category, 0) || (!cursor.At.IsZero() && cursor.ID < 1) {
		writeAPIError(w, 400, "FILE_PAGE_INVALID", "文件分页参数无效", 0, nil)
		return
	}
	cfg, _ := s.ossConfigFromSettingsStrictWithQueryer(r.Context(), s.db)
	rows, err := s.db.Query(r.Context(), `select file.id,file.public_id,file.bucket,file.endpoint,file.region,file.object_key,file.category,file.source,
 file.original_name,file.source_original_name,file.content_type,file.size_bytes,file.source_size_bytes,
 file.sha256,file.status,file.scan_status,file.created_at,file.updated_at,`+userFileStorageEndpoint+`,`+userFileLocks+`,
 case when jobs.created_by=$1 then '/api/v1/mods/'||jobs.mod_slug||'/catalog-imports/'||jobs.job_id else '' end
 from (select * from oss_files where uploader_id=$1 and status='active'
 and strpos('/'||object_key,'/user/'||$1::bigint::text||'/')>0
 and ($2='' or strpos(lower(original_name),lower($2))>0 or strpos(lower(source_original_name),lower($2))>0)
 and ($3='' or category=$3)
 and ($4::timestamptz is null or (created_at,id)<($4,$5))
 order by created_at desc,id desc limit $6) file `+userFileJobJoin+` order by file.created_at desc,file.id desc`,
		claims.Subject, name, category, nullableCursorTime(cursor.At), cursor.ID, limit+1)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取用户文件失败")
		return
	}
	defer rows.Close()

	files := make([]map[string]any, 0, limit)
	var last userPageCursor
	next := ""
	for rows.Next() {
		var size, sourceSize int64
		var id, bucket, endpoint, region, objectKey, category, source, originalName, sourceOriginalName, contentType, sha, status, scanStatus string
		if len(files) == limit {
			next = last.encode(scope)
			break
		}
		var reason, progress, physicalEndpoint string
		var createdAt, updatedAt time.Time
		if err := rows.Scan(&last.ID, &id, &bucket, &endpoint, &region, &objectKey, &category, &source, &originalName, &sourceOriginalName, &contentType, &size, &sourceSize, &sha, &status, &scanStatus, &createdAt, &updatedAt, &physicalEndpoint, &reason, &progress); err != nil {
			writeError(w, http.StatusInternalServerError, "解析用户文件失败")
			return
		}
		record := ossFileRecord(id, bucket, endpoint, region, objectKey, category, source, originalName, sourceOriginalName, contentType, size, sourceSize, sha, status, scanStatus, createdAt, updatedAt)
		last.At = createdAt
		record["locked"] = reason != ""
		if reason != "" {
			record["lockReason"] = reason
		}
		if progress != "" {
			record["progressUrl"] = progress
		}
		record["canDownload"] = fileMatchesConfig(cfg, bucket, physicalEndpoint, region) && isAllowedObjectKey(ossBusinessKey(cfg, objectKey), ossUserPrefix(cfg.Prefix, claims.Subject))
		files = append(files, record)
	}
	if err := rows.Err(); err != nil {
		writeError(w, http.StatusInternalServerError, "读取用户文件失败")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": files, "hasMore": next != "", "nextCursor": next})
}

func (s *Server) userOSSFileQuota(w http.ResponseWriter, r *http.Request) {
	claims := currentClaims(r)
	cfg, configErr := s.ossConfigFromSettingsStrictWithQueryer(r.Context(), s.db)
	state, retry := "ready", 0
	if configErr != nil {
		state = OSSFailureState(configErr)
		retry = 15
		if gate := s.cfg.OSSGate; gate != nil && gate.Health().Blocked() {
			state = gate.Health().State
		}
	} else if !cfg.Enabled {
		state = "disabled"
	}
	if cfg.AllowedExtensions == nil {
		cfg.AllowedExtensions = []string{}
	}
	usage, err := loadUserOSSFileQuotaUsage(r.Context(), s.db, claims.Subject)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取用户文件额度失败")
		return
	}

	singleLimit := permissionMiBToBytes(claimsNumericPermissionValue(claims, "user.file.single_limit"))
	dailyLimit := permissionMiBToBytes(claimsNumericPermissionValue(claims, "user.file.daily_limit"))
	totalLimit := permissionMiBToBytes(claimsNumericPermissionValue(claims, "user.file.total_limit"))
	writeJSON(w, http.StatusOK, map[string]any{
		"daily": map[string]any{
			"usedBytes":       usage.DailySourceUsed,
			"sourceUsedBytes": usage.DailySourceUsed,
			"storedUsedBytes": usage.DailyStoredUsed,
			"limitBytes":      quotaLimitValue(dailyLimit),
			"unlimited":       dailyLimit == maxPermissionBytes,
		},
		"total": map[string]any{
			"usedBytes":       usage.TotalStoredUsed,
			"sourceUsedBytes": usage.TotalSourceUsed,
			"storedUsedBytes": usage.TotalStoredUsed,
			"limitBytes":      quotaLimitValue(totalLimit),
			"unlimited":       totalLimit == maxPermissionBytes,
		},
		"single": map[string]any{
			"limitBytes": quotaLimitValue(singleLimit),
			"unlimited":  singleLimit == maxPermissionBytes,
		},
		"storageAvailable": state == "ready", "storageState": state, "retryAfter": retry, "allowedExtensions": cfg.AllowedExtensions,
	})
}

func loadUserOSSFileQuotaUsage(ctx context.Context, query userOSSFileQuotaQuerier, userID int64) (userOSSFileQuotaUsage, error) {
	var usage userOSSFileQuotaUsage
	if err := query.QueryRow(ctx, `select coalesce(d.source_bytes,0),coalesce(d.stored_bytes,0),
 coalesce(t.source_bytes,0),coalesce(t.stored_bytes,0)
 from (values($1::bigint)) u(id)
 left join oss_daily_ingress d on d.owner_id=u.id and d.day=(now() at time zone 'UTC')::date
 left join oss_charged_usage t on t.owner_id=u.id`, userID).Scan(&usage.DailySourceUsed, &usage.DailyStoredUsed, &usage.TotalSourceUsed, &usage.TotalStoredUsed); err != nil {
		return userOSSFileQuotaUsage{}, err
	}
	return usage, nil
}

func (s *Server) presignUserOSSFile(w http.ResponseWriter, r *http.Request) {
	var req ossPresignRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "请求格式不正确")
		return
	}
	claims := currentClaims(r)
	cfg, configErr := s.ossConfigFromSettingsStrictWithQueryer(r.Context(), s.db)
	if configErr != nil {
		writeAPIError(w, 503, OSSFailureState(configErr), "存储暂不可用", 15, nil)
		return
	}
	req.ObjectKey = strings.TrimSpace(req.ObjectKey)
	req.FilePublicID = strings.ToLower(strings.TrimSpace(req.FilePublicID))
	var fileKey string
	if req.FilePublicID != "" {
		if !validCatalogPublicID(req.FilePublicID) {
			writeError(w, http.StatusBadRequest, "文件 ID 不正确")
			return
		}
		if err := s.db.QueryRow(r.Context(), `select object_key from oss_files where public_id=$1 and uploader_id=$2 and status='active'`, req.FilePublicID, claims.Subject).Scan(&fileKey); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				writeError(w, http.StatusForbidden, "只能访问自己的用户文件")
			} else {
				writeFileLookupFailure(w, err)
			}
			return
		}
		if req.ObjectKey == "" {
			req.ObjectKey = fileKey
		}
	}
	resolvedKey, aliasErr := s.resolvedOSSUploadObjectKey(r.Context(), cfg, req.ObjectKey, claims.Subject)
	if aliasErr != nil {
		writeFileLookupFailure(w, aliasErr)
		return
	}
	req.ObjectKey = resolvedKey
	if fileKey != "" && fileKey != req.ObjectKey {
		writeError(w, http.StatusBadRequest, "文件 ID 与 ObjectKey 不一致")
		return
	}
	if isAllowedObjectKey(ossBusinessKey(cfg, req.ObjectKey), path.Join(ossRoot(cfg.Prefix), ossUserDirectory)) && !isAllowedObjectKey(ossBusinessKey(cfg, req.ObjectKey), ossUserPrefix(cfg.Prefix, claims.Subject)) {
		writeError(w, 400, "OSS ObjectKey 不属于用户文件目录")
		return
	}
	var id int64
	var bucket, endpoint, region, source, original, sha string
	var updated time.Time
	err := s.db.QueryRow(r.Context(), `select id,bucket,`+userFileStorageEndpoint+`,region,source,original_name,coalesce(nullif(stored_sha256,''),sha256),updated_at from oss_files file
 where object_key=$1 and uploader_id=$2 and status='active' and ($3='' or public_id=$3)`, req.ObjectKey, claims.Subject, req.FilePublicID).Scan(&id, &bucket, &endpoint, &region, &source, &original, &sha, &updated)
	if err != nil {
		writeFileLookupFailure(w, err)
		return
	}
	allowed := req.ObjectKey != "" && isAllowedObjectKey(ossBusinessKey(cfg, req.ObjectKey), ossUserPrefix(cfg.Prefix, claims.Subject))
	if !allowed && req.ObjectKey != "" {
		// Only the uploader's exact creator-avatar purpose may extend this route
		// outside personal files. Recheck the current creator and edit permission;
		// do not turn ownership into a generic project-directory signing grant.
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(source)), "creator_avatar:") {
			if category, err := s.resolveUserOSSUploadCategory(r, "", source); err == nil {
				allowed = isAllowedObjectKey(ossBusinessKey(cfg, req.ObjectKey), ossObjectPrefix(cfg.Prefix, category))
			}
		}
	}
	if !allowed {
		writeError(w, http.StatusBadRequest, "OSS ObjectKey 不属于用户文件目录")
		return
	}
	if !fileMatchesConfig(cfg, bucket, endpoint, region) {
		writeAPIError(w, 503, "FILE_LOCATION_UNAVAILABLE", "文件存储位置已变化", 15, nil)
		return
	}
	payload, err := s.prepareOSSFileDownloadWithConfig(r.Context(), cfg, req, original)
	if err != nil {
		writeError(w, 502, "failed to generate OSS download URL")
		return
	}
	parent := r.Context()
	ctx := withOSSDownloadTransactionHook(parent, func(ctx context.Context, tx pgx.Tx) error {
		var raw []byte
		if err := tx.QueryRow(ctx, `select value from system_settings where key='oss.aliyun' for share`).Scan(&raw); err != nil {
			return err
		}
		if sha256.Sum256(raw) != cfg.revision {
			return errors.New("storage revision changed")
		}
		var check int64
		if err := tx.QueryRow(ctx, `select id from oss_files file where id=$1 and uploader_id=$2 and status='active' and object_key=$3 and coalesce(nullif(stored_sha256,''),sha256)=$4 and updated_at=$5 and bucket=$6 and `+userFileStorageEndpoint+`=$7 and region=$8 for share`, id, claims.Subject, req.ObjectKey, sha, updated, bucket, endpoint, region).Scan(&check); err != nil {
			return err
		}
		return runOSSDownloadTransactionHook(parent, tx)
	})
	if err = s.commitOSSDownloadTicket(r.WithContext(ctx), req.ObjectKey); err != nil {
		writeAPIError(w, 503, "FILE_TICKET_UNAVAILABLE", "文件下载暂不可用", 1, nil)
		return
	}
	writeJSON(w, 200, payload)
}
func nullableCursorTime(at time.Time) any {
	if at.IsZero() {
		return nil
	}
	return at
}

func (s *Server) deleteUserOSSFile(w http.ResponseWriter, r *http.Request) {
	var req userFileRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "请求格式不正确")
		return
	}
	claims := currentClaims(r)
	cfg, configErr := s.ossConfigFromSettingsStrictWithQueryer(r.Context(), s.db)
	if configErr != nil {
		writeAPIError(w, 503, OSSFailureState(configErr), "存储暂不可用", 15, nil)
		return
	}
	req.ObjectKey = strings.TrimSpace(req.ObjectKey)
	resolvedKey, aliasErr := s.resolvedOSSUploadObjectKey(r.Context(), cfg, req.ObjectKey, claims.Subject)
	if aliasErr != nil {
		writeFileLookupFailure(w, aliasErr)
		return
	}
	req.ObjectKey = resolvedKey
	userPrefix := ossUserPrefix(cfg.Prefix, claims.Subject)
	if req.ObjectKey == "" || !isAllowedObjectKey(ossBusinessKey(cfg, req.ObjectKey), userPrefix) {
		writeError(w, http.StatusBadRequest, "OSS ObjectKey 不属于用户文件目录")
		return
	}
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "锁定文件记录失败")
		return
	}
	defer func() { _ = tx.Rollback(r.Context()) }()
	var fileID, ownerID int64
	var originalName string
	var reason string
	err = tx.QueryRow(r.Context(), `select file.id,file.uploader_id,file.original_name from oss_files file where file.object_key=$1 and file.uploader_id=$2 and file.status='active' for update`, req.ObjectKey, claims.Subject).Scan(&fileID, &ownerID, &originalName)
	if err != nil {
		writeFileLookupFailure(w, err)
		return
	}
	if err = tx.QueryRow(r.Context(), `select `+userFileLocks+` from oss_files file `+userFileJobJoin+`where file.id=$1`, fileID).Scan(&reason); err != nil {
		writeFileLookupFailure(w, err)
		return
	}
	if reason != "" {
		writeAPIError(w, 409, "FILE_LOCKED", "文件正在审核或导入，暂时无法删除", 0, map[string]string{"lockReason": reason})
		return
	}
	if used, e := hasOSSOwner(r.Context(), tx, fileID); e != nil {
		writeError(w, 503, "file ownership unavailable")
		return
	} else if used {
		writeError(w, 409, "file is still in use")
		return
	}
	if err = s.tombstoneOSSFileTx(r.Context(), tx, fileID, "user-delete"); err != nil {
		writeError(w, http.StatusInternalServerError, "创建 OSS 文件删除任务失败")
		return
	}
	if err = enqueueRequestActivityTx(r, tx); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to persist user activity")
		return
	}
	if err = tx.Commit(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, "提交文件删除记录失败")
		return
	}
	s.insertOSSUploadLog(r.Context(), nil, claims.Subject, req.ObjectKey, originalName, 0, s.requestClientLocation(r).IP, r.UserAgent(), "deleted", "user-delete")
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true})
}

func normalizeOSSUserFileScope(category string, source string) string {
	category = normalizeObjectSegment(strings.SplitN(strings.TrimSpace(category), ":", 2)[0])
	source = normalizeObjectSegment(strings.SplitN(strings.TrimSpace(source), ":", 2)[0])
	for _, value := range []string{category, source} {
		switch value {
		case "comment", "comments":
			return "comments"
		case "message", "messages", "private-message", "private-messages":
			return "messages"
		case "playground", "markdown":
			return "playground"
		case "avatar", "avatars":
			return "avatars"
		case "profile-background", "profile_background", "profile":
			return "profile"
		case "application", "applications":
			return "applications"
		case "server", "servers", "server-proof", "server-content":
			return "servers"
		case "minecraft-skin", "minecraft_skin", "minecraft_cape", "minecraft-cape", "skin", "cape":
			return "skins"
		case "blueprint-library", "blueprint-cover":
			return "blueprints"
		case "mod-gallery":
			return "mod-gallery"
		case "recipe-gui":
			return "recipe-gui"
		case "iconexport", "iconexporter", "iconrenderer", "letmeseesee":
			return "imports"
		case "creator-avatar", "author-avatar", "creator-claim":
			return "authors"
		}
	}
	return defaultString(category, defaultString(source, "misc"))
}

func quotaLimitValue(value int64) int64 {
	if value == maxPermissionBytes {
		return 0
	}
	return value
}
