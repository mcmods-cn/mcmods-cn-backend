package httpapi

import (
	"archive/zip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	_ "image/png"
	"net/http"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	aliyunoss "github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"mcmods-cn-backend/internal/config"
	"mcmods-cn-backend/internal/queue"
)

const (
	modExportImporterVersion  = "1.6.0"
	modExportTaskCode         = "mod_export_import"
	maxExportFileCount        = 200_000
	maxExportUncompressedSize = int64(8 << 30)
	maxExportSingleFileSize   = int64(512 << 20)
	maxExportJSONSize         = int64(128 << 20)
	maxExportWriteBatchRows   = 500
	maxExportBulkWriteRows    = 50_000
	maxExportWriteBatchBytes  = int64(32 << 20)
	maxExportReadBatchFiles   = 24
	maxExportReadBatchBytes   = int64(64 << 20)
	maxExportReadConcurrency  = 6
	maxExportPNGConcurrency   = 8
	maxExportTagCount         = 250_000
	maxExportTagMemberCount   = 2_000_000
)

type modExportManifest struct {
	SchemaVersion    string `json:"schema_version"`
	ExporterVersion  string `json:"exporter_version"`
	Status           string `json:"status"`
	MinecraftVersion string `json:"minecraft_version"`
	Loader           string `json:"loader"`
	PackageFormat    string `json:"package_format"`
	Configuration    struct {
		Namespaces    []string `json:"namespaces"`
		AllNamespaces bool     `json:"all_namespaces"`
		Languages     []string `json:"languages"`
		ImageSizes    []int    `json:"image_sizes"`
		Profile       string   `json:"profile"`
		Automatic     bool     `json:"automatic"`
		Modules       []string `json:"modules"`
	} `json:"configuration"`
	Stages []struct {
		ID     string         `json:"id"`
		Status string         `json:"status"`
		Counts map[string]int `json:"counts,omitempty"`
	} `json:"stages"`
	Errors     []json.RawMessage `json:"errors"`
	ErrorCount int               `json:"error_count"`
}

type modExportJobMessage struct {
	JobID string `json:"jobId"`
}

type createModExportJobRequest struct {
	OSSFileID                   string `json:"ossFileId"`
	TargetVersionPublicID       string `json:"targetVersionPublicId"`
	OverwriteExistingImportData bool   `json:"overwriteExistingImportData"`
}

type modExportJobResponse struct {
	Source                      string     `json:"source"`
	ReviewStatus                string     `json:"reviewStatus"`
	ConfirmationExpiresAt       *time.Time `json:"confirmationExpiresAt,omitempty"`
	Actions                     []string   `json:"actions"`
	stalled                     bool
	ID                          string           `json:"id"`
	ModSiteID                   string           `json:"modSiteId"`
	PackageID                   string           `json:"packageId"`
	TargetVersionPublicID       string           `json:"targetVersionPublicId"`
	OverwriteExistingImportData bool             `json:"overwriteExistingImportData"`
	Status                      string           `json:"status"`
	Progress                    int              `json:"progress"`
	CurrentStage                string           `json:"currentStage"`
	ErrorCode                   string           `json:"errorCode"`
	ErrorDetail                 map[string]any   `json:"errorDetail"`
	Deduplicated                bool             `json:"deduplicated"`
	ReviewRequired              bool             `json:"reviewRequired"`
	ConfiguredModIDs            []string         `json:"configuredModids"`
	DetectedModIDs              []modIDCandidate `json:"detectedModids"`
	PrimaryDetectedModID        string           `json:"primaryDetectedModid"`
	MODIDConfirmationRequired   bool             `json:"modidConfirmationRequired"`
	MODIDAnalysisHash           string           `json:"modidAnalysisHash,omitempty"`
	CreatedAt                   time.Time        `json:"createdAt"`
	UpdatedAt                   time.Time        `json:"updatedAt"`
}

type modExportWriteBatch struct {
	drain             func() error
	peakRows          int
	peakBytes         int64
	batch             *pgx.Batch
	catalogRows       []catalogResourceImportRow
	textAssets        []exportTextAssetWrite
	recipes           []recipeImportRecipeWrite
	recipeBindings    []recipeImportBindingWrite
	recipeCandidates  []recipeImportCandidateWrite
	onStage           func(string) error
	rows              int
	byteCount         int64
	flushCount        int
	recipeCount       int
	bindingCount      int
	candidateCount    int
	payloadBytes      int64
	queuedDuration    time.Duration
	catalogDuration   time.Duration
	textAssetDuration time.Duration
	recipeDuration    time.Duration
	bindingDuration   time.Duration
}

type modExportArchiveFile struct {
	Name string
	Data []byte
}

type preparedExportNormalizedFile struct {
	catalogRows    []catalogResourceImportRow
	tagRows        []exportTagRow
	tagMemberCount int
}

type modExportPNGMedia struct {
	HasAlpha   bool
	RevisionID string
	AssetPath  string
	ObjectKey  string
	Digest     string
	ByteLength int64
	Width      int
	Height     int
	Original   string
	FileID     int64
}

type modExportPNGUploadPool struct {
	cancel      context.CancelCauseFunc
	uploadGuard func(context.Context, string, func(context.Context) error) error
	ctx         context.Context
	client      *aliyunoss.Client
	bucket      string
	semaphore   chan struct{}
	waitGroup   sync.WaitGroup
	mu          sync.Mutex
	firstErr    error
}

type ModExportWorker struct {
	server *Server
	queue  *queue.Client
}

func NewModExportWorker(cfg config.Config, db *pgxpool.Pool, queueClient *queue.Client) *ModExportWorker {
	return &ModExportWorker{server: &Server{cfg: cfg, db: db, queue: queueClient}, queue: queueClient}
}

func (worker *ModExportWorker) Start() error { return worker.StartContext(context.Background()) }

func (worker *ModExportWorker) StartContext(ctx context.Context) error {
	return worker.start(ctx, 30*time.Second)
}

func (worker *ModExportWorker) start(ctx context.Context, interval time.Duration) error {
	if worker == nil || worker.server == nil || worker.queue == nil {
		return queue.ErrUnavailable
	}
	// The local dispatcher also needs the handler if recovery fails.
	err := worker.queue.SubscribeTask(modExportTaskCode, worker.handle)
	if errors.Is(err, queue.ErrUnavailable) || errors.Is(err, queue.ErrTaskDisabled) {
		err = nil
	}
	// SubscribeTask keeps the definition on transport failure. Recovery must
	// continue even while the broker is reconnecting.
	return errors.Join(err, startImportRecovery(ctx, worker.queue, modExportTaskCode, interval, worker.server.recoverStaleModExportJobs))
}

func (worker *ModExportWorker) handle(ctx context.Context, raw []byte) error {
	var message modExportJobMessage
	if err := json.Unmarshal(raw, &message); err != nil || message.JobID == "" {
		return errors.New("invalid mod export import message")
	}
	return modExportDeliveryResult(worker.server.importModExportJob(ctx, message.JobID))
}

func modExportDeliveryResult(err error) error {
	if errors.Is(err, errModExportLeaseLost) {
		return nil
	}
	return err
}

func (s *Server) createModExportUpload(w http.ResponseWriter, r *http.Request) {
	identity, ok := s.requireModEditor(w, r)
	if !ok {
		return
	}
	s.createOSSDirectUploadWithScope(w, r, ossModExportScopePrefix+identity.UniqueID)
}

