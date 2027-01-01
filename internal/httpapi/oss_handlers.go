package httpapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	aliyunoss "github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss"
	"github.com/jackc/pgx/v5"
)

var errOSSConfigurationUnavailable = errors.New("OSS configuration is unavailable")

const maxOSSUploadBytes = 2 << 30

const (
	ossReportEvidenceScope = "report_evidence"
	maxReportEvidenceBytes = int64(25 << 20)
)

const (
	ossDownloadModePresigned      = "oss_presigned"
	maxOSSDownloadURLTTLMinutes   = 60
	ossProjectIntroCategory       = "project/intro"
	ossProjectDownloadCategory    = "project/download"
	ossModExportScopePrefix       = "mod_export:"
	ossModCatalogScopePrefix      = "mod_catalog:"
	ossProjectDownloadScopePrefix = "project_download:"
)

var defaultOSSAllowedExtensions = []string{
	".jpg", ".jpeg", ".png", ".gif", ".webp", ".bmp", ".svg",
	".mp4", ".webm", ".mov", ".avi",
	".pdf", ".doc", ".docx", ".xls", ".xlsx", ".ppt", ".pptx", ".md",
	".txt", ".log", ".json", ".nbt", ".schem", ".schematic", ".litematic",
	".zip", ".rar", ".7z", ".jar", ".gz", ".tar",
}

type ossConfigPayload struct {
	DeliveryAliases          []string `json:"deliveryAliases,omitempty"`
	environment              string
	EditRevision             string `json:"revision,omitempty"`
	revision                 [32]byte
	failure                  error
	Enabled                  bool     `json:"enabled"`
	Region                   string   `json:"region"`
	Endpoint                 string   `json:"endpoint"`
	PublicEndpoint           string   `json:"publicEndpoint"`
	Bucket                   string   `json:"bucket"`
	AccessKeyID              string   `json:"accessKeyId"`
	ClearSecurityToken       bool     `json:"clearSecurityToken,omitempty"`
	RestoreDefaultExtensions bool     `json:"restoreDefaultExtensions,omitempty"`
	AccessKeySecret          string   `json:"accessKeySecret,omitempty"`
	SecurityToken            string   `json:"securityToken,omitempty"`
	HasAccessKeySecret       bool     `json:"hasAccessKeySecret,omitempty"`
	HasSecurityToken         bool     `json:"hasSecurityToken,omitempty"`
	UseCName                 bool     `json:"useCName"`
	Prefix                   string   `json:"prefix"`
	DownloadURLTTLMinutes    int      `json:"downloadUrlTtlMinutes"`
	DownloadURLMode          string   `json:"downloadUrlMode"`
	AllowedExtensions        []string `json:"allowedExtensions"`
	BucketAccessPolicy       string   `json:"bucketAccessPolicy,omitempty"`
	TemporaryDownload        string   `json:"temporaryDownloadPolicy,omitempty"`
}

type ossPresignRequest struct {
	FilePublicID   string `json:"fileId,omitempty"`
	ObjectKey      string `json:"objectKey"`
	ExpiresMinutes int    `json:"expiresMinutes"`
}

type ossDirectUploadRequest struct {
	UploadTransport string `json:"uploadTransport,omitempty"`
	OriginalName    string `json:"originalName"`
	ContentType     string `json:"contentType"`
	SizeBytes       int64  `json:"sizeBytes"`
	SHA256          string `json:"sha256"`
	Category        string `json:"category"`
	Source          string `json:"source"`
	Prefix          string `json:"prefix"`
	ProjectUniqueID string `json:"projectUniqueId"`
	ProjectType     string `json:"projectType"`
	ContentPublicID string `json:"contentPublicId"`
	ExpiresMinutes  int    `json:"expiresMinutes"`
}

type ossCompleteUploadRequest struct {
	scope             string
	location          *ossConfigPayload
	ObjectKey         string `json:"objectKey"`
	OriginalName      string `json:"originalName"`
	ContentType       string `json:"contentType"`
	SizeBytes         int64  `json:"sizeBytes"`
	SHA256            string `json:"sha256"`
	Category          string `json:"category"`
	Source            string `json:"source"`
	MultipartUploadID string `json:"multipartUploadId"`
	MultipartAction   string `json:"multipartAction"`
}

func (s *Server) createOSSDirectUpload(w http.ResponseWriter, r *http.Request) {
	s.createOSSDirectUploadWithScope(w, r, "")
}

func (s *Server) createUserOSSDirectUpload(w http.ResponseWriter, r *http.Request) {
	s.createOSSDirectUploadWithScope(w, r, "user")
}

