package httpapi

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"

	aliyunoss "github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss"
	"github.com/jackc/pgx/v5"
)

const maxExternalModIconBytes = int64(8 << 20)
const externalAdoptionExpiry = "unclaimed_external_image"
const externalImageExpiryReason = "abandoned_external_image_import"

var errUnsupportedExternalModIcon = errors.New("unsupported external mod icon URL")

type mirroredExternalImage struct {
	URL            string
	FilePublicID   string
	FileInternalID int64
}

func (s *Server) mirrorExternalProjectIcon(ctx context.Context, sourceURL, projectType, projectUniqueID string, uploaderID int64) (string, error) {
	result, err := s.mirrorExternalImage(ctx, sourceURL, uploaderID, projectIconOptions(projectType, projectUniqueID, uploaderID))
	return result.URL, err
}

func projectIconOptions(projectType, projectUniqueID string, uploaderID int64) externalImageMirrorOptions {
	// New project IDs change on retries. Scope imports to their purpose and
	// uploader, with the content digest in the immutable object key.
	if projectType == "mod" || projectType == "modpack" {
		projectUniqueID = fmt.Sprintf("import-%d", uploaderID)
	}
	projectUniqueID = normalizeProjectObjectSegment(projectUniqueID)
	return externalImageMirrorOptions{
		projectType: projectType,
		category:    ossProjectCategory(projectType, projectUniqueID, "icons", "project", "original"),
		source:      normalizeObjectSegment(projectType) + "_metadata_import",
		baseName:    "icon",
		userAgent:   "mcmods.cn project metadata importer",
	}
}

func (s *Server) mirrorExternalCreatorAvatar(ctx context.Context, sourceURL, kind, name string, uploaderID int64) (mirroredExternalImage, error) {
	identityDigest := sha256Hex([]byte(strings.ToLower(strings.TrimSpace(kind)) + "\x00" + normalizeCreatorName(name)))
	return s.mirrorExternalImage(ctx, sourceURL, uploaderID, externalImageMirrorOptions{
		category:  ossProjectCategory(kind, "import-"+identityDigest[:16], "icons", "profile", "original"),
		source:    "creator_metadata_import",
		baseName:  "avatar",
		userAgent: "mcmods.cn creator metadata importer",
	})
}

type externalImageMirrorOptions struct {
	projectType string
	category    string
	source      string
	baseName    string
	userAgent   string
}

func (s *Server) mirrorExternalImage(ctx context.Context, sourceURL string, uploaderID int64, options externalImageMirrorOptions) (mirroredExternalImage, error) {
	sourceURL = strings.TrimSpace(sourceURL)
	if sourceURL == "" {
		return mirroredExternalImage{}, nil
	}
	if uploaderID <= 0 {
		return mirroredExternalImage{}, errUnsupportedExternalModIcon
	}
	parsed, err := url.Parse(sourceURL)
	if err != nil || parsed.Scheme != "https" || parsed.User != nil || parsed.Hostname() == "" {
		return mirroredExternalImage{}, iconFailure("PROJECT_IMAGE_INVALID", "url", errUnsupportedExternalModIcon)
	}
	ossClient, ossCfg, err := s.ossClient(ctx)
	objectKey, internal := storedOSSObjectKey(ossCfg, sourceURL)
	if err != nil && !storageDisabled(ossCfg, err) {
		return mirroredExternalImage{}, iconStorageFailure(ossCfg, err)
	}
	if !internal && !allowedIconURL(parsed) {
		return mirroredExternalImage{}, iconFailure("PROJECT_IMAGE_INVALID", "url", errUnsupportedExternalModIcon)
	}
	if err != nil {
		return mirroredExternalImage{}, iconStorageFailure(ossCfg, err)
	}
	if internal {
		if options.projectType != "" {
			upload, err := importedIconFile(ctx, s.db, ossCfg, objectKey, uploaderID, options, false)
			if err != nil {
				return mirroredExternalImage{}, iconBindingFailure(err)
			}
			if upload {
				return mirroredExternalImage{URL: ossStoredObjectURL(ossCfg, objectKey)}, nil
			}
		}
		record, err := loadExternalImageRecord(ctx, s.db, ossCfg, objectKey, options, uploaderID, false)
		if err != nil {
			return mirroredExternalImage{}, iconBindingFailure(err)
		}
		if err = s.verifyActiveImage(ctx, &record, ossClient, ossCfg, objectKey); err != nil {
			return mirroredExternalImage{}, iconFailure("PROJECT_IMAGE_STORAGE_UNAVAILABLE", "verify", err)
		}
		return record.result, nil
	}
	client := &http.Client{
		Timeout: 20 * time.Second,
		CheckRedirect: func(request *http.Request, via []*http.Request) error {
			if len(via) >= 5 || !allowedIconURL(request.URL) {
				return errUnsupportedExternalModIcon
			}
			return nil
		},
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, sourceURL, nil)
	if err != nil {
		return mirroredExternalImage{}, iconFailure("PROJECT_IMAGE_INVALID", "url", err)
	}
	request.Header.Set("Accept", "image/webp,image/png,image/jpeg,image/gif")
	request.Header.Set("User-Agent", options.userAgent)
	response, err := doProviderRequest(client, request)
	if err != nil {
		if errors.Is(err, errUnsupportedExternalModIcon) {
			return mirroredExternalImage{}, iconFailure("PROJECT_IMAGE_INVALID", "redirect", err)
		}
		return mirroredExternalImage{}, iconFailure("PROJECT_IMAGE_FETCH_FAILED", "request", err)
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return mirroredExternalImage{}, iconFailure("PROJECT_IMAGE_FETCH_FAILED", "response", fmt.Errorf("HTTP %d", response.StatusCode))
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, maxExternalModIconBytes+1))
	if err != nil {
		return mirroredExternalImage{}, iconFailure("PROJECT_IMAGE_FETCH_FAILED", "read", err)
	}
	if len(data) == 0 || int64(len(data)) > maxExternalModIconBytes {
		return mirroredExternalImage{}, iconFailure("PROJECT_IMAGE_INVALID", "size", errors.New("external image is empty or too large"))
	}
	image, err := s.storeExternalImage(ctx, ossClient, ossCfg, parsed, options, uploaderID, data)
	var failure *projectIconError
	if err != nil && !errors.As(err, &failure) {
		err = iconFailure("PROJECT_IMAGE_STORAGE_UNAVAILABLE", "store", err)
	}
	return image, err
}