type resumeModExportUploadRequest struct {
	ObjectKey         string `json:"objectKey"`
	OriginalName      string `json:"originalName"`
	ContentType       string `json:"contentType"`
	SizeBytes         int64  `json:"sizeBytes"`
	SHA256            string `json:"sha256"`
	MultipartUploadID string `json:"multipartUploadId"`
}

func (s *Server) resumeModExportUpload(w http.ResponseWriter, r *http.Request) {
	identity, ok := s.requireModEditor(w, r)
	if !ok {
		return
	}
	// Re-signing an existing key / listing its uploaded parts creates no new
	// upload ticket, file, session or job. Completion records the actual upload.
	skipRequestActivity(r)
	var request resumeModExportUploadRequest
	if decodeJSON(r, &request) != nil {
		writeError(w, http.StatusBadRequest, "Invalid upload task")
		return
	}
	request.ObjectKey = strings.TrimSpace(request.ObjectKey)
	request.OriginalName = strings.TrimSpace(request.OriginalName)
	request.ContentType = strings.TrimSpace(request.ContentType)
	request.SHA256 = normalizeSHA256(request.SHA256)
	request.MultipartUploadID = strings.TrimSpace(request.MultipartUploadID)
	expectedCategory, expectedObjectCategory := ossModExportUploadCategories(identity.UniqueID, currentClaims(r).Subject)
	client, cfg, err := s.ossClient(r.Context())
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	if isOSSSealedObjectKey(request.ObjectKey) || request.ObjectKey == "" ||
		!isAllowedObjectKey(ossBusinessKey(cfg, request.ObjectKey), ossObjectPrefix(cfg.Prefix, expectedObjectCategory)) ||
		request.OriginalName == "" ||
		strings.ToLower(filepath.Ext(request.OriginalName)) != ".zip" ||
		request.SizeBytes <= 0 || request.SizeBytes > maxOSSUploadBytes ||
		request.SHA256 == "" ||
		(request.MultipartUploadID != "" && !validOSSMultipartUploadID(request.MultipartUploadID)) {
		writeError(w, http.StatusBadRequest, "Invalid upload task")
		return
	}
	if request.ContentType == "" {
		request.ContentType = "application/zip"
	}
	declaration := ossCompleteUploadRequest{ObjectKey: request.ObjectKey, OriginalName: request.OriginalName, ContentType: request.ContentType, SizeBytes: request.SizeBytes, SHA256: request.SHA256, MultipartUploadID: request.MultipartUploadID, Category: expectedCategory, Source: "mcmods_exporter", scope: ossModExportScopePrefix + identity.UniqueID}
	expires := 60 * time.Minute
	if request.MultipartUploadID == "" {
		result, presignErr := client.Presign(
			r.Context(),
			&aliyunoss.PutObjectRequest{CacheControl: aliyunoss.Ptr("private, no-store"),
				Bucket:      aliyunoss.Ptr(cfg.Bucket),
				Key:         aliyunoss.Ptr(request.ObjectKey),
				ContentType: aliyunoss.Ptr(request.ContentType), ContentLength: aliyunoss.Ptr(request.SizeBytes),
				ForbidOverwrite: aliyunoss.Ptr("true"),
				Metadata:        map[string]string{"sha256": request.SHA256},
			},
			aliyunoss.PresignExpires(expires),
		)
		if presignErr != nil {
			writeError(w, http.StatusBadGateway, "Failed to resume the OSS upload")
			return
		}
		if err := s.recordResumedOSSUploadCapability(r, cfg, declaration, ossUploadCapability{Kind: "put", ExpiresAt: result.Expiration}); err != nil {
			writeOSSByteBindingMutationError(w, err, "cannot record resumed OSS write capability")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"method": result.Method, "url": result.URL, "headers": result.SignedHeaders,
			"bucket": cfg.Bucket, "objectKey": request.ObjectKey,
			"category": expectedCategory, "source": "mcmods_exporter",
			"originalName": request.OriginalName, "contentType": request.ContentType,
			"sizeBytes": request.SizeBytes, "sha256": request.SHA256,
			"uploadRequired": true, "expiresAt": result.Expiration,
			"storageUrl": ossStoredObjectURL(cfg, request.ObjectKey),
		})
		return
	}
	multipart, err := presignExistingOSSMultipartUpload(
		r.Context(), client, cfg, request.ObjectKey, request.MultipartUploadID, request.SizeBytes, expires,
	)
	if err != nil {
		writeError(w, http.StatusBadGateway, "Failed to resume the OSS multipart upload")
		return
	}
	if err := s.recordResumedOSSUploadCapability(r, cfg, declaration, ossUploadCapability{Kind: "multipart", UploadID: request.MultipartUploadID, ExpiresAt: multipart.LatestExpiry}); err != nil {
		writeOSSByteBindingMutationError(w, err, "cannot record resumed OSS multipart capability")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"method": "MULTIPART", "multipart": multipart,
		"bucket": cfg.Bucket, "objectKey": request.ObjectKey,
		"category": expectedCategory, "source": "mcmods_exporter",
		"originalName": request.OriginalName, "contentType": request.ContentType,
		"sizeBytes": request.SizeBytes, "sha256": request.SHA256,
		"uploadRequired": true, "expiresAt": multipart.ExpiresAt,
		"storageUrl": ossStoredObjectURL(cfg, request.ObjectKey),
	})
}

func (s *Server) completeModExportUpload(w http.ResponseWriter, r *http.Request) {
	identity, ok := s.requireModEditor(w, r)
	if !ok {
		return
	}
	s.completeOSSDirectUploadWithScope(w, r, ossModExportScopePrefix+identity.UniqueID)
}

