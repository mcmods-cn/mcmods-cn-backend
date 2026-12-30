package httpapi

import (
	"context"
	"github.com/jackc/pgx/v5"
	"mcmods-cn-backend/internal/diagnostic"

	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	aliyunoss "github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss"
	"github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss/credentials"

	"mcmods-cn-backend/internal/activity"
)

func (s *Server) ossFiles(w http.ResponseWriter, r *http.Request) {
	limit := boundedLimit(r.URL.Query().Get("limit"), 100, 500)
	category := strings.TrimSpace(r.URL.Query().Get("category"))
	q := r.URL.Query()
	prefix := strings.TrimSpace(q.Get("prefix"))
	fileID, scan := strings.TrimSpace(q.Get("fileId")), q.Get("scanStatus")
	scope := "oss-files/" + strings.Join([]string{category, prefix, fileID, scan}, "\x00")
	cursor, err := parseUserCursor(q.Get("cursor"), scope)
	if err != nil || !cursor.At.IsZero() && cursor.ID <= 0 || len(prefix) > 1024 || len(category) > 512 || fileID != "" && !validCatalogPublicID(fileID) || scan != "" && !stringSet("pending", "clean", "trusted_generated", "rejected")[scan] {
		writeError(w, 400, "invalid OSS directory filter or cursor")
		return
	}
	args := []any{}
	where := []string{"1 = 1"}
	if category != "" {
		args = append(args, category)
		where = append(where, fmt.Sprintf(`(category = $%[1]d or exists(select 1 from mod_gallery_images g join mods m on m.id=g.mod_id
			where g.oss_file_id=file.id and $%[1]d='project/mods/'||m.project_code||'/files/text/'||m.project_code||'/gallery'))`, len(args)))
	}
	if prefix != "" {
		args = append(args, strings.NewReplacer(`\`, `\\`, "_", `\_`, "%", `\%`).Replace(prefix)+"%")
		where = append(where, fmt.Sprintf("object_key like $%d", len(args)))
	}
	if fileID != "" {
		args = append(args, fileID)
		where = append(where, fmt.Sprintf("public_id=$%d", len(args)))
	}
	if scan != "" {
		args = append(args, scan)
		where = append(where, fmt.Sprintf("scan_status=$%d", len(args)))
	}
	if !cursor.At.IsZero() {
		args = append(args, cursor.At, cursor.ID)
		where = append(where, fmt.Sprintf("(created_at,id)<($%d,$%d)", len(args)-1, len(args)))
	}
	args = append(args, limit+1)
	rows, err := s.db.Query(
		r.Context(),
		`select public_id, bucket, endpoint, region, object_key, category, source, original_name, source_original_name, content_type, size_bytes, source_size_bytes, sha256, status, scan_status, created_at, updated_at,id,stored_sha256,source_hash_verified,api_endpoint,location_id,use_cname,
         (`+ossCommittedSourceHashProofSQL+`) as receipt_verified
		 from oss_files file
		 where `+strings.Join(where, " and ")+`
		 order by created_at desc,id desc
		 limit $`+strconv.Itoa(len(args)),
		args...,
	)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取 OSS 文件目录失败")
		return
	}
	defer rows.Close()

	var last userPageCursor
	next := ""
	files := make([]map[string]any, 0)
	for rows.Next() {
		if len(files) == limit {
			next = last.encode(scope)
			break
		}
		var stored, api, location string
		var verified, cname, receiptVerified bool
		var size, sourceSize int64
		var id, bucket, endpoint, region, objectKey, category, source, originalName, sourceOriginalName, contentType, sha, status, scanStatus string
		var createdAt, updatedAt time.Time
		if err := rows.Scan(&id, &bucket, &endpoint, &region, &objectKey, &category, &source, &originalName, &sourceOriginalName, &contentType, &size, &sourceSize, &sha, &status, &scanStatus, &createdAt, &updatedAt, &last.ID, &stored, &verified, &api, &location, &cname, &receiptVerified); err != nil {
			writeError(w, http.StatusInternalServerError, "解析 OSS 文件目录失败")
			return
		}
		last.At = createdAt
		item := ossFileRecord(id, bucket, endpoint, region, objectKey, category, source, originalName, sourceOriginalName, contentType, size, sourceSize, sha, status, scanStatus, createdAt, updatedAt)
		item["sourceSha256"], item["storedSha256"], item["sourceHashVerified"], item["storedHashVerified"] = sha, stored, verified && receiptVerified, receiptVerified && stored != ""
		if api != "" {
			item["locationId"], item["apiEndpoint"], item["useCName"] = location, api, cname
		}
		files = append(files, item)
	}
	if err = rows.Err(); err != nil {
		writeError(w, http.StatusInternalServerError, "读取 OSS 文件目录失败")
		return
	}
	writeJSON(w, 200, map[string]any{"items": files, "hasMore": next != "", "nextCursor": next})
}

func (s *Server) updateOSSFileScanStatus(w http.ResponseWriter, r *http.Request) {
	publicID := strings.ToLower(strings.TrimSpace(r.PathValue("publicId")))
	if !validCatalogPublicID(publicID) {
		writeError(w, http.StatusBadRequest, "无效的 OSS 文件 ID")
		return
	}
	var request struct {
		Status            string `json:"status"`
		ExpectedStoredSHA string `json:"expectedStoredSha256"`
		Note              string `json:"note"`
	}
	if err := decodeJSON(r, &request); err != nil {
		writeError(w, http.StatusBadRequest, "无效的扫描状态")
		return
	}
	request.Status = strings.ToLower(strings.TrimSpace(request.Status))
	request.Note = strings.TrimSpace(request.Note)
	if request.Status != "pending" && request.Status != "clean" && request.Status != "rejected" {
		writeError(w, http.StatusBadRequest, "扫描状态必须是 pending、clean 或 rejected")
		return
	}
	if len(request.Note) > 1000 {
		writeError(w, http.StatusBadRequest, "扫描备注过长")
		return
	}
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "无法更新扫描状态")
		return
	}
	defer tx.Rollback(r.Context())
	// Match close/reopen lock order before locking evidence and file.
	if _, err = tx.Exec(r.Context(), `select rep.id from reports rep join report_evidence e on e.report_id=rep.id join oss_files f on f.object_key=e.object_key where f.public_id=$1 for update of rep`, publicID); err != nil {
		writeError(w, 500, "cannot lock report")
		return
	}
	// Evidence retention locks its metadata before retiring the file. Scans of
	// that same attachment must take the two locks in the same order.
	if _, err = tx.Exec(r.Context(), `select evidence.id from report_evidence evidence
		join oss_files file on file.object_key=evidence.object_key
		where file.public_id=$1 and evidence.status<>'deleted' for update of evidence`, publicID); err != nil {
		writeError(w, http.StatusInternalServerError, "无法读取举报附件扫描状态")
		return
	}
	var internalID int64
	var previousStatus, previousFileStatus, storedSHA string
	err = tx.QueryRow(r.Context(), `select id,scan_status,status,stored_sha256 from oss_files where public_id=$1 for update`, publicID).
		Scan(&internalID, &previousStatus, &previousFileStatus, &storedSHA)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "OSS 文件不存在")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "无法读取 OSS 文件")
		return
	}
	actor, ok := requireCurrentWritePermission(w, r, tx, "oss.write")
	if !ok {
		return
	}
	if request.ExpectedStoredSHA != "" && (storedSHA == "" || request.ExpectedStoredSHA != storedSHA) {
		writeError(w, 409, "scan target changed")
		return
	}
	if previousFileStatus != "active" && previousFileStatus != "quarantined" {
		writeError(w, 409, "file has not been adopted")
		return
	}
	if request.Status == "clean" {
		var proved bool
		if err = tx.QueryRow(r.Context(), `select stored_sha256 ~ '^[a-f0-9]{64}$' and api_endpoint<>'' and (source_hash_verified and `+ossCommittedSourceHashProofSQL+` or stored_sha256=sha256 and (raster_digest=stored_sha256 or source in ('project_auto_update','minecraft_texture_derived') or scan_status='trusted_generated') and not exists(select from oss_upload_byte_bindings b where b.file_id=file.id)) from oss_files file where id=$1`, internalID).Scan(&proved); err != nil || !proved {
			writeError(w, 409, "stored byte receipt required")
			return
		}
	} else if _, err = tx.Exec(r.Context(), `update log_shares set status='source_deleted',deleted_at=now() where source_file_id=$1 and deleted_at is null`, internalID); err != nil {
		writeError(w, 503, "log revocation failed")
		return
	}

	fileStatus := "quarantined"
	if request.Status == "clean" {
		fileStatus = "active"
	} else if request.Status == "rejected" {
		fileStatus = "quarantined"
	}
	if _, err = tx.Exec(r.Context(), `update oss_files
		set scan_status=$2,status=$3,updated_at=now() where id=$1`, internalID, request.Status, fileStatus); err != nil {
		writeError(w, http.StatusInternalServerError, "无法更新扫描状态")
		return
	}
	if err = synchronizeProjectFilesForOSSScanTx(r.Context(), tx, internalID, actor.Subject, request.Status); err != nil {
		writeError(w, http.StatusInternalServerError, "无法同步项目文件发布状态")
		return
	}
	if request.Status == "rejected" {
		if _, err = tx.Exec(r.Context(), `update mirrored_project_files set status='failed'
			where oss_file_id=$1 and status in ('scanning','ready')`, internalID); err != nil {
			writeError(w, http.StatusInternalServerError, "无法同步自动镜像扫描状态")
			return
		}
	} else if request.Status == "pending" {
		if _, err = tx.Exec(r.Context(), `update mirrored_project_files set status='scanning'
			where oss_file_id=$1 and status='ready'`, internalID); err != nil {
			writeError(w, http.StatusInternalServerError, "无法同步自动镜像重新扫描状态")
			return
		}
	}
	if _, err = tx.Exec(r.Context(), `update report_evidence e set
 scan_status=$2,scan_retired=($2='rejected'),
 status=case when $2='rejected' then 'pending_delete'
 when e.report_id is null then 'temporary'
 when exists(select from reports r where r.id=e.report_id and r.status in ('pending','in_review')) then 'bound'
 else 'pending_delete' end,
 cleanup_after=case when $2='rejected' then now()
 when e.report_id is null then e.created_at+interval '24 hours'
 else (select case when r.status in ('pending','in_review') then 'infinity'::timestamptz
 else coalesce(r.resolved_at,r.updated_at)+interval '14 days' end from reports r where r.id=e.report_id) end,
 last_error=case when $2='rejected' then $3 else '' end
 where object_key=(select object_key from oss_files where id=$1) and status<>'deleted'`,
		internalID, request.Status, request.Note); err != nil {
		writeError(w, http.StatusInternalServerError, "无法同步举报附件扫描状态")
		return
	}
	metadata, _ := json.Marshal(map[string]any{
		"previousStatus":     previousStatus,
		"previousFileStatus": previousFileStatus,
		"status":             request.Status,
		"fileStatus":         fileStatus,
		"note":               request.Note,
	})
	if _, err = tx.Exec(r.Context(), `insert into audit_events(
		aggregate_type,aggregate_key,actor_id,action,ip,user_agent,metadata)
		values('oss_file',$1,$2,'scan_status_update',$3,$4,$5::jsonb)`,
		publicID, actor.Subject, s.requestClientLocation(r).IP, r.UserAgent(), metadata); err != nil {
		writeError(w, http.StatusInternalServerError, "无法记录扫描状态变更")
		return
	}
	if err = enqueueRequestActivityTx(r, tx); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to persist scan activity")
		return
	}
	if err = tx.Commit(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, "无法提交扫描状态变更")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": publicID, "scanStatus": request.Status, "status": fileStatus})
}

func (s *Server) resolveActiveOSSFileInternalIDForUploader(ctx context.Context, publicID string, uploaderID int64) (int64, error) {
	var internalID int64
	err := s.db.QueryRow(ctx, `select id from oss_files
		where public_id=$1 and uploader_id=$2 and status='active'`, publicID, uploaderID).Scan(&internalID)
	return internalID, err
}

func ossFileRecord(id string, bucket string, endpoint string, region string, objectKey string, category string, source string, originalName string, sourceOriginalName string, contentType string, size int64, sourceSize int64, sha string, status string, scanStatus string, createdAt time.Time, updatedAt time.Time) map[string]any {
	if sourceOriginalName == "" {
		sourceOriginalName = originalName
	}
	if sourceSize <= 0 {
		sourceSize = size
	}
	sourceExtension := strings.ToLower(filepath.Ext(sourceOriginalName))
	converted := (contentType == "image/webp" && (sourceExtension == ".jpg" || sourceExtension == ".jpeg" || sourceExtension == ".png")) ||
		sourceSize != size || strings.HasSuffix(objectKey, ".render-1024.png")
	return map[string]any{
		"id":                 id,
		"bucket":             bucket,
		"endpoint":           endpoint,
		"region":             region,
		"objectKey":          objectKey,
		"category":           category,
		"source":             source,
		"originalName":       originalName,
		"sourceOriginalName": sourceOriginalName,
		"contentType":        contentType,
		"sizeBytes":          size,
		"sourceSizeBytes":    sourceSize,
		"converted":          converted,
		"sha256":             sha,
		"status":             status,
		"scanStatus":         scanStatus,
		"createdAt":          createdAt,
		"updatedAt":          updatedAt,
	}
}

func (s *Server) presignOSSFile(w http.ResponseWriter, r *http.Request) {
	var req ossPresignRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	req.FilePublicID = strings.TrimSpace(req.FilePublicID)
	req.ObjectKey = strings.TrimSpace(req.ObjectKey)
	if req.FilePublicID == "" && req.ObjectKey == "" || req.FilePublicID != "" && !validCatalogPublicID(req.FilePublicID) {
		writeError(w, 400, "invalid managed file identity")
		return
	}
	cfg, err := s.ossConfigFromSettingsStrictWithQueryer(r.Context(), s.db)
	if err != nil {
		writeError(w, 503, "OSS unavailable")
		return
	}
	if req.ObjectKey != "" {
		req.ObjectKey, err = s.resolvedOSSUploadObjectKey(r.Context(), cfg, req.ObjectKey, 0)
		if err != nil {
			writeError(w, 503, "OSS lookup unavailable")
			return
		}
	}
	const managed = `select file.id,file.object_key,file.original_name from oss_files file where
 ($1='' or file.public_id=$1) and ($2='' or file.object_key=$2)
 and file.bucket=$3 and file.region=$4 and ` + userFileStorageEndpoint + `=$5
 and file.status='active' and file.scan_status in ('clean','trusted_generated')
 and file.source<>'report_evidence' and not exists(select from report_evidence e where e.object_key=file.object_key)`
	var id int64
	var key, name string
	args := []any{req.FilePublicID, req.ObjectKey, cfg.Bucket, cfg.Region, cfg.Endpoint}
	err = s.db.QueryRow(r.Context(), managed, args...).Scan(&id, &key, &name)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && !isAllowedObjectKey(key, cfg.Prefix) {
		writeError(w, 404, "managed file unavailable")
		return
	}
	if err != nil {
		writeError(w, 503, "OSS lookup unavailable")
		return
	}
	req.ObjectKey = key
	payload, err := s.prepareOSSFileDownloadWithConfig(r.Context(), cfg, req, name)
	if err != nil {
		writeError(w, 502, "download unavailable")
		return
	}
	ctx := withOSSDownloadTransactionHook(r.Context(), func(ctx context.Context, tx pgx.Tx) error {
		if err := s.lockOSSSettingsRevision(ctx, tx, cfg); err != nil {
			return err
		}
		actor, e := resolveCurrentWriteActorTx(ctx, tx, currentClaims(r))
		if e != nil || !claimsAllow(actor, "oss.read") {
			return errWritePermissionDenied
		}
		var check int64
		var current, filename string
		err := tx.QueryRow(ctx, managed+" for share of file", args...).Scan(&check, &current, &filename)
		if err != nil {
			return err
		}
		if check != id || current != key || filename != name {
			return errOSSCompletedIdentityConflict
		}
		return nil
	})
	if err = s.commitOSSDownloadTicket(r.WithContext(ctx), key); err != nil {
		if errors.Is(err, pgx.ErrNoRows) || errors.Is(err, errOSSCompletedIdentityConflict) || errors.Is(err, errOSSDeletionCredentialsUnavailable) {
			writeError(w, 409, "file changed or ticket unavailable")
		} else {
			writeError(w, 500, "failed to persist OSS download")
		}
		return
	}
	writeJSON(w, 200, payload)
}

func (s *Server) presignOSSFileWithRequest(w http.ResponseWriter, r *http.Request, req ossPresignRequest, authorize ossDownloadTransactionHook) bool {
	cfg, configErr := s.ossConfigFromSettingsStrictWithQueryer(r.Context(), s.db)
	if configErr != nil {
		w.Header().Set("Retry-After", "15")
		writeAPIError(w, 503, OSSFailureState(configErr), "file operations temporarily unavailable", 0, nil)
		return false
	}
	resolvedKey, aliasErr := s.resolvedOSSUploadObjectKey(r.Context(), cfg, strings.TrimSpace(req.ObjectKey), 0)
	if aliasErr != nil {
		writeError(w, http.StatusInternalServerError, "failed to load OSS file identity")
		return false
	}
	req.ObjectKey = resolvedKey
	if req.ObjectKey == "" {
		writeError(w, http.StatusBadRequest, "missing OSS ObjectKey")
		return false
	}
	payload, err := s.prepareOSSFileDownloadWithConfig(r.Context(), cfg, req, s.originalNameForOSSObject(r.Context(), req.ObjectKey))
	if err != nil {
		writeError(w, http.StatusBadGateway, "failed to generate OSS download URL")
		return false
	}
	ctx := withOSSDownloadTransactionHook(r.Context(), func(ctx context.Context, tx pgx.Tx) error {
		if e := s.lockOSSSettingsRevision(ctx, tx, cfg); e != nil {
			return e
		}
		if authorize == nil {
			return errWritePermissionDenied
		}
		if e := authorize(ctx, tx); e != nil {
			return e
		}
		var ok bool
		return tx.QueryRow(ctx, `select true from oss_files file where object_key=$1 and status='active' and scan_status in ('clean','trusted_generated')
 and bucket=$2 and api_endpoint=$3 and region=$4 and use_cname=$5 and stored_sha256<>'' and `+ossCommittedSourceHashProofSQL+` for share`, req.ObjectKey, cfg.Bucket, cfg.Endpoint, cfg.Region, cfg.UseCName).Scan(&ok)
	})
	if err = s.commitOSSDownloadTicket(r.WithContext(ctx), req.ObjectKey); err != nil {
		if errors.Is(err, pgx.ErrNoRows) || errors.Is(err, errWritePermissionDenied) || errors.Is(err, errOSSCompletedIdentityConflict) {
			writeError(w, 403, "attachment unavailable")
			return false
		}
		writeError(w, http.StatusInternalServerError, "failed to persist OSS download")
		return false
	}
	writeJSON(w, http.StatusOK, payload)
	return true
}

// Preparing a URL must not write a response or counters. Business handlers can
// commit their authoritative download facts before disclosing the signed URL.
func (s *Server) prepareOSSFileDownload(ctx context.Context, req ossPresignRequest) (map[string]any, error) {
	cfg, configErr := s.ossConfigFromSettingsStrictWithQueryer(ctx, s.db)
	if configErr != nil {
		return nil, configErr
	}
	resolvedKey, aliasErr := s.resolvedOSSUploadObjectKey(ctx, cfg, req.ObjectKey, 0)
	if aliasErr != nil {
		return nil, aliasErr
	}
	req.ObjectKey = resolvedKey
	return s.prepareOSSFileDownloadWithConfig(ctx, cfg, req, s.originalNameForOSSObject(ctx, req.ObjectKey))
}

func (s *Server) prepareOSSFileDownloadWithConfig(ctx context.Context, cfg ossConfigPayload, req ossPresignRequest, originalName string) (map[string]any, error) {
	if req.ExpiresMinutes <= 0 {
		req.ExpiresMinutes = cfg.DownloadURLTTLMinutes
	}
	if req.ExpiresMinutes > maxOSSDownloadURLTTLMinutes {
		req.ExpiresMinutes = maxOSSDownloadURLTTLMinutes
	}
	expires := time.Duration(req.ExpiresMinutes) * time.Minute
	contentDisposition := downloadContentDisposition(originalName)
	access, err := s.resolveOSSObjectAccessWithConfig(ctx, cfg, req.ObjectKey, ossObjectAccessOptions{
		Expires:            expires,
		ContentDisposition: contentDisposition,
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"url":             access.URL,
		"expiresAt":       access.ExpiresAt,
		"downloadUrlMode": access.Mode,
		"filename":        originalName,
	}, nil
}

func (s *Server) ossUploadLogs(w http.ResponseWriter, r *http.Request) {
	// Reading operational telemetry is a view, never an upload/download contribution.
	annotateActivity(r, activity.ActionView, activity.ObjectFile, "", 0)
	columns := "id,file_id,size_bytes,result,created_at"
	if r.URL.Query().Get("details") == "true" {
		if !claimsAllow(currentClaims(r), "log.read") {
			writeError(w, 403, "log.read required")
			return
		}
		if _, err := s.db.Exec(r.Context(), `insert into audit_events(aggregate_type,aggregate_key,actor_id,action,ip,user_agent,metadata) values('oss_logs','uploads',$1,'read_client_details',$2,$3,'{}')`, currentClaims(r).Subject, s.requestClientLocation(r).IP, r.UserAgent()); err != nil {
			writeError(w, 503, "cannot audit log access")
			return
		}
		columns += ",uploader_id,object_key,original_name,ip,user_agent"
	}
	items, err := s.querySimpleRows(r, "select "+columns+" from oss_upload_logs where created_at>=now()-interval '7 days' order by created_at desc,id desc limit $1", boundedLimit(r.URL.Query().Get("limit"), 100, 500))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to read OSS upload logs")
		return
	}
	writeJSON(w, http.StatusOK, items)
}

func (s *Server) ossScanLogs(w http.ResponseWriter, r *http.Request) {
	items, err := s.querySimpleRows(r, `select id, file_id, engine, result, created_at from oss_scan_logs where created_at>=now()-interval '7 days' order by created_at desc,id desc limit $1`, boundedLimit(r.URL.Query().Get("limit"), 100, 500))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to read OSS scan logs")
		return
	}
	writeJSON(w, http.StatusOK, items)
}

func (s *Server) ossDownloadStats(w http.ResponseWriter, r *http.Request) {
	// Reading operational telemetry is a view, never an upload/download contribution.
	annotateActivity(r, activity.ActionView, activity.ObjectFile, "", 0)
	items, err := s.querySimpleRows(r, `select object_key, downloads as tickets_issued, null::bigint as transfers, null::bigint as total_bytes, last_download_at as last_issued_at from oss_download_stats order by downloads desc, last_download_at desc nulls last limit $1`, boundedLimit(r.URL.Query().Get("limit"), 100, 500))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to read OSS download statistics")
		return
	}
	writeJSON(w, http.StatusOK, items)
}

func (s *Server) ossClient(ctx context.Context) (*aliyunoss.Client, ossConfigPayload, error) {
	cfg, err := s.ossConfigFromSettingsStrictWithQueryer(ctx, s.db)
	if err != nil {
		return nil, ossConfigPayload{}, err
	}
	client, err := configuredOSSClient(cfg, cfg.UseCName)
	return client, cfg, err
}

func currentOSSClient(ctx context.Context, db ossConfigQueryRower, encryptionKey string, previous ...string) (*aliyunoss.Client, ossConfigPayload, error) {
	cfg, err := readOSSConfig(ctx, db, encryptionKey, previous...)
	if err != nil {
		return nil, ossConfigPayload{}, err
	}
	client, err := configuredOSSClient(cfg, cfg.UseCName)
	return client, cfg, err
}

func configuredOSSClient(cfg ossConfigPayload, useCName bool) (*aliyunoss.Client, error) {
	if cfg.failure != nil {
		return nil, cfg.failure
	}
	if !cfg.Enabled {
		return nil, fmt.Errorf("OSS 尚未启用: %w", errOSSConfigurationUnavailable)
	}
	if cfg.Region == "" || cfg.Endpoint == "" || cfg.Bucket == "" || cfg.AccessKeyID == "" || cfg.AccessKeySecret == "" {
		return nil, fmt.Errorf("OSS 配置不完整: %w", errOSSConfigurationUnavailable)
	}
	if requiresSecurityToken(cfg.AccessKeyID) && cfg.SecurityToken == "" {
		return nil, fmt.Errorf("OSS STS 临时凭证缺少 SecurityToken: %w", errOSSConfigurationUnavailable)
	}
	if err := validateStoredOrigin(cfg, cfg.environment); err != nil {
		return nil, err
	}
	return newOSSClient(cfg, cfg.Endpoint, useCName), nil
}

func newOSSClient(cfg ossConfigPayload, endpoint string, useCName bool) *aliyunoss.Client {
	ossCfg := aliyunoss.LoadDefaultConfig().
		WithLogLevel(aliyunoss.LogOff).
		WithCredentialsProvider(credentials.NewStaticCredentialsProvider(cfg.AccessKeyID, cfg.AccessKeySecret, cfg.SecurityToken)).
		WithRegion(cfg.Region).WithAdditionalHeaders([]string{"content-length"}).
		WithEndpoint(endpoint).WithEnabledRedirect(false).
		WithUseCName(useCName || isCustomOSSEndpoint(endpoint))
	return aliyunoss.NewClient(ossCfg)
}

const maskedOSSIdentity = "********"
const legacyOSSDisplayOrigin = "https://oss.mcmods.cn"

func redactOSSConfig(payload ossConfigPayload) map[string]any {
	identity := ""
	if payload.AccessKeyID != "" {
		identity = maskedOSSIdentity
	}
	return map[string]any{"revision": ossEditRevision(payload),
		"enabled":                    payload.Enabled,
		"region":                     payload.Region,
		"endpoint":                   payload.Endpoint,
		"publicEndpoint":             payload.PublicEndpoint,
		"bucket":                     payload.Bucket,
		"accessKeyId":                identity,
		"hasAccessKeySecret":         strings.TrimSpace(payload.AccessKeySecret) != "",
		"hasSecurityToken":           strings.TrimSpace(payload.SecurityToken) != "",
		"useCName":                   payload.UseCName || isCustomOSSEndpoint(payload.Endpoint),
		"prefix":                     payload.Prefix,
		"downloadUrlTtlMinutes":      payload.DownloadURLTTLMinutes,
		"downloadUrlMode":            payload.DownloadURLMode,
		"allowedExtensions":          payload.AllowedExtensions,
		"requiredBucketAccessPolicy": "private-read-write", "bucketAccessPolicy": "unknown",
		"temporaryDownloadPolicy": payload.DownloadURLMode,
	}
}

func normalizeOSSConfig(payload ossConfigPayload) ossConfigPayload {
	payload.Region = strings.TrimSpace(payload.Region)
	payload.Endpoint = normalizeOSSEndpoint(payload.Endpoint)
	payload.PublicEndpoint = normalizeOSSEndpoint(payload.PublicEndpoint)
	payload.Bucket = strings.TrimSpace(payload.Bucket)
	payload.AccessKeyID = strings.TrimSpace(payload.AccessKeyID)
	payload.AccessKeySecret = strings.TrimSpace(payload.AccessKeySecret)
	payload.SecurityToken = strings.TrimSpace(payload.SecurityToken)
	payload.Prefix = normalizeObjectPrefix(payload.Prefix)
	if payload.Prefix == "" {
		payload.Prefix = "mcmods"
	}
	if payload.Region != "" && payload.Endpoint == "" {
		payload.Endpoint = defaultOSSEndpoint(payload.Region)
	}
	if payload.PublicEndpoint == "" {
		payload.PublicEndpoint = payload.Endpoint
	}
	payload.UseCName = isCustomOSSEndpoint(payload.Endpoint)
	if payload.DownloadURLTTLMinutes <= 0 {
		payload.DownloadURLTTLMinutes = 10
	}
	if payload.DownloadURLTTLMinutes > maxOSSDownloadURLTTLMinutes {
		payload.DownloadURLTTLMinutes = maxOSSDownloadURLTTLMinutes
	}
	payload.DownloadURLMode = normalizeOSSDownloadMode(payload.DownloadURLMode)
	return payload
}

func (payload ossConfigPayload) displayEndpoint() string {
	if payload.PublicEndpoint != "" {
		return payload.PublicEndpoint
	}
	return payload.Endpoint
}

func defaultOSSConfig() ossConfigPayload {
	return ossConfigPayload{
		Prefix:                "mcmods",
		DownloadURLTTLMinutes: 10,
		DownloadURLMode:       ossDownloadModePresigned,
		AllowedExtensions:     append([]string(nil), defaultOSSAllowedExtensions...),
	}
}

func normalizeOSSDownloadMode(string) string {
	// Legacy esa_private_origin settings are deliberately migrated at read time.
	// A stable edge URL cannot enforce the expiry claimed by this API.
	return ossDownloadModePresigned
}

func (s *Server) originalNameForOSSObject(ctx context.Context, objectKey string) string {
	var originalName string
	err := s.db.QueryRow(ctx, `select original_name from oss_files where object_key = $1`, objectKey).Scan(&originalName)
	if err != nil || strings.TrimSpace(originalName) == "" {
		return path.Base(objectKey)
	}
	return originalName
}

func downloadContentDisposition(filename string) string {
	filename = strings.TrimSpace(filename)
	if filename == "" {
		filename = "download"
	}
	asciiFallback := strings.Map(func(r rune) rune {
		if r < 0x20 || r == '"' || r == '\\' || r == ';' {
			return '-'
		}
		if r > 0x7e {
			return '-'
		}
		return r
	}, filename)
	asciiFallback = strings.TrimSpace(asciiFallback)
	if asciiFallback == "" {
		asciiFallback = "download"
	}
	return fmt.Sprintf(`attachment; filename="%s"; filename*=UTF-8''%s`, asciiFallback, url.PathEscape(filename))
}

func (s *Server) insertOSSUploadLog(ctx context.Context, fileID *int64, uploaderID int64, objectKey string, originalName string, sizeBytes int64, ip string, userAgent string, result string, message string) {
	_, err := s.db.Exec(
		ctx,
		`insert into oss_upload_logs (file_id, uploader_id, object_key, original_name, size_bytes, ip, user_agent, result, message)
		 values ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
		fileID,
		uploaderID,
		objectKey,
		originalName,
		sizeBytes,
		ip,
		userAgent,
		result,
		diagnostic.Text(message, 1000),
	)
	if err != nil {
		s.observeOSSWriteFailure("upload_log", objectKey, err)
	}
}

func (s *Server) resolveUserOSSUploadCategory(r *http.Request, category, source string) (string, error) {
	claims := currentClaims(r)
	normalizedSource := strings.ToLower(strings.TrimSpace(source))
	if siteID, contentID, ok := parseModTextUploadSource(normalizedSource); ok {
		identity, err := s.modIdentity(r.Context(), siteID)
		if err != nil || !canEditMod(claims, identity) {
			return "", errors.New("没有权限向该模组资料正文目录上传文件")
		}
		return ossProjectTextCategory("mod", identity.UniqueID, contentID, "content"), nil
	}
	if strings.HasPrefix(normalizedSource, "mod_text:") {
		return "", errors.New("模组资料正文上传目标不完整")
	}
	if strings.HasPrefix(normalizedSource, "mod_resource:") {
		parsed, ok := parseModResourceUploadSource(normalizedSource)
		if !ok {
			return "", errors.New("模组资料图片类型不正确")
		}
		siteID, resourceKind := parsed.site, normalizeObjectSegment(parsed.kind)
		identity, err := s.modIdentity(r.Context(), siteID)
		if err != nil || !canEditMod(claims, identity) {
			return "", errors.New("没有权限向该模组资料目录上传文件")
		}
		return ossProjectCategory("mod", identity.UniqueID, "icons", resourceKind, "original"), nil
	}
	if strings.HasPrefix(normalizedSource, "recipe_gui:") {
		parts := strings.Split(strings.TrimPrefix(normalizedSource, "recipe_gui:"), ":")
		recipeTypePublicID := normalizeObjectSegment(parts[0])
		templatePublicID := "staging"
		if len(parts) > 1 && normalizeObjectSegment(parts[1]) != "" {
			templatePublicID = normalizeObjectSegment(parts[1])
		}
		var exists bool
		if recipeTypePublicID == "" || !claimsAllow(claims, "content.write") ||
			s.db.QueryRow(r.Context(), `select exists(select 1 from catalog_entities where public_id=$1 and entity_type='recipe_type' and status='active')`, recipeTypePublicID).Scan(&exists) != nil || !exists {
			return "", errors.New("没有权限向该配方模板目录上传文件")
		}
		return ossProjectCategory("catalog", "_shared", "recipe-gui", recipeTypePublicID, templatePublicID), nil
	}
	if strings.HasPrefix(normalizedSource, "creator_avatar:") {
		parts := strings.SplitN(strings.TrimPrefix(normalizedSource, "creator_avatar:"), ":", 2)
		if len(parts) != 2 {
			return "", errors.New("作者头像上传目标不完整")
		}
		kind, publicID := normalizeObjectSegment(parts[0]), normalizeObjectSegment(parts[1])
		if kind != "author" && kind != "team" {
			return "", errors.New("作者头像类型不正确")
		}
		if publicID == "new" {
			if !claimsAllow(claims, "creator.create") {
				return "", errors.New("没有权限创建作者或团队")
			}
			// A new profile has no project identity yet. Keep its candidate in the
			// current uploader's private staging directory until a real creator bind.
			return ossUserCategory(claims.Subject, "creator-avatar", kind), nil
		}
		var storedKind string
		if s.db.QueryRow(r.Context(), `select kind from creators where public_id=$1 and review_status='approved'`, publicID).
			Scan(&storedKind) != nil {
			return "", errors.New("作者或团队不存在")
		}
		canEdit := claimsAllow(claims, "admin.*") || claimsAllow(claims, "creator.edit") ||
			claimsAllow(claims, "creator.edit."+publicID)
		if !canEdit || kind != normalizeObjectSegment(storedKind) {
			return "", errors.New("没有权限向该作者或团队目录上传文件")
		}
		return ossProjectCategory(kind, publicID, "icons", "avatar", "original"), nil
	}
	// Tickets expose the canonical user category and the frontend returns it
	// unchanged on complete/abort. Unwrap only this authenticated user's exact
	// single-scope prefix; project source permissions above remain authoritative.
	userCategoryPrefix := path.Join(ossUserDirectory, strconv.FormatInt(claims.Subject, 10), "files") + "/"
	if scope, ok := strings.CutPrefix(strings.TrimSpace(category), userCategoryPrefix); ok {
		if scope == "" || scope != normalizeObjectSegment(scope) {
			return "", errors.New("用户文件目录不正确")
		}
		category = scope
	}
	for _, candidate := range []struct {
		prefix      string
		destination string
		projectType string
	}{
		{prefix: "mod_gallery:", destination: "gallery", projectType: "mod"},
		{prefix: "modpack_gallery:", destination: "gallery", projectType: "modpack"},
		{prefix: "iconexport:", destination: "iconexporter", projectType: "mod"},
	} {
		if !strings.HasPrefix(normalizedSource, candidate.prefix) {
			continue
		}
		remainder := strings.TrimSpace(strings.TrimPrefix(normalizedSource, candidate.prefix))
		siteID := strings.TrimSpace(strings.SplitN(remainder, ":", 2)[0])
		if siteID == "" {
			return "", errors.New("missing project or draft identifier")
		}
		if siteID == "draft" {
			return ossUserCategory(claims.Subject, normalizeOSSUserFileScope(category, source)), nil
		}
		if candidate.projectType == "modpack" {
			pack, err := modpackBySiteID(r.Context(), s.db, normalizeModSiteID(siteID), claims.Subject, true)
			if err != nil {
				return "", galleryLookupFailure(err)
			}
			if !canEditModpack(claims, pack) {
				return "", errors.New("没有权限向该整合包目录上传文件")
			}
			return ossProjectTextCategory("modpack", pack.PublicID, pack.PublicID, "gallery"), nil
		}
		identity, err := s.modIdentity(r.Context(), siteID)
		if err != nil {
			return "", galleryLookupFailure(err)
		}
		if err != nil || !canEditMod(claims, identity) {
			return "", errors.New("没有权限向该模组目录上传文件")
		}
		if candidate.destination == "gallery" {
			return ossProjectTextCategory("mod", identity.UniqueID, identity.UniqueID, "gallery"), nil
		}
		return ossModImportCategory(identity.UniqueID, candidate.destination, "catalog"), nil
	}
	return ossUserCategory(claims.Subject, normalizeOSSUserFileScope(category, source)), nil
}

func parseModTextUploadSource(source string) (siteID string, contentID string, ok bool) {
	source = strings.ToLower(strings.TrimSpace(source))
	if !strings.HasPrefix(source, "mod_text:") {
		return "", "", false
	}
	parts := strings.SplitN(strings.TrimPrefix(source, "mod_text:"), ":", 2)
	if len(parts) != 2 {
		return "", "", false
	}
	siteID = strings.TrimSpace(parts[0])
	contentID = normalizeObjectSegment(parts[1])
	if siteID == "" || contentID == "" {
		return "", "", false
	}
	return siteID, contentID, true
}

func ossProjectDownloadScope(projectType, projectID string) string {
	return ossProjectDownloadScopePrefix + normalizeProjectFileType(projectType) + ":" + normalizeProjectObjectSegment(projectID)
}

func parseOSSProjectDownloadScope(scope string) (string, string, bool) {
	if !strings.HasPrefix(scope, ossProjectDownloadScopePrefix) {
		return "", "", false
	}
	value := strings.TrimPrefix(scope, ossProjectDownloadScopePrefix)
	parts := strings.SplitN(value, ":", 2)
	if len(parts) != 2 {
		return "", "", false
	}
	projectType := normalizeProjectFileType(parts[0])
	projectID := normalizeProjectObjectSegment(parts[1])
	return projectType, projectID, projectType != "" && validCatalogPublicID(projectID)
}

type persistedWebPObject struct {
	ObjectKey    string
	OriginalName string
	SizeBytes    int64
}

type persistedModResourceRenderObject struct {
	ObjectKey string
	SizeBytes int64
}

func (s *Server) persistOversizedModResourceRender(
	ctx context.Context,
	client *aliyunoss.Client,
	cfg ossConfigPayload,
	sourceObjectKey string,
	contentType string,
	data []byte,
) (persistedModResourceRenderObject, bool, error) {
	config, err := validateModResourcePNGConfig(data, contentType)
	if err != nil {
		return persistedModResourceRenderObject{}, false, err
	}
	if max(config.Width, config.Height) <= maxModResourceRenderEdge {
		return persistedModResourceRenderObject{}, false, nil
	}

	destinationObjectKey := persistedModResourceRenderObjectKey(sourceObjectKey)
	encodedDestination := base64.RawURLEncoding.EncodeToString([]byte(destinationObjectKey))
	result, err := client.ProcessObject(ctx, &aliyunoss.ProcessObjectRequest{
		Bucket: aliyunoss.Ptr(cfg.Bucket),
		Key:    aliyunoss.Ptr(sourceObjectKey),
		Process: aliyunoss.Ptr(
			fmt.Sprintf("image/resize,l_%d,limit_1|image/format,png|sys/saveas,o_%s", maxModResourceRenderEdge, encodedDestination),
		),
	})
	if err != nil {
		return persistedModResourceRenderObject{}, false, err
	}
	if result.ProcessStatus != "" && !strings.EqualFold(result.ProcessStatus, "OK") {
		s.deleteOSSObjectIfUnregistered(ctx, cfg, destinationObjectKey, "mod-resource-render-process-failed")
		return persistedModResourceRenderObject{}, false, fmt.Errorf("OSS image process status: %s", result.ProcessStatus)
	}
	head, err := client.HeadObject(ctx, &aliyunoss.HeadObjectRequest{
		Bucket: aliyunoss.Ptr(cfg.Bucket),
		Key:    aliyunoss.Ptr(destinationObjectKey),
	})
	if err != nil {
		s.deleteOSSObjectIfUnregistered(ctx, cfg, destinationObjectKey, "mod-resource-render-head-failed")
		return persistedModResourceRenderObject{}, false, err
	}
	return persistedModResourceRenderObject{ObjectKey: destinationObjectKey, SizeBytes: head.ContentLength}, true, nil
}

func shouldPersistMarkdownImageAsWebP(originalName string, contentType string, source string, category string) bool {
	extension := strings.ToLower(filepath.Ext(originalName))
	if extension != ".jpg" && extension != ".jpeg" && extension != ".png" {
		return false
	}
	contentType = strings.ToLower(strings.TrimSpace(strings.Split(contentType, ";")[0]))
	if contentType != "image/jpeg" && contentType != "image/jpg" && contentType != "image/png" {
		return false
	}
	source = normalizeObjectSegment(source)
	category = strings.ToLower(strings.TrimSpace(category))
	if source == "playground" || source == "comment" || source == "markdown" || source == "project_intro" || source == "projectintro" {
		return true
	}
	return strings.Contains(category, "/files/text/") ||
		strings.HasSuffix(category, "/files/playground") ||
		strings.HasSuffix(category, "/files/comments") ||
		category == "users/playground" ||
		category == "users/comments" ||
		strings.HasSuffix(category, "/description")
}

func (s *Server) persistImageAsWebP(ctx context.Context, client *aliyunoss.Client, cfg ossConfigPayload, sourceObjectKey string, sourceOriginalName string) (persistedWebPObject, error) {
	destinationObjectKey := persistedWebPObjectKey(sourceObjectKey)
	encodedDestination := base64.RawURLEncoding.EncodeToString([]byte(destinationObjectKey))
	result, err := client.ProcessObject(ctx, &aliyunoss.ProcessObjectRequest{
		Bucket:  aliyunoss.Ptr(cfg.Bucket),
		Key:     aliyunoss.Ptr(sourceObjectKey),
		Process: aliyunoss.Ptr("image/format,webp|sys/saveas,o_" + encodedDestination),
	})
	if err != nil {
		return persistedWebPObject{}, err
	}
	if result.ProcessStatus != "" && !strings.EqualFold(result.ProcessStatus, "OK") {
		s.deleteOSSObjectIfUnregistered(ctx, cfg, destinationObjectKey, "markdown-webp-process-failed")
		return persistedWebPObject{}, fmt.Errorf("OSS image process status: %s", result.ProcessStatus)
	}
	head, err := client.HeadObject(ctx, &aliyunoss.HeadObjectRequest{
		Bucket: aliyunoss.Ptr(cfg.Bucket),
		Key:    aliyunoss.Ptr(destinationObjectKey),
	})
	if err != nil {
		s.deleteOSSObjectIfUnregistered(ctx, cfg, destinationObjectKey, "markdown-webp-head-failed")
		return persistedWebPObject{}, err
	}
	baseName := strings.TrimSuffix(path.Base(sourceOriginalName), filepath.Ext(sourceOriginalName))
	if baseName == "" {
		baseName = "image"
	}
	return persistedWebPObject{
		ObjectKey:    destinationObjectKey,
		OriginalName: baseName + ".webp",
		SizeBytes:    head.ContentLength,
	}, nil
}

func randomObjectName() string { return newExportID() }

func normalizeObjectPrefix(value string) string {
	parts := strings.Split(strings.Trim(value, "/ "), "/")
	cleaned := make([]string, 0, len(parts))
	for _, part := range parts {
		if segment := normalizeObjectSegment(part); segment != "" {
			cleaned = append(cleaned, segment)
		}
	}
	return strings.Join(cleaned, "/")
}

func isAllowedObjectKey(objectKey string, configuredPrefix string) bool {
	if !validOSSKey(objectKey) || objectKey == "" || strings.HasPrefix(objectKey, "/") || strings.Contains(objectKey, "..") {
		return false
	}
	prefix := normalizeObjectPrefix(configuredPrefix)
	if prefix == "" {
		return true
	}
	return objectKey == prefix || strings.HasPrefix(objectKey, prefix+"/")
}

func normalizeSHA256(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	if len(value) != 64 {
		return ""
	}
	for _, r := range value {
		if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f') {
			return ""
		}
	}
	return value
}

func metadataValue(metadata map[string]string, key string) string {
	for currentKey, value := range metadata {
		if strings.EqualFold(currentKey, key) {
			return value
		}
	}
	return ""
}

func normalizeOSSEndpoint(value string) string {
	value = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(value)), "/")
	if value == "" {
		return ""
	}
	if !strings.HasPrefix(value, "http://") && !strings.HasPrefix(value, "https://") {
		return "https://" + value
	}
	return value
}