// Record ownership before a conditional upload. A failed transfer leaves a private
// pending receipt; replay verifies any already-written bytes before activating it.
func (s *Server) storeExternalImage(ctx context.Context, client *aliyunoss.Client, cfg ossConfigPayload, sourceURL *url.URL, options externalImageMirrorOptions, uploaderID int64, data []byte) (mirroredExternalImage, error) {
	contentType, extension, err := externalModIconFormat(data)
	if err != nil {
		return mirroredExternalImage{}, iconFailure("PROJECT_IMAGE_INVALID", "decode", err)
	}
	digest := sha256Hex(data)
	objectKey := externalImageObjectKey(ossRoleRoot(cfg, ossPrivate), options, uploaderID, digest, extension)
	originalName := path.Base(sourceURL.Path)
	if originalName == "." || originalName == "/" || originalName == "" {
		originalName = digest + extension
	}
	objectKey, err = s.reserveExternalImage(ctx, cfg, options, uploaderID, digest, extension, objectKey, originalName, contentType, int64(len(data)))
	if err != nil {
		return mirroredExternalImage{}, err
	}
	// Only the receipt claim and final compare-and-set need database locks.
	ioCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	tx, err := s.db.Begin(ioCtx)
	if err != nil {
		return mirroredExternalImage{}, err
	}
	defer tx.Rollback(ioCtx)
	record, err := loadExternalImageRecord(ioCtx, tx, cfg, objectKey, options, uploaderID, true)
	if err != nil {
		return mirroredExternalImage{}, err
	}
	if record.storedSHA256 != digest || record.size != int64(len(data)) || record.contentType != contentType {
		return mirroredExternalImage{}, errUnsupportedExternalModIcon
	}
	if !record.pending {
		if err = tx.Rollback(ioCtx); err != nil {
			return mirroredExternalImage{}, err
		}
		if err = s.verifyActiveImage(ioCtx, &record, client, cfg, objectKey); err != nil {
			return mirroredExternalImage{}, err
		}
		return record.result, nil
	}
	var token string
	err = tx.QueryRow(ioCtx, `update oss_files set mirror_lease=gen_random_uuid(),mirror_deadline=clock_timestamp()+interval '45 seconds'
 where id=$1 and (mirror_deadline is null or mirror_deadline<=clock_timestamp()) returning mirror_lease::text`, record.result.FileInternalID).Scan(&token)
	if err != nil {
		return mirroredExternalImage{}, err
	}
	if err = tx.Commit(ioCtx); err != nil {
		return mirroredExternalImage{}, err
	}
	defer func() {
		if token == "" {
			return
		}
		clean, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		_, _ = s.db.Exec(clean, `update oss_files set mirror_lease=null,mirror_deadline=null where id=$1 and mirror_lease=$2::uuid`, record.result.FileInternalID, token)
	}()
	put, err := client.PutObject(ioCtx, &aliyunoss.PutObjectRequest{CacheControl: aliyunoss.Ptr("private, no-store"),
		Bucket: aliyunoss.Ptr(cfg.Bucket), Key: aliyunoss.Ptr(objectKey),
		ContentType: aliyunoss.Ptr(contentType), ContentLength: aliyunoss.Ptr(int64(len(data))),
		ForbidOverwrite: aliyunoss.Ptr("true"), Body: bytes.NewReader(data),
		Metadata: map[string]string{"sha256": digest, "source-host": strings.ToLower(sourceURL.Hostname())},
	})
	if err != nil {
		var service *aliyunoss.ServiceError
		if !errors.As(err, &service) || service.StatusCode != http.StatusConflict || service.Code != "FileAlreadyExists" {
			return mirroredExternalImage{}, fmt.Errorf("upload external image to OSS: %w", err)
		}
	} else if put != nil && put.VersionId != nil {
		record.version = *put.VersionId
	}
	if err = record.verify(ioCtx, client, cfg, objectKey); err != nil {
		return mirroredExternalImage{}, err
	}
	final, err := s.db.Begin(ioCtx)
	if err != nil {
		return mirroredExternalImage{}, err
	}
	defer final.Rollback(ioCtx)
	if err = s.lockOSSSettingsRevision(ioCtx, final, cfg); err != nil {
		return mirroredExternalImage{}, err
	}
	tag, err := final.Exec(ioCtx, `update oss_files set status='active',scan_status='clean',stored_sha256=sha256,raster_digest=sha256,mirror_version=$3,mirror_lease=null,mirror_deadline=null,updated_at=now()
 where id=$1 and mirror_lease=$2::uuid and mirror_deadline>clock_timestamp() and status='pending' and scan_status='pending'
 and uploader_id=$4 and sha256=$5 and object_key=$6 and bucket=$7 and size_bytes=$8 and content_type=$9`, record.result.FileInternalID, token, record.version, uploaderID, digest, objectKey, cfg.Bucket, record.size, contentType)
	if err != nil {
		return mirroredExternalImage{}, err
	}
	if tag.RowsAffected() != 1 {
		return mirroredExternalImage{}, errUnsupportedExternalModIcon
	}
	tag, err = final.Exec(ioCtx, `update oss_object_deletion_outbox set reason=$3,next_attempt_at=clock_timestamp()+interval '1 day'
 where oss_file_id=$1 and reason=$2 and status='pending' and attempts=0`, record.result.FileInternalID, externalImageExpiryReason, externalAdoptionExpiry)
	if err != nil {
		return mirroredExternalImage{}, err
	}
	if tag.RowsAffected() != 1 {
		return mirroredExternalImage{}, errOSSDeletionLeaseLost
	}
	if err = final.Commit(ioCtx); err != nil {
		return mirroredExternalImage{}, err
	}
	token = ""
	record.result.URL = ossStoredObjectURL(cfg, objectKey)
	return record.result, nil
}