func (s *Server) createModExportJob(w http.ResponseWriter, r *http.Request) {
	identity, ok := s.requireModEditor(w, r)
	if !ok {
		return
	}
	var request createModExportJobRequest
	if err := decodeJSON(r, &request); err != nil {
		writeError(w, http.StatusBadRequest, "导入文件记录不正确")
		return
	}
	request.TargetVersionPublicID = strings.ToLower(strings.TrimSpace(request.TargetVersionPublicID))
	request.OSSFileID = strings.ToLower(strings.TrimSpace(request.OSSFileID))
	if !validCatalogPublicID(request.OSSFileID) || request.TargetVersionPublicID == "" {
		writeError(w, http.StatusBadRequest, "导入文件记录不正确")
		return
	}
	var targetVersionID int64
	if err := s.db.QueryRow(r.Context(), `select id from mod_content_versions where mod_id=$1 and public_id=$2 and status='active'`, identity.ID, request.TargetVersionPublicID).Scan(&targetVersionID); err != nil {
		writeError(w, http.StatusUnprocessableEntity, "请选择当前模组中有效的资料版本")
		return
	}
	claims := currentClaims(r)
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "创建导入任务失败")
		return
	}
	defer tx.Rollback(r.Context())
	var archiveName, objectKey, archiveHash, source, category string
	var archiveFileID, archiveSize int64
	err = tx.QueryRow(
		r.Context(),
		`select id,original_name, object_key, sha256, size_bytes, source, category
		 from oss_files where public_id=$1 and uploader_id=$2 and status='active' for update`,
		request.OSSFileID, claims.Subject,
	).Scan(&archiveFileID, &archiveName, &objectKey, &archiveHash, &archiveSize, &source, &category)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusBadRequest, "导入文件不存在或不属于当前用户")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取导入文件失败")
		return
	}
	expectedPrefix := ossModImportCategory(identity.UniqueID, "mcmods-exporter", "packages")
	if source != "mcmods_exporter" || !strings.HasPrefix(category, expectedPrefix) || strings.ToLower(filepath.Ext(archiveName)) != ".zip" || archiveSize <= 0 {
		writeError(w, http.StatusBadRequest, "文件不是当前模组的 mcmods_exporter 导入包")
		return
	}

	mode, ok := requireCatalogImportMode(w, r, tx, identity.UniqueID)
	if !ok {
		return
	}
	packageID := newExportID()
	jobID := newExportID()
	packageID, err = insertCatalogImportPackage(r.Context(), tx, catalogImportPackageInput{
		ID: packageID, SHA256: archiveHash, ArchiveFileID: archiveFileID, ArchiveName: archiveName,
		Loader: "unknown", Manifest: json.RawMessage(`{}`), Profile: "all", UploadedBy: claims.Subject,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "保存导出包失败")
		return
	}
	deduplicated := false
	shouldPublish := false
	var existingStatus, existingErrorCode string
	var existingCreator int64
	var oldToken string
	var existingStalled bool
	err = tx.QueryRow(r.Context(),
		`select id,status,created_by,error_code,run_token,status in ('validating','importing') and coalesce(heartbeat_at,updated_at) < now() - $6::interval
		 from catalog_import_jobs where mod_id=$1 and package_id=$2 and importer_version=$3 and target_version_id=$4 and overwrite_existing=$5 for update`,
		identity.ID, packageID, modExportImporterVersion, targetVersionID, request.OverwriteExistingImportData, pgInterval(modExportStaleAfter),
	).Scan(&jobID, &existingStatus, &existingCreator, &existingErrorCode, &oldToken, &existingStalled)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		jobID = newExportID()
		_, err = tx.Exec(r.Context(),
			`insert into catalog_import_jobs (id,mod_id,package_id,importer_version,target_version_id,overwrite_existing,created_by,requested_publication_mode) values ($1,$2,$3,$4,$5,$6,$7,$8)`,
			jobID, identity.ID, packageID, modExportImporterVersion, targetVersionID, request.OverwriteExistingImportData, claims.Subject, mode,
		)
		shouldPublish = err == nil
	case err == nil && existingCreator != claims.Subject:
		writeError(w, http.StatusConflict, "该导入已属于其他用户，不能接管其任务")
		return
	case err == nil && strings.HasSuffix(existingErrorCode, "_reupload_required"):
		writeError(w, http.StatusConflict, "This import was cancelled by current permissions or target state; upload a new source file.")
		return
	case err == nil && (shouldRestartModExportStatus(existingStatus) || existingStalled):
		if err = deleteCatalogImportStagingTx(r.Context(), tx, jobID, oldToken); err != nil {
			writeError(w, 500, "failed to reset import attempt")
			return
		}
		_, err = tx.Exec(r.Context(),
			`update catalog_import_jobs set status='queued',progress=0,current_stage='recovery',error_code='',error_detail='{}'::jsonb,started_at=null,finished_at=null,heartbeat_at=null,run_token='',updated_at=now() where id=$1`,
			jobID,
		)
		shouldPublish = err == nil
	case err == nil:
		deduplicated = true
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "保存导入任务失败")
		return
	}
	if shouldPublish {
		if err = enqueueModExportAttemptTx(r.Context(), tx, jobID, "mod.catalog_import.requested"); err != nil {
			writeError(w, http.StatusInternalServerError, "保存导入队列事件失败")
			return
		}
		if err = insertModExportImportActivityTx(r.Context(), tx, claims.Subject, request.TargetVersionPublicID); err != nil {
			writeError(w, http.StatusInternalServerError, "记录导入用户行为失败")
			return
		}
		if err = enqueueRequestActivityTx(r, tx); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to persist import activity")
			return
		}
	} else {
		skipRequestActivity(r)
	}
	if err = tx.Commit(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, "提交导入任务失败")
		return
	}
	s.writeCommittedCatalogImportJob(w, r, jobID, identity.ID, deduplicated)
}

func (s *Server) writeCommittedCatalogImportJob(w http.ResponseWriter, r *http.Request, jobID string, modID int64, deduplicated bool) {
	response, err := s.modExportJobByID(r.Context(), jobID, modID)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "import_job_accepted_status_unavailable",
			"导入任务已受理，暂时无法读取状态。请稍后查看任务进度。", 0, map[string]string{"jobId": jobID})
		return
	}
	response.Deduplicated = deduplicated
	writeJSON(w, http.StatusAccepted, response)
}

func shouldRestartModExportStatus(status string) bool {
	switch status {
	case "ready", "partial", "failed", "cancelled":
		return true
	default:
		return false
	}
}

// Embedded icon importers retry failed/cancelled jobs in place, but unlike a
// full mcmods_exporter upload they do not intentionally rerun completed jobs.
func shouldRetryModExportStatus(status string) bool {
	return status == "failed" || status == "cancelled"
}

func (s *Server) getModExportJob(w http.ResponseWriter, r *http.Request) {
	identity, ok := s.requireModEditor(w, r)
	if !ok {
		return
	}
	jobID := r.PathValue("jobId")
	job, err := s.modExportJobByIDForCreator(r.Context(), jobID, identity.ID, currentClaims(r).Subject)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "导入任务不存在")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取导入任务失败")
		return
	}
	if job.stalled {
		updated, err := s.markStalledModExportJob(r.Context(), jobID, identity.ID, currentClaims(r).Subject)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "Failed to inspect the import job")
			return
		}
		if updated {
			job, err = s.modExportJobByIDForCreator(r.Context(), jobID, identity.ID, currentClaims(r).Subject)
			if err != nil {
				writeError(w, http.StatusInternalServerError, "Failed to inspect the import job")
				return
			}
		}
	}
	writeJSON(w, http.StatusOK, job)
}