func (s *Server) createOSSDirectUploadWithScope(w http.ResponseWriter, r *http.Request, scope string) {
	client, cfg, err := s.ossClient(r.Context())
	if err != nil {
		writeUploadStorageFailure(w, cfg, err)
		return
	}
	var req ossDirectUploadRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "请求格式不正确")
		return
	}
	req.OriginalName = strings.TrimSpace(req.OriginalName)
	if req.OriginalName == "" {
		writeError(w, http.StatusBadRequest, "请选择要上传的文件")
		return
	}
	if req.SizeBytes <= 0 || req.SizeBytes > maxOSSUploadBytes {
		writeError(w, http.StatusBadRequest, "上传内容过大或文件大小不正确")
		return
	}
	req.SHA256 = normalizeSHA256(req.SHA256)
	if req.SHA256 == "" {
		writeError(w, http.StatusBadRequest, "缺少文件 SHA-256 哈希")
		return
	}
	ext := strings.ToLower(filepath.Ext(req.OriginalName))
	blueprintUpload := scope == "user" && isBlueprintExtension(ext)
	if blueprintUpload && (req.SizeBytes <= 0 || req.SizeBytes > maxBlueprintSourceBytes) {
		writeAPIError(w, http.StatusRequestEntityTooLarge, "BLUEPRINT_SOURCE_SIZE_LIMIT", "blueprint source exceeds the processing size limit", 0, nil)
		return
	}
	modExportUniqueID := strings.TrimPrefix(scope, ossModExportScopePrefix)
	isModExport := modExportUniqueID != scope && modExportUniqueID != ""
	modCatalogUniqueID := strings.TrimPrefix(scope, ossModCatalogScopePrefix)
	isModCatalog := modCatalogUniqueID != scope && modCatalogUniqueID != ""
	projectDownloadType, projectDownloadID, isProjectDownload := parseOSSProjectDownloadScope(scope)
	isReportEvidence := scope == ossReportEvidenceScope
	if isReportEvidence && (req.SizeBytes > maxReportEvidenceBytes || !reportEvidenceExtensionAllowed(ext)) {
		writeError(w, http.StatusBadRequest, "举报附件类型不支持或超过 25MB")
		return
	}
	if (isModCatalog && req.SizeBytes > embeddedIconImportMaxBytes) || (isModExport && ext != ".zip") || (isModCatalog && ext != embeddedIconExtension(req.Source)) || (isProjectDownload && !projectFileExtensionAllowed(projectDownloadType, ext)) || (!isReportEvidence && !isModExport && !isModCatalog && !isProjectDownload && !allowedUploadExtension(ext, cfg.AllowedExtensions)) {
		writeError(w, http.StatusBadRequest, "当前文件类型不允许上传")
		return
	}
	rawCategory := strings.TrimSpace(req.Category)
	category := normalizeObjectSegment(rawCategory)
	if category == "" {
		category = "misc"
	}
	source := strings.TrimSpace(req.Source)
	if reservedLogoSource(source) {
		writeAPIError(w, 400, "OSS_RESERVED_SOURCE", "reserved upload source", 0, nil)
		return
	}
	isCatalogImageUpload := scope == "user" && requiresSynchronousCatalogImageValidation(source)
	if webTextureKind(source) != "" && (ext != ".png" || normalizeRasterContentType(req.ContentType) != "image/png") {
		writeAPIError(w, 422, "TEXTURE_PNG_REQUIRED", "texture must be a PNG", 0, nil)
		return
	}
	if limit := synchronousRasterLimit(source); isCatalogImageUpload && req.SizeBytes > limit {
		writeAPIError(w, 413, "OSS_RASTER_LIMIT", "图片超过处理上限", 0, map[string]any{"maxInputBytes": limit, "maxOutputBytes": limit})
		return
	}
	coverBlueprintID, coverPublicID := int64(0), ""
	if parsedCoverPublicID, ok := blueprintCoverPublicID(source); scope == "user" && ok {
		if strings.EqualFold(strings.TrimSpace(strings.SplitN(req.ContentType, ";", 2)[0]), "image/apng") || ext == ".apng" {
			writeAPIError(w, 422, "BLUEPRINT_ANIMATED_PNG", "蓝图封面需要静态 PNG 或其他受支持的图片", 0, nil)
			return
		}
		coverPublicID = parsedCoverPublicID
		if err := s.db.QueryRow(r.Context(), `select id from blueprints where public_id=$1 and owner_id=$2 and status<>'deleted'`, coverPublicID, currentClaims(r).Subject).Scan(&coverBlueprintID); err != nil {
			writeError(w, http.StatusForbidden, "没有权限上传该蓝图的封面")
			return
		}
	}
	canRelay := scope == "user" && validBlueprintRelayTarget(req.OriginalName, req.ContentType, source, blueprintUpload, req.SizeBytes) ||
		isModCatalog && normalizeEmbeddedIconImportSource(source) == iconExporterImportSource
	if req.UploadTransport != "" && (req.UploadTransport != "relay" || !canRelay) {
		writeError(w, 400, "invalid upload transport")
		return
	}
	if isModExport {
		source = "mcmods_exporter"
	} else if isModCatalog {
		source = normalizeEmbeddedIconImportSource(source)
		if source == "" {
			writeError(w, http.StatusBadRequest, "unsupported catalog importer")
			return
		}
	} else if isProjectDownload {
		source = "project_download"
	} else if isReportEvidence {
		source = "report_evidence"
	}
	objectPrefix := ossRoot(cfg.Prefix)
	if scope == "" && !validOSSRoot(req.Prefix) {
		writeError(w, 400, "invalid OSS prefix")
		return
	}
	if requestedPrefix := normalizeObjectPrefix(req.Prefix); requestedPrefix != "" {
		objectPrefix = requestedPrefix
	}
	objectCategory := category
	if scope == "user" {
		category, err = s.resolveUserOSSUploadCategory(r, category, source)
		if err != nil {
			writeUploadCategoryError(w, err)
			return
		}
		objectPrefix = ossRoot(cfg.Prefix)
		objectCategory = category
		if coverBlueprintID > 0 {
			category = ossBlueprintTextCategory(coverPublicID, "cover")
			objectCategory = category
		}
	} else if isModExport {
		category, objectCategory = ossModExportUploadCategories(modExportUniqueID, currentClaims(r).Subject)
		objectPrefix = ossRoot(cfg.Prefix)
	} else if isModCatalog {
		category = ossModImportCategory(modCatalogUniqueID, source, "catalog")
		objectCategory = category
		objectPrefix = ossRoot(cfg.Prefix)
	} else if isProjectDownload {
		category = ossProjectReleaseCategory(projectDownloadType, projectDownloadID)
		objectCategory = ossOwnerObjectCategory(category, currentClaims(r).Subject)
		objectPrefix = ossRoot(cfg.Prefix)
	} else if isReportEvidence {
		category = path.Join("moderation", "report-evidence", strconv.FormatInt(currentClaims(r).Subject, 10))
		objectCategory = category
		objectPrefix = ossRoot(cfg.Prefix)
	} else if rawCategory == ossProjectIntroCategory || category == "project_intro" || category == "projectintro" {
		projectType := defaultString(normalizeObjectSegment(req.ProjectType), "mod")
		contentPublicID := defaultString(normalizeObjectSegment(req.ContentPublicID), req.ProjectUniqueID)
		category = ossProjectTextCategory(projectType, req.ProjectUniqueID, contentPublicID)
		objectCategory = category
		objectPrefix = ossRoot(cfg.Prefix)
	} else if rawCategory == ossProjectDownloadCategory || category == "project_download" || category == "projectdownload" {
		category = ossProjectReleaseCategory(defaultString(normalizeObjectSegment(req.ProjectType), "mod"), req.ProjectUniqueID)
		objectCategory = category
		objectPrefix = ossRoot(cfg.Prefix)
	}
	if !isAllowedObjectKey(objectPrefix, ossRoot(cfg.Prefix)) {
		writeError(w, http.StatusBadRequest, "上传前缀必须位于当前 OSS 根目录")
		return
	}
	contentType := strings.TrimSpace(req.ContentType)
	if contentType == "" {
		contentType = mime.TypeByExtension(ext)
	}
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	if (scope == "user" && articleRaster(source, contentType) || shouldPersistMarkdownImageAsWebP(req.OriginalName, contentType, source, category)) && req.SizeBytes > maximumSynchronousRasterBytes {
		writeAPIError(w, 413, "OSS_RASTER_LIMIT", "image exceeds processing limit", 0, nil)
		return
	}
	if blueprintUpload {
		var blueprint map[string]any
		reuseErr := pgx.BeginFunc(r.Context(), s.db, func(tx pgx.Tx) error {
			ctx := r.Context()
			if e := s.lockOSSSettingsRevision(ctx, tx, cfg); e != nil {
				return e
			}
			actor, e := resolveCurrentWriteActorTx(ctx, tx, currentClaims(r))
			if e != nil {
				return e
			}
			blueprint, e = reusableBlueprintLocked(ctx, tx, req.SHA256, req.SizeBytes, actor.Subject, cfg)
			if e != nil || blueprint == nil {
				return e
			}
			return enqueueRequestActivityTx(r, tx)
		})
		if reuseErr != nil {
			writeError(w, 503, "cannot recheck blueprint")
			return
		}
		if blueprint != nil {
			writeJSON(w, http.StatusOK, map[string]any{
				"uploadRequired": false,
				"blueprint":      blueprint,
				"blueprintId":    blueprint["id"],
			})
			return
		}
	}
	var existing map[string]any
	var exists bool
	if isProjectDownload || isReportEvidence {
		// Project files keep their own immutable object path even when another
		// project happens to upload the same JAR.
		exists = false
	} else {
		lookup := ossFileHashLookup{Location: &cfg, OriginalName: req.OriginalName, DeclaredType: contentType, Scope: scope,
			Category:       category,
			Source:         source,
			ScanStatuses:   []string{"pending", "clean", "trusted_generated"},
			RequireRaster:  isCatalogImageUpload,
			RequireTrusted: isCatalogImageUpload,
			// A policy-cancelled attempt requires a genuinely new upload. Keep
			// its old immutable source for audit, but do not deduplicate back to it.
			ExcludePolicyCancelledSources: isModExport || isModCatalog,
		}
		{
			uploaderID := currentClaims(r).Subject
			lookup.UploaderID = &uploaderID
		}
		existing, exists, err = s.findExistingOSSFileByHashExact(r.Context(), req.SHA256, req.SizeBytes, lookup)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "读取可复用 OSS 文件失败")
			return
		}
	}
	var existingInternalID int64
	if exists && (blueprintUpload || coverBlueprintID > 0) {
		if coverBlueprintID > 0 {
			var file trustedRasterOSSFile
			file, err = resolveTrustedRasterOSSFilePublicID(r.Context(), s.db, fmt.Sprint(existing["id"]), ossRasterBindingScope{UploaderID: currentClaims(r).Subject})
			existingInternalID = file.ID
		} else {
			existingInternalID, err = s.resolveActiveOSSFileInternalIDForUploader(r.Context(), fmt.Sprint(existing["id"]), currentClaims(r).Subject)
		}
		if errors.Is(err, pgx.ErrNoRows) {
			exists = false
		} else if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to resolve existing OSS file")
			return
		}
	}
	if exists {
		objectKey := fmt.Sprint(existing["objectKey"])
		access, accessErr := s.ossReceiptAccess(r.Context(), cfg, objectKey, fmt.Sprint(existing["scanStatus"]), source)
		if accessErr != nil {
			writeError(w, http.StatusBadGateway, "failed to generate OSS access URL")
			return
		}
		response := map[string]any{
			"uploadRequired": false, "scanStatus": existing["scanStatus"],
			"file":         existing,
			"id":           existing["id"],
			"bucket":       existing["bucket"],
			"objectKey":    existing["objectKey"],
			"category":     existing["category"],
			"source":       existing["source"],
			"originalName": existing["originalName"],
			"contentType":  existing["contentType"],
			"sizeBytes":    existing["sizeBytes"],
			"sha256":       existing["sha256"],
			"accessUrl":    access.URL,
			"storageUrl":   ossStoredObjectURL(cfg, objectKey),
		}
		if access.URL == "" {
			delete(response, "accessUrl")
			delete(response, "storageUrl")
		}
		blueprint, commitErr := s.commitOSSReuseTicket(r, cfg, existingInternalID, coverBlueprintID, fmt.Sprint(existing["id"]), objectKey, fmt.Sprint(existing["scanStatus"]), blueprintUpload, scope, category, source, contentType, req)
		if commitErr != nil {
			if errors.Is(commitErr, errWritePermissionDenied) || errors.Is(commitErr, errWriteAccountBanned) {
				writeCurrentWriteActorFailure(w, commitErr)
				return
			}
			var quota *ossUserQuotaError
			if errors.As(commitErr, &quota) {
				writeOSSUserQuotaError(w, commitErr)
				return
			}
			if writeOSSLocationChange(w, commitErr) {
				return
			}
			if errors.Is(commitErr, errOSSCompletedIdentityConflict) {
				writeError(w, 409, "file changed before upload reuse")
				return
			}
			if errors.Is(commitErr, errReusableBlueprintCoverChanged) {
				writeError(w, http.StatusConflict, "蓝图或封面文件状态已变化，请重新提交")
				return
			}
			if errors.Is(commitErr, errOSSReuseCoverBinding) {
				writeError(w, http.StatusInternalServerError, "保存蓝图封面失败")
				return
			}
			writeBlueprintUploadAssociationError(w, commitErr, "failed to persist reused OSS upload ticket")
			return
		}
		if blueprint != nil {
			response["blueprint"] = blueprint
			response["blueprintId"] = blueprint["id"]
		}
		if coverPublicID != "" {
			if err = s.attachCompletedOSSUploadAssociations(r.Context(), response, existingInternalID, currentClaims(r).Subject, source); err != nil {
				writeError(w, 503, "cannot verify cover")
				return
			}
		}
		writeJSON(w, http.StatusOK, response)
		return
	}
	var quotaLimits ossUserQuotaLimits
	deferStoredSizeCheck := false
	if usesUserUploadQuota(scope) {
		quotaLimits, err = ossUserQuotaLimitsForRequest(r)
		if err == nil {
			err = quotaLimits.validateSingle(req.SizeBytes)
		}
		if err != nil {
			writeOSSUserQuotaError(w, err)
			return
		}
		deferStoredSizeCheck = shouldPersistMarkdownImageAsWebP(req.OriginalName, contentType, source, category) ||
			isModResourceRenderUploadSource(source)
	}
	expiresMinutes := req.ExpiresMinutes
	if expiresMinutes <= 0 {
		expiresMinutes = 10
	}
	if expiresMinutes > 60 {
		expiresMinutes = 60
	}
	expires := time.Duration(expiresMinutes) * time.Minute
	uploadExpiresAt := time.Now().Add(expires)
	s.issueOSSUploadTicket(w, r, client, cfg, req, scope, category, source, objectPrefix, objectCategory, contentType, uploadExpiresAt, expires, blueprintUpload, quotaLimits, deferStoredSizeCheck)
}