func (s *Server) reserveExternalImage(ctx context.Context, cfg ossConfigPayload, options externalImageMirrorOptions, uploaderID int64, digest, extension, initialKey, name, contentType string, size int64) (string, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback(ctx)
	if err = s.lockOSSSettingsRevision(ctx, tx, cfg); err != nil {
		return "", err
	}
	var key, previousID string
	var expired bool
	err = tx.QueryRow(ctx, `select file.object_key,file.public_id,file.status='deleted' and exists(
        select 1 from oss_object_deletion_outbox where bucket=file.bucket and endpoint=file.endpoint and object_key=file.object_key
        and oss_file_id=file.id and reason in ($7,$8))
        from oss_files file where file.bucket=$1 and file.category=$2 and file.source=$3 and file.uploader_id=$4
        and file.sha256=$5 and file.size_bytes=$6 and file.api_endpoint=$9 and file.region=$10 and file.use_cname=$11 and starts_with(file.object_key,$12) order by file.id desc limit 1`, cfg.Bucket, options.category, options.source, uploaderID, digest, size, externalImageExpiryReason, externalAdoptionExpiry, cfg.Endpoint, cfg.Region, cfg.UseCName, ossRoot(cfg.Prefix)+"/").
		Scan(&key, &previousID, &expired)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		key = initialKey
	case err != nil:
		return "", err
	case expired:
		// Never reuse a key addressed by an old deletion job, even after replay.
		key = strings.TrimSuffix(initialKey, extension) + "-" + previousID + extension
	default:
		return key, nil
	}
	var fileID int64
	err = tx.QueryRow(ctx, `insert into oss_files(bucket,endpoint,region,object_key,category,source,original_name,source_original_name,
        content_type,size_bytes,source_size_bytes,sha256,uploader_id,status,scan_status,api_endpoint,use_cname)
        values($1,$2,$3,$4,$5,$6,$7,$7,$8,$9,$9,$10,$11,'pending','pending',$12,$13)
        on conflict(object_key) do nothing returning id`, cfg.Bucket, cfg.Endpoint, cfg.Region, key, options.category, options.source, name, contentType, size, digest, uploaderID, cfg.Endpoint, cfg.UseCName || isCustomOSSEndpoint(cfg.Endpoint)).Scan(&fileID)
	if errors.Is(err, pgx.ErrNoRows) {
		return key, nil
	}
	if err != nil {
		return "", err
	}
	// Use the existing deletion queue and its due-time index. Failed or
	// interrupted transfers remain private and recoverable for a full day.
	_, err = scheduleOSSUploadExpiry(ctx, tx, cfg, key, externalImageExpiryReason, &fileID)
	if err != nil {
		return "", err
	}
	return key, tx.Commit(ctx)
}