func (s *Server) getActiveModExportJob(w http.ResponseWriter, r *http.Request) {
	identity, ok := s.requireModEditor(w, r)
	if !ok {
		return
	}
	targetVersionPublicID := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("targetVersionId")))
	if !validCatalogPublicID(targetVersionPublicID) {
		writeError(w, http.StatusBadRequest, "Invalid target data version")
		return
	}
	source := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("source")))
	if source != "" && source != "mcmods_exporter" {
		source = normalizeEmbeddedIconImportSource(source)
		if source == "" {
			writeError(w, 400, "invalid import source")
			return
		}
	}
	scope := fmt.Sprintf("jobs:%d:%d:%s", identity.ID, currentClaims(r).Subject, source)
	cursor, err := decodeModExportPageCursor(r.URL.Query().Get("cursor"), targetVersionPublicID, scope)
	var after time.Time
	if err == nil && cursor.First != "" {
		after, err = time.Parse(time.RFC3339Nano, cursor.Second)
	}
	if err != nil || cursor.Ordinal > 1 {
		writeError(w, 400, "invalid import cursor")
		return
	}
	limit := boundedLimit(r.URL.Query().Get("limit"), 10, 25)
	ids, err := s.activeImportJobs(r.Context(), identity.ID, targetVersionPublicID, currentClaims(r).Subject, source, cursor.First, after, cursor.Ordinal == 1, limit+1)
	if err != nil {
		writeError(w, 500, "Failed to inspect active import jobs")
		return
	}
	more := len(ids) > limit
	next := ""
	if more {
		ids = ids[:limit]
		last := ids[limit-1]
		cursor.First = last.ID
		cursor.Second = last.CreatedAt.UTC().Format(time.RFC3339Nano)
		cursor.Ordinal = 0
		if last.Pending {
			cursor.Ordinal = 1
		}
		next = encodeModExportPageCursor(cursor)
	}
	jobs := make([]modExportJobResponse, 0, len(ids))
	for _, row := range ids {
		job, err := s.modExportJobByIDForCreator(r.Context(), row.ID, identity.ID, currentClaims(r).Subject)
		if err != nil {
			writeError(w, 500, "Failed to read the active import job")
			return
		}
		jobs = append(jobs, job)
	}
	var first any
	// Keep the single-job ZIP field source-specific for existing clients.
	for _, job := range jobs {
		if source != "" || job.Source == "mcmods_exporter" || strings.Contains(r.URL.Path, "/catalog-imports/") {
			first = job
			break
		}
	}
	writeJSON(w, 200, map[string]any{"job": first, "jobs": jobs, "hasMore": more, "nextCursor": next})
}
func (s *Server) activeModExportJobID(ctx context.Context, modID int64, version string, actor int64) (string, error) {
	ids, err := s.activeImportJobs(ctx, modID, version, actor, "", "", time.Time{}, false, 1)
	if err != nil {
		return "", err
	}
	if len(ids) == 0 {
		return "", pgx.ErrNoRows
	}
	return ids[0].ID, nil
}

type activeImportRow struct {
	ID        string
	CreatedAt time.Time
	Pending   bool
}

// Store the complete ordering key in the cursor. Finishing the last job of a
// page before the next request must not hide the remaining older jobs.
func (s *Server) activeImportJobs(ctx context.Context, modID int64, version string, actor int64, source, afterID string, after time.Time, pending bool, limit int) ([]activeImportRow, error) {
	rows, err := s.db.Query(ctx, `select job.id,job.created_at,job.status='confirmation_required' pending
        from catalog_import_jobs job join catalog_import_packages package on package.id=job.package_id
        join oss_files source on source.id=package.archive_file_id
        join mod_content_versions version on version.id=job.target_version_id and version.mod_id=job.mod_id
        where job.mod_id=$1 and version.public_id=$2 and version.status='active' and job.created_by=$3
          and ($4='' or source.source=$4)
          and (job.status in ('queued','validating','importing') or job.status='confirmation_required' and job.confirmation_expires_at>now())
          and ($5='' or (job.status='confirmation_required',job.created_at,job.id)<($6::boolean,$7::timestamptz,$5))
        order by pending desc,job.created_at desc,job.id desc limit $8`, modID, version, actor, source, afterID, pending, after, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[activeImportRow])
}

func (s *Server) retryModExportJob(w http.ResponseWriter, r *http.Request) {
	identity, ok := s.requireModEditor(w, r)
	if !ok {
		return
	}
	jobID := r.PathValue("jobId")
	retried, err := s.resetModExportJobForRetryWithRequest(r.Context(), jobID, identity.ID, currentClaims(r).Subject, r)
	if err != nil {
		if errors.Is(err, errCatalogImportPolicyCancel) {
			writeError(w, http.StatusForbidden, "没有重试该模组资料导入的权限")
			return
		}
		if errors.Is(err, errImportActivityPersistence) {
			writeError(w, http.StatusInternalServerError, "failed to persist import activity")
			return
		}
		writeError(w, http.StatusInternalServerError, "Failed to retry the import job")
		return
	}
	if !retried {
		writeError(w, http.StatusConflict, "The import job is still running or cannot be retried")
		return
	}
	job, err := s.modExportJobByID(r.Context(), jobID, identity.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to read the retried import job")
		return
	}
	writeJSON(w, http.StatusAccepted, job)
}

func (s *Server) cancelModExportJob(w http.ResponseWriter, r *http.Request) {
	identity, ok := s.requireModEditor(w, r)
	if !ok {
		return
	}
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "取消导入任务失败")
		return
	}
	defer tx.Rollback(r.Context())
	jobID := r.PathValue("jobId")
	var runToken string
	if err = tx.QueryRow(r.Context(), `select run_token from catalog_import_jobs
		where id=$1 and mod_id=$2 and created_by=$3 and status in ('queued','validating','confirmation_required','importing')
		for update`, jobID, identity.ID, currentClaims(r).Subject).Scan(&runToken); errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusConflict, "任务已经开始或不存在")
		return
	} else if err != nil {
		writeError(w, http.StatusInternalServerError, "取消导入任务失败")
		return
	}
	if err = s.compensateCatalogImportArtifactsTx(
		r.Context(), tx, jobID, runToken, "catalog-import-cancelled",
	); err != nil {
		writeError(w, http.StatusInternalServerError, "取消导入任务失败")
		return
	}
	if err = deleteCatalogImportStagingTx(r.Context(), tx, jobID, runToken); err != nil {
		writeError(w, http.StatusInternalServerError, "取消导入任务失败")
		return
	}
	tag, err := tx.Exec(r.Context(), `update catalog_import_jobs
		set status='cancelled',progress=least(progress,99),current_stage='cancelled',
			finished_at=now(),heartbeat_at=now(),run_token='',updated_at=now()
		where id=$1 and mod_id=$2 and created_by=$3 and status in ('queued','validating','confirmation_required','importing')`,
		jobID, identity.ID, currentClaims(r).Subject)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "取消导入任务失败")
		return
	}
	if tag.RowsAffected() == 0 {
		writeError(w, http.StatusConflict, "任务已经开始或不存在")
		return
	}
	if err = enqueueRequestActivityTx(r, tx); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to persist import activity")
		return
	}
	if err = tx.Commit(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, "取消导入任务失败")
		return
	}
	if src := takeCatalogSource(jobID); src != nil {
		src.close()
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "cancelled"})
}

func (s *Server) modExportJobByID(ctx context.Context, jobID string, modID int64) (modExportJobResponse, error) {
	return s.modExportJobByIDWithCreator(ctx, jobID, modID, nil)
}

func (s *Server) modExportJobByIDForCreator(ctx context.Context, jobID string, modID, creatorID int64) (modExportJobResponse, error) {
	return s.modExportJobByIDWithCreator(ctx, jobID, modID, &creatorID)
}