var errReusableBlueprintCoverChanged = errors.New("reusable blueprint cover changed")

func (s *Server) completeOSSDirectUpload(w http.ResponseWriter, r *http.Request) {
	s.completeOSSDirectUploadWithScope(w, r, "")
}

func (s *Server) completeUserOSSDirectUpload(w http.ResponseWriter, r *http.Request) {
	s.completeOSSDirectUploadWithScope(w, r, "user")
}

func (s *Server) completeOSSDirectUploadWithScope(w http.ResponseWriter, r *http.Request, scope string) {
	client, cfg, err := s.ossClient(r.Context())
	if err != nil {
		writeUploadStorageFailure(w, cfg, err)
		return
	}
	r = r.WithContext(context.WithValue(r.Context(), ossReadMetricsKey{}, &s.ossWrites))
	req, ok := s.normalizeUploadCompletion(w, r, cfg, scope)
	if !ok {
		return
	}
	isReportEvidence := scope == ossReportEvidenceScope
	if req.MultipartUploadID != "" && req.MultipartAction == "abort" {
		settlement, settlementErr := s.beginOSSMultipartSettlementWithRequest(r.Context(), currentClaims(r).Subject, cfg, req, "abort", r)
		if writeOSSMultipartSettlementError(w, settlementErr) {
			return
		}
		var abortErr error
		if !settlement.Already {
			abortErr = abortOSSMultipartUpload(r.Context(), client, cfg, req.ObjectKey, req.MultipartUploadID)
		}
		if settlementErr = s.finishOSSMultipartSettlement(r.Context(), settlement, "abort", abortErr); settlementErr != nil {
			writeError(w, http.StatusInternalServerError, "保存 OSS 分片取消状态失败")
			return
		}
		if abortErr != nil {
			writeError(w, http.StatusBadGateway, "取消 OSS 分片上传失败")
			return
		}

		s.insertOSSUploadLog(r.Context(), nil, currentClaims(r).Subject, req.ObjectKey, req.OriginalName, req.SizeBytes, s.requestClientLocation(r).IP, r.UserAgent(), "cancelled", "multipart upload aborted")
		writeJSON(w, http.StatusOK, map[string]any{"aborted": true})
		return
	}
	req.scope = scope
	req.location = &cfg
	// Older callers may omit the size. Only the immutable issued size can
	// supply that value. All other ticket attributes are still compared.
	if req.SizeBytes == 0 {
		err = s.db.QueryRow(r.Context(), `select size_bytes from oss_upload_intents where object_key=$1 and owner_id=$2`, req.ObjectKey, currentClaims(r).Subject).Scan(&req.SizeBytes)
		if errors.Is(err, pgx.ErrNoRows) {
			err = errOSSCompletedIdentityConflict
		}
		if err != nil {
			writeOSSByteBindingMutationError(w, err, "cannot load OSS upload ticket")
			return
		}
	}
	if strings.HasPrefix(scope, ossModCatalogScopePrefix) && req.SizeBytes > embeddedIconImportMaxBytes {
		writeError(w, 413, "catalog input exceeds limit")
		return
	}
	if err = verifyUploadIntent(r.Context(), s.db, cfg, req, currentClaims(r).Subject, false); err != nil {
		writeOSSByteBindingMutationError(w, err, "cannot verify OSS upload ticket")
		return
	}
	reverifiedBinding, reverifyErr := s.reverifyOSSCompletedByteBinding(r.Context(), client, cfg, currentClaims(r).Subject, req)
	if reverifyErr != nil {
		if errors.Is(reverifyErr, errOSSCompletedIdentityConflict) {
			writeOSSByteBindingMutationError(w, reverifyErr, "上传记录已变化")
			return
		}
		if errors.Is(reverifyErr, errOSSByteBindingPersistence) {
			writeError(w, http.StatusInternalServerError, "读取上传确认失败")
		} else {
			writeError(w, http.StatusBadGateway, "暂时无法核对已上传文件，请稍后重试")
		}
		return
	}
	if s.replayOSSReceipt(w, r, cfg, req, isReportEvidence, scope, reverifiedBinding, false) {
		return
	}
	head, ok := s.prepareUploadHead(w, r, client, cfg, req)
	if !ok {
		return
	}
	var quotaLimits ossUserQuotaLimits
	if usesUserUploadQuota(scope) {
		quotaLimits, err = ossUserQuotaLimitsForRequest(r)
		if err == nil {
			err = quotaLimits.validateSingle(head.ContentLength)
		}
		if err != nil {
			writeOSSUserQuotaError(w, err)
			return
		}
	}
	if inspectUploadImage(req) || isReportEvidence {
		release, e := reserveMedia(r.Context(), 80<<20)
		if e != nil {
			writeAPIError(w, 429, "OSS_MEDIA_BUSY", "media processing busy", 2, nil)
			return
		}
		defer release()
	}
	issued := req
	byteBinding, bindingErr := s.sealOSSUploadedSource(r.Context(), client, cfg, req, currentClaims(r).Subject, head)
	if bindingErr != nil {
		if writePhysicalCapacityError(w, bindingErr) {
			return
		}
		if errors.Is(bindingErr, errOSSPreparationBusy) {
			writeAPIError(w, 409, "OSS_PREPARING", "upload confirmation in progress", 2, nil)
			return
		}
		if errors.Is(bindingErr, errOSSReadFailed) {
			writeOSSVerificationError(w, bindingErr)
		} else if errors.Is(bindingErr, errOSSByteMismatch) {
			writeOSSVerificationError(w, bindingErr)
		} else if errors.Is(bindingErr, errOSSCompletedIdentityConflict) {
			writeOSSByteBindingMutationError(w, bindingErr, "upload changed")
		} else if errors.Is(bindingErr, errOSSRawUploadRetired) {
			writeError(w, http.StatusGone, "原上传已按保留规则清理，请重新上传")
		} else if errors.Is(bindingErr, errOSSByteBindingPersistence) {
			writeError(w, http.StatusInternalServerError, "保存上传确认失败")
		} else {
			writeError(w, http.StatusBadGateway, "暂时无法核对上传文件，请稍后重试")
		}
		return
	}
	adopted := false
	defer func() {
		byteBinding.stop()
		if !adopted {
			s.discardOSSByteBinding(byteBinding)
		}
	}()
	prepared, ok := s.prepareStoredUpload(w, r.WithContext(byteBinding.ctx), client, cfg, req, byteBinding, head)
	if !ok {
		return
	}
	byteBinding.stop()
	adopted = s.adoptPreparedUpload(w, r, cfg, issued, prepared, byteBinding, quotaLimits)
}

type preparedOSSUpload struct {
	file                                                   ossCompleteUploadRequest
	size                                                   int64
	contentType, scanStatus, storedSHA256, imageProcessLog string
	converted                                              bool
	access                                                 ossObjectAccess
}

