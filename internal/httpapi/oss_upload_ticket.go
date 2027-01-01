package httpapi

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	aliyunoss "github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss"
)

var errOSSUploadTicketActivity = errors.New("persist OSS upload ticket activity")

// Remote preparation and signing precede every database lock. Only after the
// complete authoritative ticket and its original activity commit is it issued.
func (s *Server) issueOSSUploadTicket(w http.ResponseWriter, r *http.Request, client *aliyunoss.Client, cfg ossConfigPayload, req ossDirectUploadRequest, scope, category, source, objectPrefix, objectCategory, contentType string, expiresAt time.Time, expires time.Duration, blueprint bool, limits ossUserQuotaLimits, deferStored bool) {
	blueprintPublicID := ""
	if blueprint {
		blueprintPublicID = randomCatalogPublicID()
		category = ossBlueprintReleaseCategory(blueprintPublicID, "original")
		objectCategory = category
		objectPrefix = ossRoot(cfg.Prefix)
	}
	suffix := strings.TrimPrefix(objectPrefix, ossRoot(cfg.Prefix))
	objectKey := buildOSSObjectKeyForFile(ossRoleRoot(cfg, "raw")+suffix, objectCategory, req.OriginalName)
	if !validOSSTicketKey(cfg, objectKey) {
		writeError(w, http.StatusBadRequest, "reserved OSS upload namespace")
		return
	}
	req.Category, req.Source, req.ContentType = category, source, contentType
	response := map[string]any{"bucket": cfg.Bucket, "objectKey": objectKey, "category": category, "source": source, "originalName": req.OriginalName, "contentType": contentType, "sizeBytes": req.SizeBytes, "sha256": req.SHA256, "uploadRequired": true, "expiresAt": expiresAt, "storageUrl": ossStoredObjectURL(cfg, objectKey)}
	if requiresSynchronousCatalogImageValidation(source) {
		response["maxInputBytes"] = synchronousRasterLimit(source)
		response["maxOutputBytes"] = synchronousRasterLimit(source)
	}
	if blueprintPublicID != "" {
		response["blueprintId"] = blueprintPublicID
		response["blueprint"] = blueprintReceipt(blueprintPublicID, "uploading", "new")
	}
	uploadID := ""
	if req.UploadTransport == "relay" {
		relayURL := "/api/v1/blueprints/uploads/content"
		if strings.HasPrefix(scope, ossModCatalogScopePrefix) {
			relayURL = "/api/v1/mods/" + url.PathEscape(r.PathValue("siteId")) + "/catalog-imports/uploads/content"
		}
		response["method"], response["url"] = "PUT", relayURL
		response["headers"] = map[string]string{"Content-Type": "application/octet-stream", "X-Upload-Ticket": base64.RawURLEncoding.EncodeToString([]byte(objectKey))}
		response["uploadTransport"] = "relay"
	} else if shouldUseOSSMultipart(req.SizeBytes) {
		multipart, err := s.initiateOSSMultipartUpload(r.Context(), client, cfg, objectKey, contentType, req.SHA256, req.SizeBytes, expires)
		if err != nil {
			if multipart.UploadID != "" {
				s.cleanupUnissuedOSSMultipart(r, cfg, req, objectKey, multipart.UploadID, expiresAt, client)
			}
			s.insertOSSUploadLog(r.Context(), nil, currentClaims(r).Subject, objectKey, req.OriginalName, req.SizeBytes, s.requestClientLocation(r).IP, r.UserAgent(), "failed", err.Error())
			writeError(w, http.StatusBadGateway, "生成 OSS 分片上传请求失败")
			return
		}
		uploadID = multipart.UploadID
		expiresAt = multipart.LatestExpiry
		response["expiresAt"] = multipart.ExpiresAt
		response["method"], response["multipart"] = "MULTIPART", multipart
	} else {
		result, err := client.Presign(r.Context(), &aliyunoss.PutObjectRequest{CacheControl: aliyunoss.Ptr("private, no-store"), Bucket: aliyunoss.Ptr(cfg.Bucket), Key: aliyunoss.Ptr(objectKey), ContentType: aliyunoss.Ptr(contentType), ContentLength: aliyunoss.Ptr(req.SizeBytes), ForbidOverwrite: aliyunoss.Ptr("true"), Metadata: map[string]string{"sha256": req.SHA256}}, aliyunoss.PresignExpires(expires))
		if err != nil {
			writeError(w, http.StatusBadGateway, "生成 OSS 上传链接失败")
			return
		}
		response["method"], response["url"], response["headers"] = result.Method, result.URL, result.SignedHeaders
		expiresAt = result.Expiration
		response["expiresAt"] = expiresAt
	}
	if err := s.persistOSSUploadTicket(r, cfg, req, scope, objectKey, uploadID, blueprintPublicID, expiresAt, limits, deferStored); err != nil {
		// The capability has not been disclosed. Abort only the multipart upload
		// created above, and persist retryable cleanup if its provider is unavailable.
		if uploadID != "" {
			s.cleanupUnissuedOSSMultipart(r, cfg, req, objectKey, uploadID, expiresAt, client)
		}
		if writePhysicalCapacityError(w, err) || writeOSSLocationChange(w, err) {
			return
		}
		if errors.Is(err, errWritePermissionDenied) || errors.Is(err, errWriteAccountBanned) {
			writeCurrentWriteActorFailure(w, err)
			return
		}
		if errors.Is(err, errOSSUploadTicketActivity) {
			writeError(w, http.StatusInternalServerError, "failed to persist OSS upload ticket activity")
			return
		}
		var quotaErr *ossUserQuotaError
		if errors.As(err, &quotaErr) {
			writeOSSUserQuotaError(w, err)
			return
		}
		writeError(w, http.StatusInternalServerError, "保存 OSS 上传会话失败")
		return
	}
	writeJSON(w, http.StatusOK, response)
}

