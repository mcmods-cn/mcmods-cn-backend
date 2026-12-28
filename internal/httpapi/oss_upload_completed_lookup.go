package httpapi

import (
	"context"
	"errors"
	"fmt"
	"github.com/jackc/pgx/v5"
	"mime"
	"path/filepath"
	"strings"
	"time"
)

func (s *Server) findCompletedOSSUpload(ctx context.Context, uploaderID int64, req ossCompleteUploadRequest) (int64, map[string]any, bool, error) {
	if uploaderID <= 0 || req.ObjectKey == "" || req.SHA256 == "" || req.Category == "" {
		return 0, nil, false, nil
	}
	objectKeys := []string{req.ObjectKey}
	contentType := req.ContentType
	if contentType == "" {
		contentType = mime.TypeByExtension(strings.ToLower(filepath.Ext(req.OriginalName)))
	}
	if shouldPersistMarkdownImageAsWebP(req.OriginalName, contentType, req.Source, req.Category) {
		objectKeys = append(objectKeys, persistedWebPObjectKey(req.ObjectKey))
	}
	if isModResourceRenderUploadSource(req.Source) {
		objectKeys = append(objectKeys, persistedModResourceRenderObjectKey(req.ObjectKey))
	}
	var internalID, size, sourceSize int64
	var publicID, bucket, endpoint, region, objectKey, category, source, originalName, sourceOriginalName, storedContentType, sha, status, scanStatus string
	var createdAt, updatedAt time.Time
	var storedSHA string
	query := `select id,public_id,bucket,endpoint,region,object_key,category,source,original_name,source_original_name,
			content_type,size_bytes,source_size_bytes,sha256,status,scan_status,created_at,updated_at,stored_sha256
		from oss_files file
		where uploader_id=$1 and category=$2 and source=$3 and sha256=$4 and status='active' and source_hash_verified
		  and (object_key=any($5::text[]) or exists(select 1 from oss_upload_byte_bindings binding
          where binding.file_id=file.id and binding.upload_object_key=any($5::text[])
          and ` + ossByteBindingCurrentFileProofSQL + `))
		  and ($6::bigint <= 0 or coalesce(nullif(source_size_bytes,0),size_bytes)=$6)`
	args := []any{uploaderID, req.Category, req.Source, req.SHA256, objectKeys, req.SizeBytes}
	if c := req.location; c != nil {
		query += ` and bucket=$7 and region=$8 and ` + userFileStorageEndpoint + `=$9`
		args = append(args, c.Bucket, c.Region, c.Endpoint)
	}
	if _, ok := blueprintCoverPublicID(req.Source); ok {
		query += ` and scan_status in ('clean','trusted_generated')
		  and ` + trustedRasterFileSQL + ``
	}
	query += ` order by created_at asc,id asc limit 1`
	err := s.db.QueryRow(ctx, query, args...).
		Scan(&internalID, &publicID, &bucket, &endpoint, &region, &objectKey, &category, &source, &originalName, &sourceOriginalName,
			&storedContentType, &size, &sourceSize, &sha, &status, &scanStatus, &createdAt, &updatedAt, &storedSHA)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil, false, nil
	}
	if err != nil {
		return 0, nil, false, fmt.Errorf("find completed OSS upload: %w", err)
	}
	file := ossFileRecord(publicID, bucket, endpoint, region, objectKey, category, source, originalName, sourceOriginalName,
		storedContentType, size, sourceSize, sha, status, scanStatus, createdAt, updatedAt)
	file["sourceSha256"], file["storedSha256"] = sha, storedSHA
	return internalID, file, true, nil
}

// Hash-based reuse uses the same persisted source/stored proof for ordinary
// uploads and blueprint originals. A legacy boolean is not a byte receipt.
// Callers use the fixed SQL table alias "file"; no request text enters SQL.
const ossByteBindingCurrentFileProofSQL = `binding.status='committed'
          and binding.stored_object_key=file.object_key and binding.bucket=file.bucket
          and binding.region=file.region and binding.use_cname=file.use_cname and binding.endpoint=file.api_endpoint and binding.file_endpoint<>'' and binding.file_endpoint=file.endpoint
          and binding.owner_id=file.uploader_id and binding.logical_category=file.category and binding.source=file.source
          and binding.source_verified_sha256=file.sha256 and binding.source_verified_size_bytes=file.source_size_bytes
          and binding.stored_verified_sha256=file.stored_sha256 and binding.stored_verified_size_bytes=file.size_bytes`