func (s *Server) prepareStoredUpload(w http.ResponseWriter, r *http.Request, client *aliyunoss.Client, cfg ossConfigPayload, req ossCompleteUploadRequest, byteBinding *ossUploadByteBinding, head *aliyunoss.HeadObjectResult) (preparedOSSUpload, bool) {
	var err error
	isReportEvidence := req.scope == ossReportEvidenceScope
	req.ObjectKey = byteBinding.SourceKey
	size := head.ContentLength
	contentType := req.ContentType
	if head.ContentType != nil && *head.ContentType != "" {
		contentType = *head.ContentType
	}
	if isReportEvidence {
		if inspectErr := validateReportEvidenceObject(r.Context(), client, cfg, req.ObjectKey, req.OriginalName, contentType, size); inspectErr != nil {
			if errors.Is(inspectErr, errOSSReadFailed) {
				writeOSSVerificationError(w, inspectErr)
				return preparedOSSUpload{}, false
			}
			s.deleteOSSObjectIfUnregistered(r.Context(), cfg, req.ObjectKey, "report-evidence-validation-failed")
			writeError(w, http.StatusUnprocessableEntity, inspectErr.Error())
			return preparedOSSUpload{}, false
		}
		contentType = evidenceMIME(req.OriginalName)
	}
	if len(byteBinding.raster) > 0 && strings.EqualFold(filepath.Ext(req.OriginalName), ".png") {
		if err = validateStaticPNG(byteBinding.raster); err != nil {
			writeAPIError(w, 422, "OSS_RASTER_INVALID", "invalid or animated PNG", 0, nil)
			return preparedOSSUpload{}, false
		}
	}
	article := req.scope == "user" && articleRaster(req.Source, req.ContentType)
	if inspectUploadImage(req) && normalizeRasterContentType(req.ContentType) != normalizeRasterContentType(contentType) {
		writeAPIError(w, 422, "OSS_RASTER_INVALID", "stored image type changed", 0, nil)
		return preparedOSSUpload{}, false
	}
	if shouldPersistMarkdownImageAsWebP(req.OriginalName, contentType, req.Source, req.Category) {
		if _, e := validateRasterImageBytes(byteBinding.raster, contentType); e != nil {
			writeAPIError(w, 422, "OSS_RASTER_INVALID", "invalid source image", 0, nil)
			return preparedOSSUpload{}, false
		}
	}
	converted := false
	imageProcessLog := ""
	if isModResourceRenderUploadSource(req.Source) {
		if err = s.planOSSByteBindingStoredKey(byteBinding, persistedModResourceRenderObjectKey(req.ObjectKey)); err != nil {
			writeOSSByteBindingMutationError(w, err, "暂时无法确认上传，请重试")
			return preparedOSSUpload{}, false
		}
		resizedObject, resized, resizeErr := s.persistOversizedModResourceRender(
			r.Context(), client, cfg, req.ObjectKey, contentType, byteBinding.raster,
		)
		if resizeErr != nil {
			s.deleteOSSObjectIfUnregistered(r.Context(), cfg, req.ObjectKey, "mod-resource-render-failed")
			s.insertOSSUploadLog(r.Context(), nil, currentClaims(r).Subject, req.ObjectKey, req.OriginalName, size, s.requestClientLocation(r).IP, r.UserAgent(), "failed", resizeErr.Error())
			writeError(w, http.StatusBadGateway, imageProcessErrorMessage(resizeErr))
			return preparedOSSUpload{}, false
		}
		if resized {
			req.ObjectKey = resizedObject.ObjectKey
			contentType = "image/png"
			size = resizedObject.SizeBytes
			converted = true
			imageProcessLog = "render-resized-long-edge-to-1024"
		}
	}
	if shouldPersistMarkdownImageAsWebP(req.OriginalName, contentType, req.Source, req.Category) {
		if err = s.planOSSByteBindingStoredKey(byteBinding, persistedWebPObjectKey(req.ObjectKey)); err != nil {
			writeOSSByteBindingMutationError(w, err, "暂时无法确认上传，请重试")
			return preparedOSSUpload{}, false
		}
		convertedObject, conversionErr := s.persistImageAsWebP(r.Context(), client, cfg, req.ObjectKey, req.OriginalName)
		if conversionErr != nil {
			s.deleteOSSObjectIfUnregistered(r.Context(), cfg, req.ObjectKey, "markdown-webp-conversion-failed")
			s.insertOSSUploadLog(r.Context(), nil, currentClaims(r).Subject, req.ObjectKey, req.OriginalName, size, s.requestClientLocation(r).IP, r.UserAgent(), "failed", conversionErr.Error())
			writeError(w, http.StatusBadGateway, imageProcessErrorMessage(conversionErr))
			return preparedOSSUpload{}, false
		}
		req.ObjectKey = convertedObject.ObjectKey
		req.OriginalName = convertedObject.OriginalName
		contentType = "image/webp"
		size = convertedObject.SizeBytes
		converted = true
		imageProcessLog = "persisted-as-webp"
	}
	scanStatus := "pending"
	storedSHA256 := req.SHA256
	if requiresSynchronousCatalogImageValidation(req.Source) || article {
		data := byteBinding.raster
		if converted {
			data, err = readOSSUploadedRaster(r.Context(), client, cfg, req.ObjectKey, size, "")
			if err != nil {
				writeOSSVerificationError(w, err)
				return preparedOSSUpload{}, false
			}
			storedSHA256 = sha256Hex(data)
			byteBinding.pngAnimated = nil
		}
		if kind := webTextureKind(req.Source); kind != "" {
			// Only sealed, digest-verified static PNGs accepted by the launcher
			// sanitizer may become trusted through the web texture upload path.
			release, ok := acquireMinecraftTextureProcessing(r.Context())
			if !ok {
				writeAPIError(w, 429, "TEXTURE_BUSY", "texture processing service is busy", 1, nil)
				return preparedOSSUpload{}, false
			}
			if normalizeRasterContentType(contentType) != "image/png" || converted || validateStaticPNG(data) != nil {
				err = errors.New("expected a static PNG")
			} else {
				_, err = sanitizeMinecraftTexture(bytes.NewReader(data), kind, maxMinecraftTextureUploadBytes)
				contentType = "image/png"
			}
			release()
		} else {
			contentType, err = validateRasterImageBytes(data, contentType)
		}
		if err == nil {
			err = validateModResourceImageSpec(data, contentType, req.Source)
		}
		if err != nil {
			s.insertOSSUploadLog(r.Context(), nil, currentClaims(r).Subject, req.ObjectKey, req.OriginalName, size, s.requestClientLocation(r).IP, r.UserAgent(), "failed", err.Error())
			writeAPIError(w, 422, "OSS_RASTER_INVALID", "resource image content is invalid", 0, nil)
			return preparedOSSUpload{}, false
		}
		if contentType == "image/png" {
			static := false
			byteBinding.pngAnimated = &static
		}
		if !article {
			scanStatus = "clean"
		}
	}
	if err = s.planOSSByteBindingStoredKey(byteBinding, req.ObjectKey); err != nil {
		writeOSSByteBindingMutationError(w, err, "暂时无法确认上传，请重试")
		return preparedOSSUpload{}, false
	}
	if converted && scanStatus != "clean" && !article {
		storedSHA256, err = hashOSSObjectBytes(r.Context(), client, cfg, req.ObjectKey, size, &byteBinding.pngAnimated)
		if err != nil {
			writeOSSVerificationError(w, err)
			return preparedOSSUpload{}, false
		}
	}

	// All remote reads/conversion/hash verification have completed. Signing is
	// also done before acquiring quota/object locks or a registration connection.
	access, accessErr := s.ossReceiptAccess(r.Context(), cfg, req.ObjectKey, scanStatus, req.Source)
	if accessErr != nil {
		writeError(w, http.StatusBadGateway, "failed to generate OSS access URL")
		return preparedOSSUpload{}, false
	}
	return preparedOSSUpload{file: req, size: size, contentType: contentType, scanStatus: scanStatus, storedSHA256: storedSHA256, imageProcessLog: imageProcessLog, converted: converted, access: access}, true
}