func (s *Server) modExportJobByIDWithCreator(ctx context.Context, jobID string, modID int64, creatorID *int64) (modExportJobResponse, error) {
	var result modExportJobResponse
	var expired bool
	var detail []byte
	var configuredMODIDs []string
	var detectedMODIDs []byte
	err := s.db.QueryRow(
		ctx,
		`select j.id,m.slug,j.package_id,version.public_id,j.overwrite_existing,j.status,j.progress,j.current_stage,j.error_code,j.error_detail,j.created_at,j.updated_at,
		 j.configured_modids,j.detected_modids,j.primary_detected_modid,j.modid_confirmation_required,j.modid_analysis_hash,
		 j.status in ('validating','importing') and coalesce(j.heartbeat_at,j.updated_at)<now()-$4::interval,
		 exists(select 1 from catalog_import_revisions r where r.job_id=j.id and r.status in ('ready','partial') and not r.is_active)
		 ,source.source,j.confirmation_expires_at,coalesce(j.status='confirmation_required' and j.confirmation_expires_at<=now(),false),`+importReviewStateSQL+`
 from catalog_import_jobs j join mods m on m.id=j.mod_id
 join catalog_import_packages package on package.id=j.package_id
 join oss_files source on source.id=package.archive_file_id
		 join mod_content_versions version on version.id=j.target_version_id
		 where j.id=$1 and j.mod_id=$2 and ($3::bigint is null or j.created_by=$3)`,
		jobID, modID, creatorID, pgInterval(modExportStaleAfter),
	).Scan(&result.ID, &result.ModSiteID, &result.PackageID, &result.TargetVersionPublicID, &result.OverwriteExistingImportData, &result.Status, &result.Progress, &result.CurrentStage, &result.ErrorCode, &detail, &result.CreatedAt, &result.UpdatedAt,
		&configuredMODIDs, &detectedMODIDs, &result.PrimaryDetectedModID, &result.MODIDConfirmationRequired, &result.MODIDAnalysisHash, &result.stalled, &result.ReviewRequired, &result.Source, &result.ConfirmationExpiresAt, &expired, &result.ReviewStatus)
	if err != nil {
		return result, err
	}
	if expired {
		result.Status, result.CurrentStage, result.ErrorCode = "failed", "confirmation_expired", "modid_confirmation_expired"
		result.MODIDConfirmationRequired = false
	}
	result.Actions = []string{}
	switch result.Status {
	case "queued", "validating", "importing":
		result.Actions = append(result.Actions, "cancel")
		if result.stalled {
			result.Actions = append(result.Actions, "retry")
		}
	case "confirmation_required":
		result.Actions = []string{"confirm", "cancel"}
	case "failed", "cancelled":
		if !strings.HasSuffix(result.ErrorCode, "_reupload_required") {
			result.Actions = []string{"retry"}
		}
	}
	result.ConfiguredModIDs = configuredMODIDs
	if result.ConfiguredModIDs == nil {
		return result, fmt.Errorf("configured mod IDs for job %s must be a PostgreSQL text array", jobID)
	}
	if err = decodeModExportJSON(detectedMODIDs, &result.DetectedModIDs, "detected mod IDs for job "+jobID); err != nil || result.DetectedModIDs == nil {
		if err == nil {
			err = fmt.Errorf("detected mod IDs for job %s must be a JSON array", jobID)
		}
		return result, err
	}
	if len(detail) > 0 {
		if err = decodeModExportJSON(detail, &result.ErrorDetail, "error detail for job "+jobID); err != nil || result.ErrorDetail == nil {
			if err == nil {
				err = fmt.Errorf("error detail for job %s must be a JSON object", jobID)
			}
			return result, err
		}
	}
	if result.ErrorDetail == nil {
		result.ErrorDetail = map[string]any{}
	}
	return result, nil
}

func (s *Server) requireModEditor(w http.ResponseWriter, r *http.Request) (modIdentityRecord, bool) {
	identity, err := s.modIdentity(r.Context(), r.PathValue("siteId"))
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "模组不存在")
		return identity, false
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取模组失败")
		return identity, false
	}
	if !canEditMod(currentClaims(r), identity) {
		writeError(w, http.StatusForbidden, "没有导入该模组资料的权限")
		return identity, false
	}
	return identity, true
}