const ossCommittedSourceHashProofSQL = `exists(select 1 from oss_upload_byte_bindings binding
          where binding.file_id=file.id and ` + ossByteBindingCurrentFileProofSQL + `)`

type ossFileHashLookup struct {
	OriginalName, DeclaredType, Scope string
	Location                          *ossConfigPayload
	UploaderID                        *int64
	Category                          string
	Source                            string
	ScanStatuses                      []string
	RequireRaster                     bool
	// RequireTrusted prevents an unscanned upload from becoming a public
	// catalog image merely because its bytes match a later request.
	RequireTrusted                bool
	ExcludePolicyCancelledSources bool
}

func (s *Server) findExistingOSSFileByHashExact(ctx context.Context, sha256 string, sizeBytes int64, lookup ossFileHashLookup) (map[string]any, bool, error) {
	if sha256 == "" || sizeBytes <= 0 || len(lookup.ScanStatuses) == 0 {
		return nil, false, nil
	}
	var size, sourceSize int64
	var id, bucket, endpoint, region, objectKey, category, source, originalName, sourceOriginalName, contentType, sha, status, scanStatus string
	var createdAt, updatedAt time.Time
	var storedSHA string
	query := `select public_id, bucket, endpoint, region, object_key, category, source, original_name, source_original_name, content_type, size_bytes, source_size_bytes, sha256, status, scan_status, created_at, updated_at, stored_sha256
		from oss_files file
		where sha256 = $1 and coalesce(nullif(source_size_bytes, 0), size_bytes) = $2 and status = 'active' and source_hash_verified
		  and scan_status = any($3::text[])
          and ` + ossCommittedSourceHashProofSQL
	args := []any{sha256, sizeBytes, lookup.ScanStatuses}
	if c := lookup.Location; c != nil {
		query += ` and bucket=$4 and region=$5 and ` + userFileStorageEndpoint + `=$6`
		args = append(args, c.Bucket, c.Region, c.Endpoint)
	}
	if lookup.UploaderID != nil {
		args = append(args, *lookup.UploaderID)
		query += fmt.Sprintf(` and uploader_id = $%d`, len(args))
	}
	if lookup.Category != "" {
		args = append(args, lookup.Category)
		query += fmt.Sprintf(` and category = $%d`, len(args))
	}
	if lookup.OriginalName != "" {
		args = append(args, lookup.Scope, lookup.OriginalName, lookup.DeclaredType)
		query += fmt.Sprintf(` and exists(select from oss_upload_intents i join oss_upload_byte_bindings binding on i.object_key=binding.upload_object_key and binding.file_id=file.id where i.state='adopted' and i.scope=$%d and i.original_name=$%d and i.content_type=$%d and i.transform_version=2 and binding.status='committed')`, len(args)-2, len(args)-1, len(args))
	}
	{
		args = append(args, lookup.Source)
		query += fmt.Sprintf(` and source = $%d`, len(args))
	}
	if lookup.ExcludePolicyCancelledSources {
		query += ` and not exists(select 1 from catalog_import_packages package
			join catalog_import_jobs job on job.package_id=package.id
			where package.archive_file_id=file.id
			  and job.status='cancelled' and right(job.error_code,18)='_reupload_required')`
	}
	if lookup.RequireTrusted {
		query += ` and scan_status in ('clean','trusted_generated')`
	}
	if lookup.RequireRaster {
		query += ` and ` + trustedRasterFileSQL + ``
	}
	query += ` order by created_at asc,id asc limit 1`
	err := s.db.QueryRow(ctx, query, args...).Scan(&id, &bucket, &endpoint, &region, &objectKey, &category, &source, &originalName, &sourceOriginalName, &contentType, &size, &sourceSize, &sha, &status, &scanStatus, &createdAt, &updatedAt, &storedSHA)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("find existing OSS file by hash: %w", err)
	}
	file := ossFileRecord(id, bucket, endpoint, region, objectKey, category, source, originalName, sourceOriginalName, contentType, size, sourceSize, sha, status, scanStatus, createdAt, updatedAt)
	file["sourceSha256"], file["storedSha256"] = sha, storedSHA
	return file, true, nil
}