// All adoption, accounting, associations and the request's activity succeed
// together. Only an acknowledged commit disarms candidate compensation.
func (s *Server) adoptPreparedUpload(w http.ResponseWriter, r *http.Request, cfg ossConfigPayload, issued ossCompleteUploadRequest, stored preparedOSSUpload, byteBinding *ossUploadByteBinding, quotaLimits ossUserQuotaLimits) (adopted bool) {
	req, access := stored.file, stored.access
	scope, isReportEvidence := issued.scope, issued.scope == ossReportEvidenceScope
	uploadObjectKey, sourceOriginalName, sourceSize, sourceObjectKey := issued.ObjectKey, issued.OriginalName, issued.SizeBytes, byteBinding.SourceKey
	converted, size, contentType, storedSHA256, scanStatus, imageProcessLog := stored.converted, stored.size, stored.contentType, stored.storedSHA256, stored.scanStatus, stored.imageProcessLog
	registrationTx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "开始 OSS 文件登记失败")
		return
	}
	defer registrationTx.Rollback(r.Context())
	if err = s.lockOSSSettingsRevision(r.Context(), registrationTx, cfg); err != nil {
		writeAPIError(w, 503, "FILE_LOCATION_UNAVAILABLE", "存储配置已更改，请重试", 15, nil)
		return
	}
	if _, err = registrationTx.Exec(r.Context(), `select pg_advisory_xact_lock(hashtextextended('oss-completion:'||$1,0))`, cfg.Bucket+":"+cfg.Endpoint+":"+uploadObjectKey); err != nil {
		writeError(w, http.StatusInternalServerError, "锁定 OSS 文件登记失败")
		return
	}
	committed, committedErr := completedOSSByteBindingForUploadTx(r.Context(), registrationTx, cfg, uploadObjectKey, currentClaims(r).Subject, req, sourceSize)
	if committedErr != nil {
		writeOSSByteBindingMutationError(w, committedErr, "cannot inspect completed OSS upload identity")
		return
	}
	if committed {
		_ = registrationTx.Rollback(r.Context())
		replay := req
		replay.ObjectKey, replay.OriginalName = uploadObjectKey, sourceOriginalName
		s.writeCompletedOSSByteBindingReplay(w, r, cfg, replay, isReportEvidence, scope)
		return
	}
	if err = verifyUploadIntent(r.Context(), registrationTx, cfg, issued, currentClaims(r).Subject, true); err != nil {
		writeOSSByteBindingMutationError(w, err, "cannot recheck OSS upload ticket")
		return
	}
	var draftOK bool
	if err = registrationTx.QueryRow(r.Context(), `select draft_public_id='' or exists(select from blueprints where public_id=draft_public_id and owner_id=$2 and original_object_key=$1 and status='uploading' for update) from oss_upload_intents where object_key=$1`, uploadObjectKey, currentClaims(r).Subject).Scan(&draftOK); err != nil || !draftOK {
		writeError(w, 409, "upload draft no longer available")
		return
	}
	if _, err = registrationTx.Exec(r.Context(), `update oss_upload_intents set state='adopted' where object_key=$1`, uploadObjectKey); err != nil {
		writeError(w, 500, "cannot adopt upload ticket")
		return
	}
	if err = lockOSSByteBindingTx(r.Context(), registrationTx, byteBinding); err != nil {
		writeOSSByteBindingMutationError(w, err, "cannot commit OSS upload byte binding")
		return
	}
	var wasRegistered, wasCompleted bool
	if err = registrationTx.QueryRow(r.Context(), `select exists(select 1 from oss_files where object_key=$1),exists(select 1 from oss_files where object_key=$1 and source_hash_verified)`, req.ObjectKey).Scan(&wasRegistered, &wasCompleted); err != nil {
		writeError(w, http.StatusInternalServerError, "读取 OSS 文件登记状态失败")
		return
	}
	if err = s.lockOSSCompletionAssociationsTx(r.Context(), registrationTx, currentClaims(r).Subject, uploadObjectKey, req.Source, wasRegistered); err != nil {
		writeError(w, http.StatusInternalServerError, "锁定上传关联对象失败")
		return
	}
	quotaLimits, err = currentUploadLimits(r, registrationTx, scope, req.Category, sourceSize)
	if err != nil {
		var q *ossUserQuotaError
		if errors.As(err, &q) {
			writeOSSUserQuotaError(w, err)
		} else {
			writeCurrentWriteActorFailure(w, err)
		}
		return
	}
	if usesUserUploadQuota(scope) {
		if wasRegistered {
			// An already registered row is already included in quota buckets.
			// Release only its reservation; never validate it as another file.
			_, err = lockOSSUserQuotaTx(r.Context(), registrationTx, currentClaims(r).Subject)
			if err == nil {
				_, err = releaseOSSUserQuotaReservationTx(r.Context(), registrationTx, currentClaims(r).Subject, uploadObjectKey)
			}
		} else {
			err = settleUserOSSUploadQuotaTx(r.Context(), registrationTx, currentClaims(r).Subject, uploadObjectKey, sourceSize, size, quotaLimits)
		}
		if err != nil {
			// Cleanup owns a separate transaction; release this connection first.
			_ = registrationTx.Rollback(r.Context())
			s.deleteOSSObjectIfUnregistered(r.Context(), cfg, req.ObjectKey, "user-quota-settlement-failed")
			if converted {
				s.deleteOSSObjectIfUnregistered(r.Context(), cfg, sourceObjectKey, "converted-source-settlement-failed")
			}
			writeOSSUserQuotaError(w, err)
			return
		}
	}
	var fileID int64
	var filePublicID string

	err = registrationTx.QueryRow(
		r.Context(),
		`insert into oss_files (bucket, endpoint, region, object_key, category, source, original_name, source_original_name, content_type, size_bytes, source_size_bytes, sha256, uploader_id, status, scan_status, source_hash_verified, stored_sha256,png_animated,png_checked_digest,api_endpoint,use_cname,raster_digest,quota_owner,admitted_at,candidate_after)
		 values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, 'active', $14, true, $15,$16,case when $16::boolean is not null then $15 end,$17,$18,case when $19 then $15 else '' end,case when $20 then $13::bigint end,clock_timestamp(),case when $21 then now()+interval '7 days' end)
		 on conflict (object_key) do update set source_hash_verified=true,stored_sha256=excluded.stored_sha256,png_animated=excluded.png_animated,png_checked_digest=excluded.png_checked_digest
        where oss_files.uploader_id=excluded.uploader_id and oss_files.status='active'
        and oss_files.bucket=excluded.bucket and oss_files.endpoint=excluded.endpoint
        and oss_files.sha256=excluded.sha256 and oss_files.source_size_bytes=excluded.source_size_bytes
        and oss_files.category=excluded.category and oss_files.source=excluded.source
		 returning id,public_id`,
		cfg.Bucket,
		cfg.displayEndpoint(),
		cfg.Region,
		req.ObjectKey,
		req.Category,
		req.Source,
		req.OriginalName,
		sourceOriginalName,
		contentType,
		size,
		sourceSize,
		req.SHA256,
		currentClaims(r).Subject,
		scanStatus,
		storedSHA256, byteBinding.pngAnimated, cfg.Endpoint, cfg.UseCName || isCustomOSSEndpoint(cfg.Endpoint),
		scope == "user" && (scanStatus == "clean" && requiresSynchronousCatalogImageValidation(req.Source) || articleRaster(issued.Source, issued.ContentType)),
		usesUserUploadQuota(scope), isExpiringUpload(scope, req.Category, req.Source),
	).Scan(&fileID, &filePublicID)
	if errors.Is(err, pgx.ErrNoRows) {
		_ = registrationTx.Rollback(r.Context())
		s.writeCompletedOSSByteBindingReplay(w, r, cfg, issued, isReportEvidence, scope)
		return
	}
	if err != nil {
		// Cleanup opens its own transaction; never wait while owning this one.
		_ = registrationTx.Rollback(r.Context())
		if converted {
			s.deleteOSSObjectIfUnregistered(r.Context(), cfg, req.ObjectKey, "converted-file-registration-failed")
			s.deleteOSSObjectIfUnregistered(r.Context(), cfg, sourceObjectKey, "converted-source-registration-failed")
		}
		writeError(w, http.StatusInternalServerError, "保存 OSS 文件记录失败")
		return
	}
	var reportEvidenceID string
	if isReportEvidence {
		if err = registrationTx.QueryRow(r.Context(), `insert into report_evidence(uploader_id,object_key,original_name,content_type,byte_size,sha256,scan_status)
			values($1,$2,$3,$4,$5,$6,$7) returning public_id`, currentClaims(r).Subject, req.ObjectKey, sourceOriginalName,
			contentType, sourceSize, req.SHA256, scanStatus).Scan(&reportEvidenceID); err != nil {
			_ = registrationTx.Rollback(r.Context())
			writeError(w, http.StatusInternalServerError, "登记举报附件失败")
			return
		}
	}
	if antiAbuseModerationRequired(r) && isBlueprintExtension(filepath.Ext(sourceOriginalName)) {
		if _, err = registrationTx.Exec(r.Context(), `update blueprints set forced_review_reason='anti_abuse:upload.complete' where owner_id=$1 and original_object_key=$2 and status='uploading' and forced_review_reason=''`, currentClaims(r).Subject, uploadObjectKey); err != nil {
			writeError(w, 503, "failed to persist upload review")
			return false
		}
	}
	blueprint, blueprintErr := s.completeBlueprintUploadTx(r.Context(), registrationTx, fileID, currentClaims(r).Subject, req.ObjectKey, sourceOriginalName, contentType, size, req.SHA256, uploadObjectKey)
	if blueprint == nil && blueprintErr == nil && scope == "user" && isBlueprintExtension(filepath.Ext(sourceOriginalName)) {
		writeError(w, 409, "blueprint draft expired")
		return
	}
	if blueprintErr != nil {
		writeBlueprintUploadAssociationError(w, blueprintErr, "failed to register blueprint processing task")
		return
	}
	coverPublicID, isCover := blueprintCoverPublicID(req.Source)
	if isCover {
		if err = s.bindOSSBlueprintCoverTx(r.Context(), registrationTx, coverPublicID, fileID, currentClaims(r).Subject); err != nil {
			writeError(w, http.StatusInternalServerError, "登记蓝图封面失败")
			return
		}
	}
	if wasRegistered {
		skipRequestActivity(r)
	} else if err = enqueueRequestActivityTx(r, registrationTx); err != nil {
		// Retain the uploaded source for retry. No file, quota, projection,
		// processing job or intent may commit when activity persistence fails.
		writeError(w, http.StatusInternalServerError, "failed to persist upload activity")
		return
	}
	if err = commitOSSByteBindingTx(r.Context(), registrationTx, byteBinding, fileID, req.SHA256, sourceSize, storedSHA256, size); err != nil {
		writeOSSByteBindingMutationError(w, err, "cannot commit OSS upload byte binding")
		return
	}
	if err = registrationTx.Commit(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, "提交 OSS 文件登记失败")
		return
	}

	adopted = true
	logMessage := "direct-to-oss"
	if converted {
		logMessage = "direct-to-oss; " + imageProcessLog
		// The verified private source belongs to the committed byte receipt.
		// Keep it until the owning file is deleted, including future re-verification.
	}
	s.insertOSSUploadLog(r.Context(), &fileID, currentClaims(r).Subject, req.ObjectKey, sourceOriginalName, sourceSize, s.requestClientLocation(r).IP, r.UserAgent(), "success", logMessage)
	scanMessage := "等待接入文件查杀引擎"
	if scanStatus == "clean" {
		scanMessage = "上传时已完成同步图片字节校验"
	}
	s.recordOSSScanLog(r.Context(), fileID, req.ObjectKey, scanStatus, scanMessage)
	response := map[string]any{
		"id":                 filePublicID,
		"bucket":             cfg.Bucket,
		"objectKey":          req.ObjectKey,
		"category":           req.Category,
		"source":             req.Source,
		"originalName":       req.OriginalName,
		"sourceOriginalName": sourceOriginalName,
		"contentType":        contentType,
		"sizeBytes":          size,
		"sourceSizeBytes":    sourceSize,
		"converted":          converted,
		"sha256":             req.SHA256,
		"sourceSha256":       req.SHA256, "storedSha256": storedSHA256,
		"scanStatus": scanStatus,
		"url":        access.URL,
		"accessUrl":  access.URL,
		"storageUrl": ossStoredObjectURL(cfg, req.ObjectKey),
	}
	if access.URL == "" {
		delete(response, "url")
		delete(response, "accessUrl")
		delete(response, "storageUrl")
	}
	if reportEvidenceID != "" {
		response["id"] = reportEvidenceID
		response["evidenceId"] = reportEvidenceID
	}
	if blueprint != nil {
		response["blueprint"] = blueprint
		response["blueprintId"] = blueprint["id"]
	}
	if isCover {
		if err = s.attachCompletedOSSUploadAssociations(r.Context(), response, fileID, currentClaims(r).Subject, req.Source); err != nil {
			writeError(w, 503, "cannot verify cover")
			return
		}
	}

	if wasCompleted || (isReportEvidence && wasRegistered) {
		response["idempotent"] = true
		writeJSON(w, http.StatusOK, response)
		return
	}
	writeJSON(w, http.StatusCreated, response)
	return true
}