func (s *Server) importMCModsExportJob(ctx context.Context, jobID string) (resultErr error) {
	return s.executeCatalogImport(ctx, jobID, s.runExporter)
}
func (s *Server) runExporter(ctx context.Context, jobID, runToken string) error {
	importStarted := time.Now()
	var packageID string
	var modID int64
	var err error
	var expectedHash, objectKey, archiveName, uniqueID, targetVersionPublicID string
	var targetVersionID int64
	var overwriteExistingImportData bool
	var sourceFileID, createdBy, archiveSize int64
	err = s.db.QueryRow(
		ctx,
		`select j.package_id,j.mod_id,coalesce(j.created_by,0),j.target_version_id,version.public_id,j.overwrite_existing,p.sha256,coalesce(f.id,0),coalesce(f.object_key,''),p.archive_name,m.project_code,f.size_bytes
		 from catalog_import_jobs j join catalog_import_packages p on p.id=j.package_id join mods m on m.id=j.mod_id
		 join mod_content_versions version on version.id=j.target_version_id
		 left join oss_files f on f.id=p.archive_file_id where j.id=$1`,
		jobID,
	).Scan(&packageID, &modID, &createdBy, &targetVersionID, &targetVersionPublicID, &overwriteExistingImportData, &expectedHash, &sourceFileID, &objectKey, &archiveName, &uniqueID, &archiveSize)
	if err != nil {
		return err
	}
	if objectKey == "" {
		return catalogImportInputMessage("export archive is unavailable")
	}
	client, cfg, err := s.ossClient(ctx)
	if err != nil {
		return err
	}
	if err = checkCatalogLocation(ctx, s.db, cfg, sourceFileID, createdBy, objectKey); err != nil {
		return err
	}
	archive, err := s.openCatalogSource(ctx, jobID, client, cfg.Bucket, objectKey, packageID, sourceFileID, expectedHash, archiveSize, maxOSSUploadBytes)
	if err != nil {
		return err
	}
	defer archive.close()
	reader, err := boundedZIP(ctx, archive.file, archive.size, maxExportFileCount)
	if err != nil {
		return withCatalogImportHint(err, "Check that the uploaded file is a complete ZIP archive.")
	}
	files, err := validateExportZIP(reader.File)
	if err != nil {
		return withCatalogImportHint(err, "Check the ZIP member paths, entry counts, sizes and compression limits.")
	}
	manifestFile := files["manifest.json"]
	if manifestFile == nil {
		return catalogImportInputMessage("manifest.json is missing")
	}
	manifestRaw, err := readExportZIPFile(manifestFile, 4<<20)
	if err != nil {
		return err
	}
	var manifest modExportManifest
	if err = json.Unmarshal(manifestRaw, &manifest); err != nil {
		return withCatalogImportHint(err, "Check the JSON in manifest.json.")
	}
	if err = validateModExportManifest(manifest); err != nil {
		return err
	}
	loader := normalizeExportLoader(manifest.Loader)
	var targetVersionCompatible bool
	if err = s.db.QueryRow(ctx, `select exists(select 1 from mod_content_versions where mod_id=$1 and id=$2 and status='active'
		and (cardinality(minecraft_versions)=0 or $3=any(minecraft_versions))
		and (cardinality(loaders)=0 or exists(select 1 from unnest(loaders) selected_loader where lower(selected_loader)=lower($4))))`,
		modID, targetVersionID, manifest.MinecraftVersion, loader).Scan(&targetVersionCompatible); err != nil {
		return err
	}
	if !targetVersionCompatible {
		return catalogImportInputMessage("export package Minecraft version or loader does not match the selected data version")
	}
	capabilitiesFile := files[modExportCapabilitiesPath]
	if capabilitiesFile == nil {
		return catalogImportInputMessage(modExportCapabilitiesPath + " is missing")
	}
	capabilitiesRaw, err := readExportZIPFile(capabilitiesFile, 4<<20)
	if err != nil {
		return err
	}
	capabilities, err := decodeModExportCapabilities(capabilitiesRaw, manifest)
	if err != nil {
		return withCatalogImportHint(err, "Check the schema, environment and capability declarations in "+modExportCapabilitiesPath+".")
	}
	partial := manifest.ErrorCount > 0

	failedStageCount := 0
	for _, stage := range manifest.Stages {
		if stage.Status == "failed" {
			partial = true
			failedStageCount++
		}
	}
	degradedCapabilityCount := 0
	unavailableCapabilityCount := 0
	for _, capability := range capabilities {
		switch capability.Status {
		case "degraded":
			degradedCapabilityCount++
		case "unavailable":
			unavailableCapabilityCount++
		}
	}
	minimizeExportManifest(&manifest)
	manifestJSON, _ := json.Marshal(manifest)
	namespaces := normalizeExportNamespaces(manifest.Configuration.Namespaces)
	if len(namespaces) == 0 {
		return catalogImportInputMessage("manifest contains no valid namespace")
	}
	inventory, err := archive.inventory(ctx, manifest, files)
	if err != nil {
		return err
	}
	partial = partial || inventory.partial
	paused, err := s.pauseCatalogImportForMODIDConfirmation(ctx, jobID, runToken, modID, expectedHash, inventory.counts)
	if err != nil {
		return err
	}
	if paused {
		archive.hold(jobID)
		return nil
	}
	assetPlan, err := planExportConsumption(files, inventory.fallback, false)
	if err != nil {
		return err
	}
	if err = s.updateModExportJob(ctx, jobID, runToken, "importing", 20, "database"); err != nil {
		return err
	}
	categoryFile := files["recipes/jei/categories.json"]
	if categoryFile == nil {
		return catalogImportInputMessage("export package is missing recipes/jei/categories.json")
	}
	categoryData, readErr := readExportZIPFile(categoryFile, maxExportJSONSize)
	if readErr != nil {
		return fmt.Errorf("read recipes/jei/categories.json: %w", readErr)
	}
	revisions := make(map[string]string, len(namespaces))
	// Validate provenance against admitted namespaces before any staging revision
	// is written. The transaction below replaces these nonpersisted markers with
	// actual IDs before any dependency observation can be queued.
	for _, namespace := range namespaces {
		revisions[namespace] = "pending:" + namespace
	}
	recipeScope, scopeErr := newExportRecipeImportScope(revisions, categoryData)
	if scopeErr != nil {
		return withCatalogImportHint(scopeErr, "Check recipe ownership, IDs and template declarations in recipes/jei/categories.json.")
	}
	metadata := catalogImportMetadata{
		SchemaVersion: manifest.SchemaVersion, ExporterVersion: manifest.ExporterVersion,
		MinecraftVersion: manifest.MinecraftVersion, Loader: loader,
		Manifest: manifestJSON, Namespaces: namespaces, Profile: manifest.Configuration.Profile,
	}
	err = s.startCatalogImportStaging(ctx, jobID, runToken, metadata, func(tx pgx.Tx) error {
		if err := allocateImportRevisions(ctx, tx, modID, targetVersionID, packageID, jobID, runToken, "mcmods_exporter", metadata, inventory.complete, revisions); err != nil {
			return err
		}
		return importExportCapabilities(ctx, tx, packageID, capabilities, manifest)
	})
	if err != nil {
		return err
	}
	if err = s.updateModExportJob(ctx, jobID, runToken, "importing", 24, "database_flush"); err != nil {
		return err
	}
	resourceResolver, err := loadCatalogResourceIdentityResolver(ctx, s.db)
	if err != nil {
		return fmt.Errorf("load Mod ID aliases: %w", err)
	}

	writeBatch := newModExportWriteBatch()
	stage := exportStage{jobID: jobID, token: runToken, files: files, revisions: revisions, plan: assetPlan, resolver: resourceResolver, batch: writeBatch}
	if err = s.stageExportRecipes(ctx, stage, packageID, recipeScope); err != nil {
		return err
	}
	var stats exportAssetStats
	if err = s.stageExportAssets(ctx, stage, recipeScope.backgroundOwners(), cfg, client, createdBy, uniqueID, &stats); err != nil {
		return err
	}
	partial = partial || stats.skipped > 0
	if err = s.updateModExportJob(ctx, jobID, runToken, "importing", 96, "finalizing"); err != nil {
		return err
	}

	jobStatus := "ready"
	if partial {
		jobStatus = "partial"
	}
	jobDetail, _ := json.Marshal(map[string]int{
		"translationValuesSkipped": stats.skipped,
		"manifestErrors":           manifest.ErrorCount,
		"failedStages":             failedStageCount,
		"degradedCapabilities":     degradedCapabilityCount,
		"unavailableCapabilities":  unavailableCapabilityCount,
	})
	logMessage := fmt.Sprintf("files=%d text_assets=%d png_assets=%d peak_recipe_rows=%d peak_recipe_bytes=%d duration=%s", stats.files, stats.text, stats.png, writeBatch.peakRows, writeBatch.peakBytes, time.Since(importStarted).Round(time.Millisecond))
	return s.finishCatalogImport(ctx, jobID, runToken, packageID, sourceFileID, targetVersionID, createdBy, overwriteExistingImportData, sortedExportRevisionIDs(revisions), jobStatus, jobDetail, logMessage)
}

type exportStage struct {
	jobID, token string
	files        map[string]*zip.File
	revisions    map[string]string
	plan         exportAssetPlan
	resolver     catalogResourceIdentityResolver
	batch        *modExportWriteBatch
}
type exportAssetStats struct{ files, text, png, skipped int }