func defaultOSSEndpoint(region string) string {
	region = strings.TrimSpace(region)
	if region == "" {
		return ""
	}
	return "https://oss-" + region + ".aliyuncs.com"
}

func isCustomOSSEndpoint(endpoint string) bool {
	u, err := url.Parse(normalizeOSSEndpoint(endpoint))
	if err != nil {
		return true
	}
	h := strings.ToLower(u.Hostname())
	return h != "" && !strings.HasSuffix(h, ".aliyuncs.com") && !strings.HasSuffix(h, ".aliyun.com")
}

func requiresSecurityToken(accessKeyID string) bool {
	return strings.HasPrefix(strings.ToUpper(strings.TrimSpace(accessKeyID)), "STS.")
}

func normalizeObjectSegment(value string) string {
	value = strings.TrimSpace(value)
	value = strings.ToLower(value)
	var builder strings.Builder
	for _, r := range value {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_' || r == '-' {
			builder.WriteRune(r)
		}
	}
	return builder.String()
}

func normalizeProjectObjectSegment(value string) string {
	value = normalizeObjectSegment(value)
	if value == "" {
		return "unassigned"
	}
	return value
}

const maxPermissionBytes int64 = 1<<63 - 1

func permissionMiBToBytes(value int32) int64 {
	if value <= 0 {
		return 0
	}
	if value == maxPermissionValue {
		return maxPermissionBytes
	}
	return int64(value) * 1024 * 1024
}