func reportEvidenceExtensionAllowed(extension string) bool {
	return stringSet(".png", ".jpg", ".jpeg", ".webp", ".gif", ".txt", ".log", ".pdf", ".zip")[strings.ToLower(extension)]
}

func validateReportEvidenceObject(ctx context.Context, client *aliyunoss.Client, cfg ossConfigPayload, objectKey, originalName, contentType string, expectedSize int64) error {
	result, err := client.GetObject(ctx, &aliyunoss.GetObjectRequest{Bucket: aliyunoss.Ptr(cfg.Bucket), Key: aliyunoss.Ptr(objectKey)})
	if err != nil {
		return fmt.Errorf("%w: %w", errOSSReadFailed, err)
	}
	defer result.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(result.Body, maxReportEvidenceBytes+1))
	if err != nil || int64(len(raw)) < expectedSize {
		return errOSSReadFailed
	}
	if int64(len(raw)) > maxReportEvidenceBytes || expectedSize > 0 && int64(len(raw)) != expectedSize {
		return errors.New("举报附件大小不正确")
	}
	extension := strings.ToLower(filepath.Ext(filepath.Base(originalName)))
	expected := evidenceMIME(originalName)
	declared := strings.ToLower(strings.TrimSpace(strings.SplitN(contentType, ";", 2)[0]))
	if declared != "" && declared != "application/octet-stream" && declared != expected && !(expected == "application/zip" && declared == "application/x-zip-compressed") {
		return errors.New("举报附件 MIME 类型不匹配")
	}
	switch extension {
	case ".png", ".jpg", ".jpeg", ".gif", ".webp":
		_, err = validateRasterImageBytes(raw, expected)
		return err
	case ".pdf":
		trimmed := bytes.TrimSpace(raw)
		pos := bytes.LastIndex(trimmed, []byte("startxref"))
		if len(trimmed) < 20 || !bytes.HasPrefix(trimmed, []byte("%PDF-")) || !bytes.HasSuffix(trimmed, []byte("%%EOF")) || pos < 8 {
			return errors.New("无效的 PDF 文档")
		}
		offset, e := strconv.Atoi(strings.TrimSpace(string(trimmed[pos+9 : len(trimmed)-5])))
		if e != nil || offset < 8 || offset >= pos || (!bytes.HasPrefix(trimmed[offset:], []byte("xref")) && !bytes.Contains(trimmed[offset:pos], []byte("/XRef"))) {
			return errors.New("无效的 PDF 索引")
		}
	case ".txt", ".log":
		if !utf8.Valid(raw) || bytes.IndexFunc(raw, func(r rune) bool { return r < 32 && r != '\r' && r != '\n' && r != '\t' }) >= 0 {
			return errors.New("无效的 UTF-8 文本")
		}
	case ".zip":
		return validateReportEvidenceZIPContext(ctx, raw)
	default:
		return errors.New("举报附件类型不支持")
	}
	return nil
}
func evidenceMIME(name string) string {
	return map[string]string{".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".webp": "image/webp", ".gif": "image/gif", ".pdf": "application/pdf", ".txt": "text/plain", ".log": "text/plain", ".zip": "application/zip"}[strings.ToLower(filepath.Ext(name))]
}

func validateReportEvidenceZIP(raw []byte) error {
	return validateReportEvidenceZIPContext(context.Background(), raw)
}
func validateReportEvidenceZIPContext(parent context.Context, raw []byte) error {
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	archive, err := boundedZIP(ctx, bytes.NewReader(raw), int64(len(raw)), 100)
	if err != nil || len(archive.File) == 0 || len(archive.File) > 100 {
		return errors.New("ZIP 无效或文件数量过多")
	}
	if err = checkArchiveExpansion(archive.File); err != nil {
		return err
	}
	var total uint64
	seen := map[string]bool{}
	for _, file := range archive.File {
		clean, safePath := portableArchiveEntryName(file.Name, 16)
		unsafeMode := file.Mode() & (os.ModeSymlink | os.ModeDevice | os.ModeCharDevice | os.ModeNamedPipe | os.ModeSocket)
		if !safePath || unsafeMode != 0 || file.Flags&0x1 != 0 {
			return errors.New("ZIP 包含不安全路径、特殊文件或加密内容")
		}
		key := portableArchiveKey(clean)
		if seen[key] || strings.EqualFold(filepath.Ext(clean), ".zip") {
			return errors.New("ZIP 包含重复文件名或嵌套压缩包")
		}
		seen[key] = true
		if file.FileInfo().IsDir() {
			continue
		}
		size, compressed := file.UncompressedSize64, file.CompressedSize64
		if size > uint64(maxReportEvidenceBytes) || total+size > 100<<20 || compressed > uint64(len(raw)) || size > 100*compressed {
			return errors.New("ZIP 解压大小或压缩比超过安全限制")
		}
		rc, err := file.Open()
		if err != nil {
			return err
		}
		count, err := checkEvidenceEntry(ctx, rc, int64(size))
		closeErr := rc.Close()
		if err != nil || closeErr != nil || uint64(count) != size {
			return errors.New("ZIP 条目损坏、超时或包含嵌套归档")
		}
		total += uint64(count)
	}
	return nil
}

func persistedWebPObjectKey(sourceObjectKey string) string {
	destinationObjectKey := strings.TrimSuffix(sourceObjectKey, filepath.Ext(sourceObjectKey)) + ".webp"
	if destinationObjectKey == sourceObjectKey {
		destinationObjectKey += ".webp"
	}
	return destinationObjectKey
}

func persistedModResourceRenderObjectKey(sourceObjectKey string) string {
	extension := filepath.Ext(sourceObjectKey)
	destinationObjectKey := strings.TrimSuffix(sourceObjectKey, extension) + ".render-1024.png"
	if destinationObjectKey == sourceObjectKey {
		destinationObjectKey += ".render-1024.png"
	}
	return destinationObjectKey
}

func (s *Server) deleteOSSObjectIfUnregistered(ctx context.Context, cfg ossConfigPayload, objectKey, reason string) error {
	if strings.TrimSpace(objectKey) == "" {
		return nil
	}
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	if err := s.enqueueUnregisteredOSSObjectDeletion(cleanupCtx, cfg, objectKey, reason); err != nil {
		s.observeOSSWriteFailure("deletion_enqueue", objectKey, err)
		return err
	}
	return nil
}

func imageProcessErrorMessage(err error) string {
	var serviceError *aliyunoss.ServiceError
	if errors.As(err, &serviceError) {
		switch serviceError.Code {
		case "AccessDenied":
			return "OSS 图片处理失败，请确认 AccessKey 具有 oss:PostProcessTask 和 oss:PutObject 权限"
		case "ImageDamage":
			return "OSS 无法解析源图片，文件可能损坏或格式不受支持"
		default:
			return "OSS 图片处理失败"
		}
	}
	return "OSS 图片处理失败"
}

// Stream rather than buffer ordinary files (up to the existing upload limit).
// The SHA column denotes original source bytes, even when image conversion
// stores different bytes. Metadata supplied during presigning is never proof.
func verifyOSSUploadedSourceBytes(ctx context.Context, client *aliyunoss.Client, cfg ossConfigPayload, objectKey string, expectedSize int64, expectedHash string, animation ...**bool) error {
	if normalizeSHA256(expectedHash) == "" {
		return errors.New("invalid source hash")
	}
	actual, err := hashOSSObjectBytes(ctx, client, cfg, objectKey, expectedSize, animation...)
	if err != nil {
		return err
	}
	if actual != expectedHash {
		return errOSSByteMismatch
	}
	return nil
}

func hashOSSObjectBytes(ctx context.Context, client *aliyunoss.Client, cfg ossConfigPayload, objectKey string, expectedSize int64, animation ...**bool) (string, error) {
	if expectedSize <= 0 || expectedSize > maxOSSUploadBytes {
		return "", errors.New("invalid byte size")
	}
	var observed int64
	var err error
	defer func() { recordOSSRead(ctx, expectedSize, observed, err != nil || observed != expectedSize) }()
	result, err := client.GetObject(ctx, &aliyunoss.GetObjectRequest{Bucket: aliyunoss.Ptr(cfg.Bucket), Key: aliyunoss.Ptr(objectKey)})
	if err != nil {
		return "", fmt.Errorf("read source bytes: %w", err)
	}
	defer result.Body.Close()
	digest := sha256.New()
	source := &io.LimitedReader{R: result.Body, N: expectedSize + 1}
	// Examine only bytes passing through the stored-object digest. Do not
	// issue another GET or trust upload metadata for the animation flag.
	if len(animation) > 0 {
		*animation[0] = nil
		animated, probeErr := readAPNGAnimationControl(io.LimitReader(io.TeeReader(source, digest), 1<<20))
		if probeErr == nil {
			*animation[0] = &animated
		}
	}
	_, err = io.Copy(digest, source)
	size := expectedSize + 1 - source.N
	observed = size
	if err != nil {
		return "", err
	}
	if size < expectedSize {
		return "", io.ErrUnexpectedEOF
	}
	if size != expectedSize {
		return "", errOSSByteMismatch
	}
	return hex.EncodeToString(digest.Sum(nil)), nil
}

func (s *Server) prepareUploadHead(w http.ResponseWriter, r *http.Request, client *aliyunoss.Client, cfg ossConfigPayload, req ossCompleteUploadRequest) (*aliyunoss.HeadObjectResult, bool) {
	var err error
	var head *aliyunoss.HeadObjectResult
	if req.MultipartUploadID != "" {
		if req.MultipartAction != "" && req.MultipartAction != "complete" {
			writeError(w, http.StatusBadRequest, "OSS 分片上传操作不合法")
			return nil, false
		}
		settlement, settlementErr := s.beginOSSMultipartSettlement(r.Context(), currentClaims(r).Subject, cfg, req, "complete")
		if writeOSSMultipartSettlementError(w, settlementErr) {
			return nil, false
		}
		var completeErr error
		if !settlement.Already {
			completeErr = completeOSSMultipartUpload(r.Context(), client, cfg, req.ObjectKey, req.MultipartUploadID, req.SizeBytes, func() error {
				tag, e := s.db.Exec(r.Context(), lockedMultipartLeaseSQL+`update oss_multipart_sessions set merge_uncertain=true where id=(select id from locked_session where lease_expires_at>clock_timestamp()) and status='completing' and locked_by=$2`, settlement.ID, settlement.Token)
				if e != nil {
					return e
				}
				if tag.RowsAffected() != 1 {
					return errOSSMultipartSessionLeaseLost
				}
				return nil
			})
			if completeErr == nil {
				head, completeErr = verifyCompletedOSSMultipartObject(
					r.Context(), client, cfg, req.ObjectKey, req.SizeBytes, req.SHA256,
				)
			}
		}
		if settlementErr = s.finishOSSMultipartSettlement(r.Context(), settlement, "complete", completeErr); settlementErr != nil {
			writeError(w, http.StatusInternalServerError, "保存 OSS 分片完成状态失败")
			return nil, false
		}
		if completeErr != nil {
			writeError(w, http.StatusBadGateway, "合并 OSS 分片失败")
			return nil, false
		}
	}
	if head == nil {
		head, err = client.HeadObject(
			r.Context(),
			&aliyunoss.HeadObjectRequest{
				Bucket: aliyunoss.Ptr(cfg.Bucket),
				Key:    aliyunoss.Ptr(req.ObjectKey),
			},
		)
		if err != nil {
			s.insertOSSUploadLog(r.Context(), nil, currentClaims(r).Subject, req.ObjectKey, req.OriginalName, req.SizeBytes, s.requestClientLocation(r).IP, r.UserAgent(), "failed", "upload HEAD failed")
			writeUploadHeadFailure(w, err, req.MultipartUploadID != "")
			return nil, false
		}
	}
	if head.ContentLength <= 0 || head.ContentLength > maxOSSUploadBytes || head.ContentLength > req.SizeBytes {
		// The issued deadline and cleanup worker still fence outstanding PUTs.
		if _, e := s.db.Exec(r.Context(), `update oss_upload_intents set state='quarantined' where object_key=$1 and owner_id=$2 and state='issued'`, req.ObjectKey, currentClaims(r).Subject); e != nil {
			writeError(w, 503, "cannot quarantine invalid upload")
			return nil, false
		}
		writeOSSVerificationError(w, errOSSByteMismatch)
		return nil, false
	}
	if req.SizeBytes > 0 && head.ContentLength != req.SizeBytes {
		writeError(w, http.StatusBadRequest, "OSS 文件大小与上传记录不一致")
		return nil, false
	}
	if metadataHash := normalizeSHA256(metadataValue(head.Metadata, "sha256")); metadataHash == "" || metadataHash != req.SHA256 {
		writeError(w, http.StatusBadRequest, "OSS 文件哈希与上传记录不一致")
		return nil, false
	}
	// The adopted copy is independently streamed and verified under the preparation lease.
	return head, true
}

var errOSSReadFailed = errors.New("read OSS object")
var errOSSByteMismatch = errors.New("OSS bytes do not match")

func (s *Server) normalizeUploadCompletion(w http.ResponseWriter, r *http.Request, cfg ossConfigPayload, scope string) (ossCompleteUploadRequest, bool) {
	var err error
	var req ossCompleteUploadRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "请求格式不正确")
		return req, false
	}
	req.ObjectKey = strings.TrimSpace(req.ObjectKey)
	req.OriginalName = strings.TrimSpace(req.OriginalName)
	req.ContentType = strings.TrimSpace(req.ContentType)
	req.SHA256 = normalizeSHA256(req.SHA256)
	req.MultipartUploadID = strings.TrimSpace(req.MultipartUploadID)
	req.MultipartAction = strings.ToLower(strings.TrimSpace(req.MultipartAction))
	rawCategory := strings.TrimSpace(req.Category)
	req.Category = normalizeObjectSegment(rawCategory)
	req.Source = strings.TrimSpace(req.Source)
	if reservedLogoSource(req.Source) {
		writeAPIError(w, 400, "OSS_RESERVED_SOURCE", "reserved upload source", 0, nil)
		return req, false
	}
	modExportUniqueID := strings.TrimPrefix(scope, ossModExportScopePrefix)
	isModExport := modExportUniqueID != scope && modExportUniqueID != ""
	modCatalogUniqueID := strings.TrimPrefix(scope, ossModCatalogScopePrefix)
	isModCatalog := modCatalogUniqueID != scope && modCatalogUniqueID != ""
	projectDownloadType, projectDownloadID, isProjectDownload := parseOSSProjectDownloadScope(scope)
	isReportEvidence := scope == ossReportEvidenceScope
	if isModExport {
		req.Source = "mcmods_exporter"
	} else if isModCatalog {
		req.Source = normalizeEmbeddedIconImportSource(req.Source)
		if req.Source == "" {
			writeError(w, http.StatusBadRequest, "unsupported catalog importer")
			return req, false
		}
	} else if isProjectDownload {
		req.Source = "project_download"
	} else if isReportEvidence {
		req.Source = "report_evidence"
	}
	if err = s.canonicalOSSCompletedUploadAlias(r.Context(), cfg, currentClaims(r).Subject, &req); err != nil {
		if errors.Is(err, errOSSSealedReplayIdentity) {
			writeError(w, http.StatusBadRequest, "上传记录无效")
		} else {
			writeError(w, http.StatusInternalServerError, "读取上传记录失败")
		}
		return req, false
	}
	if req.ObjectKey == "" || !isAllowedObjectKey(req.ObjectKey, cfg.Prefix) {
		writeError(w, http.StatusBadRequest, "OSS ObjectKey 不合法")
		return req, false
	}
	if req.SHA256 == "" {
		writeError(w, http.StatusBadRequest, "缺少文件 SHA-256 哈希")
		return req, false
	}
	if req.OriginalName == "" {
		req.OriginalName = path.Base(req.ObjectKey)
	}
	ext := strings.ToLower(filepath.Ext(req.OriginalName))
	if isReportEvidence && (req.SizeBytes > maxReportEvidenceBytes || !reportEvidenceExtensionAllowed(ext)) {
		writeError(w, http.StatusBadRequest, "举报附件类型不支持或超过 25MB")
		return req, false
	}
	if (isModCatalog && req.SizeBytes > embeddedIconImportMaxBytes) || (isModExport && ext != ".zip") || (isModCatalog && ext != embeddedIconExtension(req.Source)) || (isProjectDownload && !projectFileExtensionAllowed(projectDownloadType, ext)) || (!isReportEvidence && !isModExport && !isModCatalog && !isProjectDownload && !allowedUploadExtension(ext, cfg.AllowedExtensions)) {
		writeError(w, http.StatusBadRequest, "当前文件类型不允许上传")
		return req, false
	}
	if req.Category == "" {
		req.Category = "misc"
	}
	businessKey := ossBusinessKey(cfg, req.ObjectKey)
	if scope == "user" {
		blueprintPrefix := path.Join(ossRoot(cfg.Prefix), ossProjectDirectory, normalizeOSSProjectKind("blueprint"))
		isBlueprintObject := false
		if isAllowedObjectKey(businessKey, blueprintPrefix) {
			owned, lookupErr := s.userOwnsBlueprintObject(r.Context(), currentClaims(r).Subject, req.ObjectKey, cfg)
			if lookupErr != nil {
				writeAPIError(w, 503, "BLUEPRINT_LOOKUP_RETRY", "blueprint ownership unavailable", 1, nil)
				return req, false
			}
			isBlueprintObject = owned
		}
		// A successful cancellation removes its pending blueprint. The immutable
		// uploader-bound session still authorizes an idempotent abort response.
		if !isBlueprintObject && isAllowedObjectKey(businessKey, blueprintPrefix) && req.MultipartAction == "abort" && req.MultipartUploadID != "" {
			isBlueprintObject, err = s.ownsMultipartBlueprintAbort(r.Context(), currentClaims(r).Subject, cfg, req)
			if err != nil {
				writeError(w, http.StatusInternalServerError, "读取 OSS 分片取消权限失败")
				return req, false
			}
		}
		expectedCategory := ""
		if !isBlueprintObject {
			expectedCategory, err = s.resolveUserOSSUploadCategory(r, rawCategory, req.Source)
			if err != nil {
				writeUploadCategoryError(w, err)
				return req, false
			}
		}
		if !isBlueprintObject && !isAllowedObjectKey(businessKey, ossObjectPrefix(cfg.Prefix, expectedCategory)) {
			writeError(w, http.StatusBadRequest, "OSS ObjectKey 不属于用户文件目录")
			return req, false
		}
		req.Category = ossCategoryFromObjectKey(businessKey, cfg.Prefix)
	} else if isModExport {
		exportCategory, uploaderCategory := ossModExportUploadCategories(modExportUniqueID, currentClaims(r).Subject)
		exportPrefix := ossObjectPrefix(cfg.Prefix, uploaderCategory)
		if !isAllowedObjectKey(businessKey, exportPrefix) {
			writeError(w, http.StatusBadRequest, "OSS ObjectKey 不属于模组导入临时目录")
			return req, false
		}
		req.Category = exportCategory
	} else if isModCatalog {
		catalogCategory := ossModImportCategory(modCatalogUniqueID, req.Source, "catalog")
		catalogPrefix := ossObjectPrefix(cfg.Prefix, catalogCategory)
		if !isAllowedObjectKey(businessKey, catalogPrefix) {
			writeError(w, http.StatusBadRequest, "OSS ObjectKey does not belong to this mod catalog import directory")
			return req, false
		}
		req.Category = catalogCategory
	} else if isProjectDownload {
		downloadCategory := ossProjectReleaseCategory(projectDownloadType, projectDownloadID)
		downloadPrefix := ossObjectPrefix(cfg.Prefix, ossOwnerObjectCategory(downloadCategory, currentClaims(r).Subject))
		if !isAllowedObjectKey(businessKey, downloadPrefix) {
			writeError(w, http.StatusBadRequest, "OSS ObjectKey does not belong to this project download directory")
			return req, false
		}
		req.Category = downloadCategory
	} else if isReportEvidence {
		evidenceCategory := path.Join("moderation", "report-evidence", strconv.FormatInt(currentClaims(r).Subject, 10))
		evidencePrefix := ossObjectPrefix(cfg.Prefix, evidenceCategory)
		if !isAllowedObjectKey(businessKey, evidencePrefix) {
			writeError(w, http.StatusBadRequest, "OSS ObjectKey 不属于举报附件目录")
			return req, false
		}
		req.Category = evidenceCategory
	} else if strings.HasPrefix(businessKey, path.Join(ossRoot(cfg.Prefix), ossProjectDirectory)+"/") {
		if rawCategory == ossCategoryFromObjectKey(businessKey, cfg.Prefix) {
			req.Category = rawCategory
		}
		if rawCategory == ossProjectIntroCategory || req.Category == "project_intro" || req.Category == "projectintro" {
			req.Category = ossCategoryFromObjectKey(businessKey, cfg.Prefix)
		}
		if rawCategory == ossProjectDownloadCategory || req.Category == "project_download" || req.Category == "projectdownload" {
			req.Category = ossCategoryFromObjectKey(businessKey, cfg.Prefix)
		}
	}
	return req, true
}