func (s *Server) stageExportRecipes(ctx context.Context, stage exportStage, packageID string, recipeScope *exportRecipeImportScope) error {
	var err error
	jobID, runToken, writeBatch, resourceResolver, files, assetPlan := stage.jobID, stage.token, stage.batch, stage.resolver, stage.files, stage.plan
	flushWriteBatch := func() error {
		return s.runCatalogImportStagingTransaction(ctx, jobID, runToken, func(tx pgx.Tx) error { return writeBatch.flush(ctx, tx) })
	}
	writeBatch.drain = flushWriteBatch
	baseRecipeFile := files["recipes/recipes.json"]
	if baseRecipeFile == nil {
		return catalogImportInputMessage("export package is missing recipes/recipes.json")
	}
	baseRecipeData, readErr := readExportZIPFile(baseRecipeFile, maxExportJSONSize)
	if readErr != nil {
		return fmt.Errorf("read recipes/recipes.json: %w", readErr)
	}
	if err = validateExportBaseRecipeDocument(baseRecipeData); err != nil {
		return withCatalogImportHint(err, "Check the recipe schema and counts in recipes/recipes.json.")
	}
	if err = s.runCatalogImportStagingTransaction(ctx, jobID, runToken, func(tx pgx.Tx) error {
		return recipeScope.importTypes(ctx, tx, packageID)
	}); err != nil {
		return err
	}
	if err = s.updateModExportJob(ctx, jobID, runToken, "importing", 30, "database_flush"); err != nil {
		return err
	}
	if err = processExportRecipeJSONFiles(ctx, files, "recipes/jei/templates/", decodeExportJEITemplateCollection,
		func(name string, document exportJEITemplateCollection) error {
			if queueErr := recipeScope.queueTemplates(writeBatch, name, document); queueErr != nil {
				return catalogImportFileHint(queueErr, "the JEI template collection", name)
			}
			if writeBatch.shouldFlush() {
				return flushWriteBatch()
			}
			return nil
		}); err != nil {
		return err
	}
	if err = flushWriteBatch(); err != nil {
		return err
	}
	if err = s.updateModExportJob(ctx, jobID, runToken, "importing", 36, "database_flush"); err != nil {
		return err
	}
	writeBatch.drain = func() error {
		if err := flushWriteBatch(); err != nil {
			return err
		}
		return s.updateModExportJob(ctx, jobID, runToken, "importing", 36+min(30, 30*writeBatch.recipeCount/max(1, len(recipeScope.indexed))), "recipe_candidates")
	}
	if err = processExportRecipeJSONFiles(ctx, files, "recipes/jei/recipes/", decodeExportJEIRecipeCollection,
		func(name string, document exportJEIRecipeCollection) error {
			if queueErr := recipeScope.queueRecipes(writeBatch, resourceResolver, packageID, name, document); queueErr != nil {
				return catalogImportFileHint(queueErr, "the JEI recipe slots and candidates", name)
			}
			if writeBatch.shouldFlush() {
				return flushWriteBatch()
			}
			return nil
		}); err != nil {
		return err
	}
	if err = flushWriteBatch(); err != nil {
		return err
	}
	if err = recipeScope.checkComplete(assetPlan); err != nil {
		return err
	}
	writeBatch.drain = nil
	return nil
}

type uploadIdentity struct {
	digest, mime  string
	size          int64
	width, height int
}