func externalImageObjectKey(prefix string, options externalImageMirrorOptions, uploaderID int64, digest, extension string) string {
	scopedDigest := sha256Hex([]byte(fmt.Sprintf("%d\x00%s\x00%s\x00%s", uploaderID, options.source, options.category, digest)))
	name := normalizeObjectSegment(options.baseName)
	if name == "" {
		name = "image"
	}
	return path.Join(ossObjectPrefix(prefix, options.category), name+"-"+scopedDigest+extension)
}

func externalModIconFormat(data []byte) (string, string, error) {
	contentType := normalizeRasterContentType(http.DetectContentType(data))
	if _, err := validateRasterImageBytes(data, contentType); err != nil {
		return "", "", fmt.Errorf("invalid external mod icon: %w", err)
	}
	switch contentType {
	case "image/png":
		return contentType, ".png", nil
	case "image/jpeg":
		return contentType, ".jpg", nil
	case "image/gif":
		return contentType, ".gif", nil
	case "image/webp":
		return contentType, ".webp", nil
	default:
		return "", "", fmt.Errorf("unsupported external mod icon content type: %s", contentType)
	}
}

type reusableExternalImageRecord struct {
	pending      bool
	version      string
	result       mirroredExternalImage
	contentType  string
	storedSHA256 string
	size         int64
}

func loadExternalImageRecord(ctx context.Context, query revisionQuery, cfg ossConfigPayload, objectKey string, options externalImageMirrorOptions, uploaderID int64, forImport bool) (reusableExternalImageRecord, error) {
	if uploaderID <= 0 || options.source == "" || options.category == "" {
		return reusableExternalImageRecord{}, errUnsupportedExternalModIcon
	}
	statement := `select id,public_id,content_type,sha256,size_bytes,(status='pending'),mirror_version from oss_files
        where object_key=$1 and category=$2 and source=$3 and uploader_id=$4 and bucket=$5 and api_endpoint=$7 and region=$8 and use_cname=$9
          and (status='active' and stored_sha256=sha256 and raster_digest=sha256 and scan_status in ('clean','trusted_generated')
               or $6 and status='pending' and scan_status='pending')
          and lower(split_part(content_type,';',1)) in ('image/png','image/jpeg','image/jpg','image/gif','image/webp')`
	if forImport {
		statement += " for update"
	}
	var record reusableExternalImageRecord
	err := query.QueryRow(ctx, statement, objectKey, options.category, options.source, uploaderID, cfg.Bucket, forImport, cfg.Endpoint, cfg.Region, cfg.UseCName).
		Scan(&record.result.FileInternalID, &record.result.FilePublicID, &record.contentType, &record.storedSHA256, &record.size, &record.pending, &record.version)
	if errors.Is(err, pgx.ErrNoRows) {
		return reusableExternalImageRecord{}, errUnsupportedExternalModIcon
	}
	if err != nil {
		return reusableExternalImageRecord{}, err
	}
	if record.size <= 0 || record.size > maxExternalModIconBytes || normalizeSHA256(record.storedSHA256) == "" {
		return reusableExternalImageRecord{}, errUnsupportedExternalModIcon
	}
	return record, nil
}