func formatLimitBytes(value int64) string {
	if value == maxPermissionBytes {
		return "unlimited"
	}
	if value%(1024*1024) == 0 {
		return fmt.Sprintf("%d MiB", value/(1024*1024))
	}
	return fmt.Sprintf("%d bytes", value)
}

func allowedUploadExtension(ext string, allowedExtensions []string) bool {
	ext = normalizeExtension(ext)
	if ext == "" {
		return false
	}
	allowed := make(map[string]struct{}, len(allowedExtensions))
	for _, item := range normalizeAllowedExtensions(allowedExtensions) {
		allowed[item] = struct{}{}
	}
	_, ok := allowed[ext]
	return ok
}

func normalizeAllowedExtensions(values []string) []string {
	if values == nil {
		values = defaultOSSAllowedExtensions
	}
	seen := make(map[string]struct{}, len(values))
	result := make([]string, 0, len(values))
	for _, value := range values {
		ext := normalizeExtension(value)
		if ext == "" {
			continue
		}
		if _, ok := seen[ext]; ok {
			continue
		}
		seen[ext] = struct{}{}
		result = append(result, ext)
	}

	return result
}

func normalizeExtension(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	if value == "" {
		return ""
	}
	if !strings.HasPrefix(value, ".") {
		value = "." + value
	}
	if len(value) < 2 || strings.ContainsAny(value, `/\:*?"<>|`) {
		return ""
	}
	for _, r := range value[1:] {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_' || r == '-' || r == '+') {
			return ""
		}
	}
	return value
}