func scheduleExportUpload(seen map[string]uploadIdentity, pending *[]modExportUploadAsset, item modExportUploadAsset) error {
	identity := uploadIdentity{item.Digest, item.ContentType, item.ByteLength, item.Width, item.Height}
	if previous, ok := seen[item.ObjectKey]; ok {
		if previous != identity {
			return errCatalogImportArtifactState
		}
		return nil
	}
	seen[item.ObjectKey] = identity
	*pending = append(*pending, item)
	return nil
}
func (s *Server) stageExportAssets(ctx context.Context, stage exportStage, backgrounds map[string][]string, cfg ossConfigPayload, client *aliyunoss.Client, createdBy int64, uniqueID string, stats *exportAssetStats) (resultErr error) {
	var err error
	jobID, runToken, writeBatch, resourceResolver, files, assetPlan, revisions := stage.jobID, stage.token, stage.batch, stage.resolver, stage.files, stage.plan, stage.revisions
	fileNames := make([]string, 0, len(files))
	for name := range files {
		if name != "manifest.json" {
			fileNames = append(fileNames, name)
		}
	}
	sort.Strings(fileNames)

	uploadContext, cancelUploads := context.WithCancel(ctx)
	pngPool := newModExportPNGUploadPool(uploadContext, client, cfg.Bucket)
	pngPool.uploadGuard = s.catalogImportUploadGuard(jobID, runToken)
	defer func() {
		cause := context.Cause(pngPool.ctx)
		cancelUploads()
		_ = pngPool.wait()
		if cause != nil {
			resultErr = cause
		}
	}()
	pngMedia := make([]modExportPNGMedia, 0)
	localeBundles := make([]modExportLocaleBundleMedia, 0)
	scheduledObjects := make(map[string]uploadIdentity)
	artifactFileIDs := make(map[string]int64)
	textAssetCount := 0
	supportedTranslations := make(map[string]map[string]string, len(exportContentLocaleByCode))
	flushWriteBatch := func() error {
		return s.runCatalogImportStagingTransaction(ctx, jobID, runToken, func(tx pgx.Tx) error { return writeBatch.flush(ctx, tx) })
	}
	writeBatch.drain = flushWriteBatch
	if err = s.updateModExportJob(ctx, jobID, runToken, "importing", 70, "assets"); err != nil {
		return err
	}
	graph := newExportResourcePathIndex(files, revisions)
	assetFileNames := exportAssetFileNames(fileNames, files, assetPlan)
	processedFiles := 0
	for start := 0; start < len(assetFileNames); {
		if cause := context.Cause(pngPool.ctx); cause != nil {
			return cause
		}
		end := exportReadBatchEnd(assetFileNames, files, start)
		loadedFiles, readErr := readExportZIPFiles(pngPool.ctx, files, assetFileNames[start:end])
		if readErr != nil {
			return readErr
		}

		batchSkippedTranslations := 0
		preparedNormalized := make([]preparedExportNormalizedFile, 0)
		pendingUploads := make([]modExportUploadAsset, 0)
		for _, loaded := range loadedFiles {
			switch {
			case isExportTranslationFile(loaded.Name):
				translation, prepareErr := prepareExportTranslation(loaded.Name, loaded.Data)
				if prepareErr != nil {
					return catalogImportFileHint(prepareErr, "the locale and translation dictionary", loaded.Name)
				}
				batchSkippedTranslations += translation.Total - len(translation.Values)
				if _, editable := supportedEditableContentLocales[translation.Locale]; editable {
					supportedTranslations[translation.Locale] = translation.Values
				}
				bundles, compressed, bundleErr := prepareExportLocaleBundles(cfg, uniqueID, revisions, translation)
				if bundleErr != nil {
					return bundleErr
				}
				for _, bundle := range bundles {
					localeBundles = append(localeBundles, bundle)
					if err = scheduleExportUpload(scheduledObjects, &pendingUploads, modExportUploadAsset{
						ObjectKey: bundle.ObjectKey, Original: bundle.Original, Digest: bundle.Digest,
						ContentType: bundle.ContentType, ByteLength: bundle.ByteLength, Data: compressed,
					}); err != nil {
						return err
					}
				}
			case isExportRegistryFile(loaded.Name):
				rows, prepareErr := prepareExportRegistryResources(resourceResolver, revisions, loaded.Name, loaded.Data)
				if prepareErr != nil {
					return catalogImportFileHint(prepareErr, "the registry entries and namespaces", loaded.Name)
				}
				if len(rows) > 0 {
					preparedNormalized = append(preparedNormalized, preparedExportNormalizedFile{catalogRows: rows})
				}
			case loaded.Name == "tags/tags.json":
				rows, memberCount, prepareErr := decodeExportTags(revisions, loaded.Data)
				if prepareErr != nil {
					return withCatalogImportHint(prepareErr, "Check the tag schema and member count in tags/tags.json.")
				}
				if len(rows) > 0 {
					preparedNormalized = append(preparedNormalized, preparedExportNormalizedFile{
						tagRows: rows, tagMemberCount: memberCount,
					})
				}
			}
		}
		if len(preparedNormalized) > 0 {
			err = s.runCatalogImportStagingTransaction(ctx, jobID, runToken, func(tx pgx.Tx) error {
				for _, prepared := range preparedNormalized {
					switch {
					case len(prepared.catalogRows) > 0:
						if persistErr := persistCatalogResources(ctx, tx, prepared.catalogRows); persistErr != nil {
							return persistErr
						}
					case len(prepared.tagRows) > 0:
						if persistErr := persistExportTags(ctx, tx, resourceResolver, prepared.tagRows, prepared.tagMemberCount); persistErr != nil {
							return persistErr
						}
					}
				}
				return nil
			})
			if err != nil {
				return err
			}
		}
		if batchSkippedTranslations > 0 {

			stats.skipped += batchSkippedTranslations
		}

		for _, loaded := range loadedFiles {
			name, data := loaded.Name, loaded.Data
			processedFiles++
			if isExportTranslationFile(name) {
				continue
			}
			if name == "tags/tags.json" {
				continue
			}
			extension := strings.ToLower(path.Ext(name))
			if extension == ".json" && exportDocumentKind(name) != "" {
				if int64(len(data)) > maxExportJSONSize {
					return catalogImportInputMessage(fmt.Sprintf("JSON asset exceeds %d bytes (path SHA-256 %s).", maxExportJSONSize, sha256Hex([]byte(name))))
				}
				if err = queueExportDocumentEntries(writeBatch, resourceResolver, revisions, name, data); err != nil {
					return catalogImportFileHint(err, "the catalog data and namespaces", name)
				}
				if exportPurposeRetainsText(assetPlan[name]) {
					data, err = projectExportAsset(name, data, assetPlan[name])
					if err != nil {
						return err
					}
					for _, revisionID := range sortedExportRevisionIDs(revisions) {
						if err = queueExportTextAsset(writeBatch, revisionID, name, data); err != nil {
							return err
						}
						textAssetCount++
					}
				}
				if writeBatch.shouldFlush() {
					if err = flushWriteBatch(); err != nil {
						return err
					}
				}
				continue
			}
			revisionID := exportRevisionForPath(revisions, name)
			owners := backgrounds[name]
			if len(owners) > 0 {
				revisionID = owners[0]
			}
			if revisionID == "" {
				return exportAssetRegistrationError("unowned_asset", name)
			}
			switch extension {
			case ".png":
				data, err = minimizeExportPNG(data)
				if err != nil {
					return catalogImportFileHint(err, "the PNG image data", name)
				}
				var media modExportPNGMedia
				if media, err = inspectExportPNG(ctx, cfg, revisionID, uniqueID, name, data, resourceResolver); err != nil {
					return err
				}
				pngMedia = append(pngMedia, media)
				for i := 1; i < len(owners); i++ {
					alias := media
					alias.RevisionID = owners[i]
					pngMedia = append(pngMedia, alias)
				}
				if err = scheduleExportUpload(scheduledObjects, &pendingUploads, modExportUploadAsset{
					ObjectKey: media.ObjectKey, Original: media.Original, Digest: media.Digest,
					ContentType: "image/png", Width: media.Width, Height: media.Height, ByteLength: media.ByteLength, Data: data,
				}); err != nil {
					return err
				}
			case ".json", ".obj", ".mtl", ".snbt", ".mcmeta":
				if int64(len(data)) > maxExportJSONSize && extension == ".json" {
					return catalogImportInputMessage(fmt.Sprintf("JSON asset exceeds %d bytes (path SHA-256 %s).", maxExportJSONSize, sha256Hex([]byte(name))))
				}
				if exportPurposeRetainsText(assetPlan[name]) {
					data, err = projectExportAsset(name, data, assetPlan[name])
					if err != nil {
						return err
					}
					if assetPlan[name] == exportAssetModel || assetPlan[name] == exportAssetBlockstate || assetPlan[name] == exportAssetOBJ || assetPlan[name] == exportAssetMTL {
						if err = graph.record(name, data); err != nil {
							return err
						}
					}
					if err = queueExportTextAsset(writeBatch, revisionID, name, data); err != nil {
						return err
					}
					textAssetCount++
				}
			}
			if writeBatch.shouldFlush() {
				if err = flushWriteBatch(); err != nil {
					return err
				}
			}
		}
		if len(pendingUploads) > 0 {
			if cause := context.Cause(pngPool.ctx); cause != nil {
				return cause
			}
			registered, registerErr := s.registerCatalogImportArtifacts(
				pngPool.ctx, jobID, runToken, cfg, createdBy, "mcmods_exporter", pendingUploads,
			)
			if registerErr != nil {
				return registerErr
			}
			for objectKey, fileID := range registered {
				artifactFileIDs[objectKey] = fileID
			}
			for _, upload := range pendingUploads {
				if cause := context.Cause(pngPool.ctx); cause != nil {
					return cause
				}
				if upload.Reused {
					continue
				}
				pngPool.submitAsset(upload.ObjectKey, upload.Original, upload.Digest, upload.ContentType, upload.Data)
			}
		}
		if (processedFiles-len(loadedFiles))/200 != processedFiles/200 {
			progress := 70 + int(float64(processedFiles)/float64(max(1, len(assetFileNames)))*16)
			if err = s.updateModExportJob(ctx, jobID, runToken, "importing", progress, "assets"); err != nil {
				return err
			}
		}
		start = end
	}
	// Complete guarded OSS receipts before taking the final staging transaction's job lock.
	if err = pngPool.wait(); err != nil {
		return err
	}
	if err = s.updateModExportJob(ctx, jobID, runToken, "importing", 88, "database_flush"); err != nil {
		return err
	}
	if err = flushWriteBatch(); err != nil {
		return err
	}
	if err = s.updateModExportJob(ctx, jobID, runToken, "importing", 90, "language_bundles"); err != nil {
		return err
	}
	stats.files, stats.text, stats.png = len(assetFileNames), textAssetCount, len(pngMedia)
	if err = s.persistExportMedia(ctx, stage, pngMedia, localeBundles, artifactFileIDs, supportedTranslations); err != nil {
		return err
	}
	return s.stageImportModels(ctx, jobID, runToken, files, resourceResolver, revisions, graph)
}
func (s *Server) persistExportMedia(ctx context.Context, stage exportStage, pngMedia []modExportPNGMedia, localeBundles []modExportLocaleBundleMedia, artifactFileIDs map[string]int64, supportedTranslations map[string]map[string]string) error {
	var err error
	jobID, runToken, resourceResolver := stage.jobID, stage.token, stage.resolver
	if err = bindCatalogImportArtifactFileIDs(pngMedia, localeBundles, artifactFileIDs); err != nil {
		return err
	}
	for start := 0; start < len(pngMedia); start += maxExportWriteBatchRows {
		end := min(start+maxExportWriteBatchRows, len(pngMedia))
		if err = s.runCatalogImportStagingTransaction(ctx, jobID, runToken, func(tx pgx.Tx) error {
			return persistExportPNGMedia(ctx, tx, pngMedia[start:end])
		}); err != nil {
			return err
		}
	}
	if err = s.runCatalogImportStagingTransaction(ctx, jobID, runToken, func(tx pgx.Tx) error {
		return persistExportLocaleBundles(ctx, tx, localeBundles)
	}); err != nil {
		return fmt.Errorf("persist locale bundles: %w", err)
	}
	if err = s.runCatalogImportStagingTransaction(ctx, jobID, runToken, func(tx pgx.Tx) error {
		return importExportIconCatalogResources(ctx, tx, resourceResolver, pngMedia, supportedTranslations)
	}); err != nil {
		return fmt.Errorf("import normalized icon catalogs: %w", err)
	}
	return nil
}