func (record *reusableExternalImageRecord) verify(ctx context.Context, client *aliyunoss.Client, cfg ossConfigPayload, objectKey string) error {
	result, err := client.GetObject(ctx, &aliyunoss.GetObjectRequest{Bucket: aliyunoss.Ptr(cfg.Bucket), Key: aliyunoss.Ptr(objectKey)})
	if err != nil {
		return err
	}
	defer result.Body.Close()
	data, err := io.ReadAll(io.LimitReader(result.Body, record.size+1))
	if err != nil {
		return err
	}
	if int64(len(data)) != record.size || sha256Hex(data) != record.storedSHA256 {
		return errUnsupportedExternalModIcon
	}
	if _, err = validateRasterImageBytes(data, record.contentType); err != nil {
		return err
	}
	record.version = ""
	if result.VersionId != nil {
		record.version = *result.VersionId
	}
	record.result.URL = ossStoredObjectURL(cfg, objectKey)
	return nil
}

func ossObjectKeyUnderEndpoint(rawURL, endpoint string) (string, bool) {
	parsedURL, urlErr := url.Parse(strings.TrimSpace(rawURL))
	parsedEndpoint, endpointErr := url.Parse(strings.TrimSpace(endpoint))
	if urlErr != nil || endpointErr != nil || parsedURL.User != nil || parsedURL.Scheme != "https" || parsedEndpoint.Scheme != "https" ||
		!strings.EqualFold(parsedURL.Host, parsedEndpoint.Host) {
		return "", false
	}
	basePath := strings.TrimRight(parsedEndpoint.EscapedPath(), "/")
	escapedPath := parsedURL.EscapedPath()
	if basePath != "" {
		if !strings.HasPrefix(escapedPath, basePath+"/") {
			return "", false
		}
		escapedPath = strings.TrimPrefix(escapedPath, basePath+"/")
	} else {
		escapedPath = strings.TrimPrefix(escapedPath, "/")
	}
	objectKey, err := url.PathUnescape(escapedPath)
	if err != nil || objectKey == "" || strings.HasPrefix(objectKey, "/") || path.Clean(objectKey) != objectKey || strings.Contains(objectKey, `\`) {
		return "", false
	}
	for _, segment := range strings.Split(objectKey, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return "", false
		}
	}
	return objectKey, true
}

func isAllowedExternalModIconHost(host string) bool {
	host = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	return host == "cdn.modrinth.com" || host == "avatars.githubusercontent.com" || host == "raw.githubusercontent.com" || host == "user-images.githubusercontent.com" || host == "forgecdn.net" || strings.HasSuffix(host, ".forgecdn.net")
}

// A successful parent transaction adopts its references. If the caller rolls
// back, expiry remains durable even when the response to COMMIT is lost.
func adoptExternalImages(ctx context.Context, tx pgx.Tx, cfg ossConfigPayload, icon string, authors []modAuthorPayload, uploader int64) error {
	ids := []int64{}
	for _, a := range authors {
		if a.AvatarInternalID != nil {
			ids = append(ids, *a.AvatarInternalID)
		}
	}
	prefix := ossStoredObjectURL(cfg, "")
	key := strings.TrimPrefix(icon, prefix)
	if prefix == "" || key == icon || key == "" {
		key = ""
	}
	if key == "" && len(ids) == 0 {
		return nil
	}
	_, err := tx.Exec(ctx, `delete from oss_object_deletion_outbox o using oss_files f
 where o.oss_file_id=f.id and o.reason=$1 and o.status='pending' and o.attempts=0
 and f.status='active' and f.uploader_id=$2 and f.bucket=$3 and (
 (f.object_key=$4 and $4<>'' and (exists(select from mods where icon_url=$5) or exists(select from modpacks where icon_url=$5)
 or exists(select from simple_projects where icon_url=$5)))
 or (f.id=any($6) and exists(select from creators where avatar_file_id=f.id)))`, externalAdoptionExpiry, uploader, cfg.Bucket, key, icon, ids)
	return err
}

func (s *Server) verifyActiveImage(ctx context.Context, record *reusableExternalImageRecord, client *aliyunoss.Client, cfg ossConfigPayload, key string) error {
	previous := record.version
	if err := record.verify(ctx, client, cfg, key); err != nil {
		return err
	}
	if record.version == previous {
		return nil
	}
	tag, err := s.db.Exec(ctx, `update oss_files set mirror_version=$3 where id=$1 and mirror_version=$2 and status='active'
 and scan_status in ('clean','trusted_generated') and bucket=$4 and object_key=$5 and sha256=$6`, record.result.FileInternalID, previous, record.version, cfg.Bucket, key, record.storedSHA256)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return errUnsupportedExternalModIcon
	}
	return nil
}