func (s *Server) persistOSSUploadTicket(r *http.Request, cfg ossConfigPayload, req ossDirectUploadRequest, scope, objectKey, uploadID, blueprintPublicID string, expiresAt time.Time, limits ossUserQuotaLimits, deferStored bool) error {
	ctx := r.Context()
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err = s.lockOSSSettingsRevision(ctx, tx, cfg); err != nil {
		return err
	}
	limits, err = currentUploadLimits(r, tx, scope, req.Category, req.SizeBytes)
	if err != nil {
		return err
	}
	kind := "put"
	if uploadID != "" {
		kind = "multipart"
	}
	if err := recordOSSUploadCapabilityTx(ctx, tx, cfg, objectKey, currentClaims(r).Subject, ossUploadCapability{Kind: kind, UploadID: uploadID, ExpiresAt: expiresAt}); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `insert into oss_upload_intents(object_key,owner_id,bucket,endpoint,region,use_cname,upload_id,scope,category,source,original_name,content_type,sha256,size_bytes,cleanup_after,draft_public_id,transform_version)
        values($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15::timestamptz+interval '24 hours',$16,2)`,
		objectKey, currentClaims(r).Subject, cfg.Bucket, cfg.Endpoint, cfg.Region, cfg.UseCName || isCustomOSSEndpoint(cfg.Endpoint), uploadID, scope, req.Category, req.Source, req.OriginalName, req.ContentType, req.SHA256, req.SizeBytes, expiresAt, blueprintPublicID); err != nil {
		return err
	}
	if blueprintPublicID != "" {
		id, _, createErr := createPendingBlueprintTx(ctx, tx, currentClaims(r).Subject, req.OriginalName, expiresAt, blueprintPublicID)
		if createErr != nil {
			return createErr
		}
		if _, err = tx.Exec(ctx, `update blueprints set original_object_key=$2,forced_review_reason=case when $3 then 'anti_abuse:upload.presign' else '' end where id=$1`, id, objectKey, antiAbuseModerationRequired(r)); err != nil {
			return err
		}
	}
	if usesUserUploadQuota(scope) {
		stored := req.SizeBytes
		if deferStored {
			stored = 0
		}
		if err = reserveUserOSSUploadQuotaTx(ctx, tx, currentClaims(r).Subject, objectKey, req.SizeBytes, stored, expiresAt, limits); err != nil {
			return err
		}
	}
	if uploadID != "" {
		if err = registerOSSMultipartSessionTx(ctx, tx, currentClaims(r).Subject, cfg, req, objectKey, uploadID, expiresAt); err != nil {
			return err
		}
	}
	if err = enqueueRequestActivityTx(r, tx); err != nil {
		return fmt.Errorf("%w: %w", errOSSUploadTicketActivity, err)
	}
	return tx.Commit(ctx)
}