func checkEvidenceEntry(ctx context.Context, r io.Reader, expected int64) (int64, error) {
	source := io.LimitReader(r, expected+1)
	buf := make([]byte, 32<<10)
	var count int64
	var prefix []byte
	for {
		if err := ctx.Err(); err != nil {
			return count, err
		}
		n, err := source.Read(buf)
		if len(prefix) < 512 {
			prefix = append(prefix, buf[:min(n, 512-len(prefix))]...)
		}
		count += int64(n)
		if err == io.EOF {
			break
		}
		if err != nil {
			return count, err
		}
	}
	for _, signature := range []string{"PK\x03\x04", "PK\x05\x06", "PK\x07\x08", "Rar!\x1a", "7z\xbc\xaf\x27\x1c", "\x1f\x8b", "BZh", "\xfd7zXZ\x00", "\x28\xb5\x2f\xfd"} {
		if bytes.HasPrefix(prefix, []byte(signature)) {
			return count, errors.New("nested archive")
		}
	}
	if len(prefix) >= 262 && string(prefix[257:262]) == "ustar" {
		return count, errors.New("nested TAR")
	}
	return count, nil
}

var errGalleryLookup = errors.New("gallery storage unavailable")

func galleryLookupFailure(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return pgx.ErrNoRows
	}
	return errGalleryLookup
}
func writeUploadCategoryError(w http.ResponseWriter, err error) {
	if errors.Is(err, errGalleryLookup) {
		writeAPIError(w, 503, "OSS_CATEGORY_RETRY", "gallery lookup unavailable", 1, nil)
		return
	}
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, 404, "project not found")
		return
	}
	writeError(w, 403, err.Error())
}