func (s *Server) cleanupUnissuedOSSMultipart(r *http.Request, cfg ossConfigPayload, req ossDirectUploadRequest, objectKey, uploadID string, expiresAt time.Time, client *aliyunoss.Client) {
	abortCtx, stopAbort := context.WithTimeout(context.Background(), 10*time.Second)
	// The SDK supplied this ID directly when it created the unissued upload.
	abortErr := abortProviderMultipart(abortCtx, client, cfg, objectKey, uploadID)
	stopAbort()
	if abortErr == nil {
		return
	}

	// A timed-out provider request still needs a live context to journal cleanup.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	tx, err := s.db.Begin(ctx)
	if err == nil {
		defer tx.Rollback(ctx)
		err = registerOSSMultipartSessionTx(ctx, tx, currentClaims(r).Subject, cfg, req, objectKey, uploadID, expiresAt)
		if err == nil {
			_, err = tx.Exec(ctx, `update oss_multipart_sessions set status='cleanup_pending',next_attempt_at=now() where bucket=$1 and endpoint=$2 and object_key=$3 and upload_id=$4`, cfg.Bucket, cfg.Endpoint, objectKey, uploadID)
		}
		if err == nil {
			err = tx.Commit(ctx)
		}
	}
	if err != nil {
		s.observeOSSWriteFailure("unissued_multipart_cleanup", objectKey, err)
	}
}

var errOSSReuseCoverBinding = errors.New("bind reused OSS cover")

func (s *Server) commitOSSReuseTicket(r *http.Request, cfg ossConfigPayload, fileID, coverID int64, filePublicID, objectKey, scanStatus string, blueprint bool, scope, category, source, contentType string, req ossDirectUploadRequest) (map[string]any, error) {
	ctx := r.Context()
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	if err = s.lockOSSSettingsRevision(ctx, tx, cfg); err != nil {
		return nil, err
	}
	if _, err = currentUploadLimits(r, tx, scope, category, req.SizeBytes); err != nil {
		return nil, err
	}
	if filePublicID != "" {
		// Never release the precomputed signature if a scan, replacement or
		// storage switch changed its authorization during the lookup.
		tag, checkErr := tx.Exec(ctx, `select 1 from oss_files file where file.public_id=$1 and file.object_key=$2
		 and file.bucket=$3 and file.region=$4 and `+userFileStorageEndpoint+`=$5 and file.scan_status=$6
		 and file.status='active' and file.source_hash_verified and file.uploader_id=$7 and file.category=$8 and file.source=$9 and file.sha256=$10 and file.source_size_bytes=$11
 and exists(select from oss_upload_byte_bindings binding join oss_upload_intents i on i.object_key=binding.upload_object_key where binding.file_id=file.id
 and i.state='adopted' and i.original_name=$12 and i.content_type=$13 and i.scope=$14 and i.transform_version=2 and `+ossByteBindingCurrentFileProofSQL+`) for share of file`, filePublicID, objectKey, cfg.Bucket, cfg.Region, cfg.Endpoint, scanStatus, currentClaims(r).Subject, category, source, req.SHA256, req.SizeBytes, req.OriginalName, contentType, scope)
		if checkErr != nil {
			return nil, checkErr
		}
		if tag.RowsAffected() != 1 {
			return nil, errOSSCompletedIdentityConflict
		}
	}
	if coverID > 0 {
		if err = bindReusableBlueprintCoverTx(ctx, tx, coverID, currentClaims(r).Subject, filePublicID, objectKey); err != nil {
			return nil, fmt.Errorf("%w: %w", errOSSReuseCoverBinding, err)
		}
	}
	var result map[string]any
	if blueprint {
		result, err = s.blueprintForExistingFileTx(ctx, tx, fileID, currentClaims(r).Subject)
		if err == nil && result != nil && result["disposition"] == "new" && antiAbuseModerationRequired(r) {
			_, err = tx.Exec(ctx, `update blueprints set forced_review_reason='anti_abuse:upload.reuse' where public_id=$1`, result["id"])
		}
		if err != nil {
			return nil, err
		}
	}
	if err = enqueueRequestActivityTx(r, tx); err != nil {
		return nil, fmt.Errorf("%w: %w", errOSSUploadTicketActivity, err)
	}
	return result, tx.Commit(ctx)
}

func writeOSSLocationChange(w http.ResponseWriter, err error) bool {
	if !errors.Is(err, errOSSDeletionCredentialsUnavailable) {
		return false
	}
	writeAPIError(w, 503, "FILE_LOCATION_UNAVAILABLE", "存储配置已更改，请重试", 15, nil)
	return true
}
