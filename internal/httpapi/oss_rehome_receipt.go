package httpapi

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strings"
	"time"

	aliyunoss "github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss"
	"github.com/jackc/pgx/v5"
)

// Restore only an identified old gallery copy with the original receipt and
// matching source/stored content. No legacy hash marker can establish this.
func (s *Server) restoreGalleryReceipt(ctx context.Context, cfg ossConfigPayload, fileID int64, movedKey, movedCategory string) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if _, err = tx.Exec(ctx, `select id from oss_files where id=$1 for update`, fileID); err != nil {
		return err
	}
	original := cfg
	var b ossUploadByteBinding
	var category, sourceSHA, storedSHA, fileData string
	var bindingData []byte
	var sourceSize, storedSize int64
	err = tx.QueryRow(ctx, `select b.id::text,b.upload_object_key,b.sealed_source_key,b.stored_object_key,b.logical_category,
		b.source_verified_sha256,b.stored_verified_sha256,b.source_verified_size_bytes,b.stored_verified_size_bytes,
		b.bucket,b.endpoint,b.region,b.use_cname,to_jsonb(f)::text,to_jsonb(b)-array['repair_token','repair_until']::text[]
		from oss_upload_byte_bindings b join oss_files f on f.id=b.file_id
		where f.id=$1 and f.object_key=$2 and f.category=$3 and f.status='active'
		and b.status='committed' and b.bucket=f.bucket and b.file_endpoint=f.endpoint
		and b.owner_id=f.uploader_id and b.source=f.source and b.source_verified_sha256=f.sha256
		and b.stored_verified_sha256=f.stored_sha256 and b.source_verified_size_bytes=f.source_size_bytes
		and b.stored_verified_size_bytes=f.size_bytes for update of b,f`, fileID, movedKey, movedCategory).Scan(
		&b.ID, &b.UploadKey, &b.SourceKey, &b.StoredKey, &category, &sourceSHA, &storedSHA, &sourceSize, &storedSize,
		&cfg.Bucket, &cfg.Endpoint, &cfg.Region, &cfg.UseCName, &fileData, &bindingData)
	if errors.Is(err, pgx.ErrNoRows) {
		var moved bool
		if err = tx.QueryRow(ctx, `select exists(select 1 from oss_files where id=$1 and object_key=$2 and status='active')`, fileID, movedKey).Scan(&moved); err != nil {
			return err
		}
		if moved {
			return errors.New("historical gallery metadata does not match its receipt")
		}
		return nil
	}
	if err != nil {
		return err
	}
	if !ownedOSSByteBindingCandidate(&b, b.SourceKey) || !ownedOSSByteBindingCandidate(&b, b.StoredKey) {
		return errors.New("invalid sealed gallery receipt")
	}
	// A prior worker may already have started deleting the old sealed key.
	// Never start a restoration during a remote deletion or after an
	// unacknowledged failure. The repair lease excludes future deletion.
	var blocked bool
	err = tx.QueryRow(ctx, `select remote_started_at is not null and status<>'completed' from oss_object_deletion_outbox
	where bucket=$1 and endpoint=$2 and object_key=$3 and reason='mod-gallery-rehome' for update`, cfg.Bucket, cfg.Endpoint, b.StoredKey).Scan(&blocked)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if blocked {
		return errOSSDeleteReferenced
	}
	if !fileMatchesConfig(original, cfg.Bucket, cfg.Endpoint, cfg.Region) || original.UseCName != cfg.UseCName {
		return errOSSDeletionCredentialsUnavailable
	}
	token := newExportID()
	tag, err := tx.Exec(ctx, `update oss_upload_byte_bindings set repair_token=$2,repair_until=clock_timestamp()+interval '45 minutes' where id=$1::uuid and (repair_until is null or repair_until<=clock_timestamp())`, b.ID, token)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return errOSSDeleteReferenced
	}
	if err = tx.Commit(ctx); err != nil {
		return err
	}
	defer func() {
		release, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		_, _ = s.db.Exec(release, `update oss_upload_byte_bindings set repair_token='',repair_until=null where id=$1::uuid and repair_token=$2`, b.ID, token)
	}()
	if job, ok := ctx.Value(rehomeClaimKey{}).(ossRehomeJob); ok {
		if err = checkRehomeGeneration(ctx, s.db, job.ModID); err != nil {
			return err
		}
	}
	client := newOSSClient(cfg, cfg.Endpoint, cfg.UseCName || isCustomOSSEndpoint(cfg.Endpoint))
	if err = restoreVerifiedGalleryBytes(ctx, client, cfg, movedKey, b.StoredKey, storedSize, storedSHA); err != nil {
		return err
	}
	if b.SourceKey != b.StoredKey {
		if err = restoreVerifiedGalleryBytes(ctx, client, cfg, b.UploadKey, b.SourceKey, sourceSize, sourceSHA); err != nil {
			return err
		}
	} else if sourceSize != storedSize || sourceSHA != storedSHA {
		return errors.New("single gallery object has conflicting source and stored receipts")
	}
	tx, err = s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err = s.lockOSSSettingsRevision(ctx, tx, original); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `select id from oss_files where id=$1 for update`, fileID); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `select id from oss_upload_byte_bindings where id=$1::uuid for update`, b.ID); err != nil {
		return err
	}
	var live bool
	if err = tx.QueryRow(ctx, `select true from oss_upload_byte_bindings b join oss_files f on f.id=b.file_id where b.id=$1::uuid and b.repair_token=$2 and b.repair_until>clock_timestamp() and to_jsonb(f)=$3::jsonb and to_jsonb(b)-array['repair_token','repair_until']::text[]=$4::jsonb for update of b,f`, b.ID, token, fileData, bindingData).Scan(&live); err != nil {
		return err
	}
	if job, ok := ctx.Value(rehomeClaimKey{}).(ossRehomeJob); ok {
		if err = checkRehomeGeneration(ctx, tx, job.ModID); err != nil {
			return err
		}
	}
	// Only this verified reconstruction can re-open a retired sealed key.
	if _, err = tx.Exec(ctx, `update oss_object_deletion_outbox set remote_started_at=null,outcome='restored',deleted_at=null,restored_at=clock_timestamp(),restoration_generation=restoration_generation+1
	where bucket=$1 and endpoint=$2 and object_key=$3 and reason='mod-gallery-rehome' and status='completed'`, cfg.Bucket, cfg.Endpoint, b.StoredKey); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `update oss_files set object_key=$2,category=$3,updated_at=now() where id=$1`, fileID, b.StoredKey, category); err != nil {
		return err
	}
	if err = enqueueOSSObjectDeletionTx(ctx, tx, ossDeletionTarget{Bucket: cfg.Bucket, Endpoint: cfg.Endpoint, Region: cfg.Region, UseCName: cfg.UseCName, ObjectKey: movedKey, Reason: "restored-gallery-receipt"}); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func restoreVerifiedGalleryBytes(ctx context.Context, client *aliyunoss.Client, cfg ossConfigPayload, fallback, sealed string, size int64, sha string) error {
	err := verifyOSSUploadedSourceBytes(ctx, client, cfg, sealed, size, sha)
	if err == nil || !isOSSRawObjectAbsent(err) {
		return err
	}
	if err = verifyOSSUploadedSourceBytes(ctx, client, cfg, fallback, size, sha); err != nil {
		return fmt.Errorf("verify gallery restoration source: %w", err)
	}
	head, err := client.HeadObject(ctx, &aliyunoss.HeadObjectRequest{Bucket: aliyunoss.Ptr(cfg.Bucket), Key: aliyunoss.Ptr(fallback)})
	if err != nil {
		return err
	}
	if err = copyOSSUploadToSealedKey(ctx, client, cfg, fallback, sealed, head); err != nil {
		return err
	}
	return verifyOSSUploadedSourceBytes(ctx, client, cfg, sealed, size, sha)
}

// Only the old application-generated gallery destination encodes both the
// project route and the registered file identity. A storage prefix can change.
func historicalGalleryObject(key, category, filePublicID string) bool {
	parts := strings.Split(category, "/")
	if len(parts) != 7 || !validCatalogPublicID(parts[2]) || !validCatalogPublicID(filePublicID) ||
		category != ossProjectTextCategory("mod", parts[2], parts[2], "gallery") || isOSSSealedObjectKey(key) {
		return false
	}
	extension := path.Ext(key)
	return extension == strings.ToLower(extension) && strings.HasSuffix(key, "/"+path.Join(category, "by-file", filePublicID+extension))
}

// The ordinary gallery deletion can run before the original upload grant
// expires. Re-establish the historical tombstone's identity while its old
// copy can still be verified. The raw worker then uses its usual proof,
// lease, capability, reference and byte checks.
func (worker *OSSDeletionWorker) restoreDeletedGalleryReceipt(ctx context.Context, job ossDeletionJob, cfg ossConfigPayload) error {
	if job.FileID == nil || (job.RawUploadBindingID == nil && !strings.Contains(job.ObjectKey, "/gallery/by-file/")) ||
		!cfg.Enabled || cfg.AccessKeyID == "" || cfg.AccessKeySecret == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	tx, err := worker.server.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var leaseID int64
	if err = tx.QueryRow(ctx, `select id from oss_files where id=$1 for update`, *job.FileID).Scan(&leaseID); err != nil {
		return err
	}
	original := cfg
	var b ossUploadByteBinding
	var moved, category, publicID, originalCategory, storedSHA string
	var storedSize int64
	err = tx.QueryRow(ctx, `select b.id::text,b.sealed_source_key,b.stored_object_key,b.logical_category,
		b.bucket,b.endpoint,b.region,b.use_cname,b.stored_verified_sha256,b.stored_verified_size_bytes,f.object_key,f.category,f.public_id
		from oss_upload_byte_bindings b join oss_files f on f.id=b.file_id
		where f.id=$1 and f.status='deleted' and b.status='committed' and b.stored_object_key<>f.object_key
		and b.owner_id=f.uploader_id and b.source=f.source and b.bucket=f.bucket and b.file_endpoint=f.endpoint and b.file_endpoint<>''
		and b.source_verified_sha256=f.sha256 and b.source_verified_size_bytes=f.source_size_bytes
		and b.stored_verified_sha256=f.stored_sha256 and b.stored_verified_size_bytes=f.size_bytes
		and (($2::uuid is null and f.object_key=$3) or (b.id=$2::uuid and b.upload_object_key=$3))
		and exists(select 1 from oss_object_deletion_outbox move where move.bucket=b.bucket and move.endpoint=b.endpoint
			and move.object_key=b.stored_object_key and move.reason='mod-gallery-rehome' and move.oss_file_id is null and move.raw_upload_binding_id is null)
		and exists(select 1 from oss_object_deletion_outbox deletion where deletion.bucket=f.bucket and deletion.endpoint=f.endpoint
			and deletion.object_key=f.object_key and deletion.oss_file_id=f.id and deletion.raw_upload_binding_id is null)
		and not exists(select 1 from oss_files other where other.id<>f.id and other.object_key=b.stored_object_key)
		for update of b,f`, *job.FileID, job.RawUploadBindingID, job.ObjectKey).
		Scan(&b.ID, &b.SourceKey, &b.StoredKey, &originalCategory, &cfg.Bucket, &cfg.Endpoint, &cfg.Region, &cfg.UseCName,
			&storedSHA, &storedSize, &moved, &category, &publicID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	err = tx.QueryRow(ctx, `select id from oss_object_deletion_outbox where id=$1 and status='processing'
		and locked_by=$2 and oss_file_id=$3 and object_key=$4 and bucket=$5 and endpoint=$6
		and coalesce(raw_upload_binding_id,legacy_source_binding_id) is not distinct from $7::uuid for update`,
		job.ID, job.LockToken, *job.FileID, job.ObjectKey, job.Bucket, job.Endpoint, job.RawUploadBindingID).Scan(&leaseID)
	if errors.Is(err, pgx.ErrNoRows) {
		return errOSSDeletionLeaseLost
	}
	if err != nil {
		return err
	}
	if !historicalGalleryObject(moved, category, publicID) || !ownedOSSByteBindingCandidate(&b, b.SourceKey) || !ownedOSSByteBindingCandidate(&b, b.StoredKey) {
		return nil
	}
	if _, err = requireOSSRawDeletionLeaseTx(ctx, tx, job); err != nil {
		return err
	}
	if !fileMatchesConfig(original, cfg.Bucket, cfg.Endpoint, cfg.Region) || original.UseCName != cfg.UseCName {
		return errOSSDeletionCredentialsUnavailable
	}
	var snapshot string
	if err = tx.QueryRow(ctx, `select jsonb_build_array(to_jsonb(f),to_jsonb(b))::text from oss_files f join oss_upload_byte_bindings b on b.file_id=f.id where b.id=$1::uuid`, b.ID).Scan(&snapshot); err != nil {
		return err
	}
	if err = tx.Commit(ctx); err != nil {
		return err
	}
	client := newOSSClient(cfg, cfg.Endpoint, cfg.UseCName || isCustomOSSEndpoint(cfg.Endpoint))
	err = verifyOSSUploadedSourceBytes(ctx, client, cfg, moved, storedSize, storedSHA)
	if isOSSRawObjectAbsent(err) {
		// A prior gallery worker may have removed either physical copy first.
		err = verifyOSSUploadedSourceBytes(ctx, client, cfg, b.StoredKey, storedSize, storedSHA)
	}
	if err != nil {
		// Missing or changed copies are not proof of retirement. Persist
		// the same hold as any other unverifiable terminal receipt.
		if job.RawUploadBindingID != nil && (errors.Is(err, errOSSByteMismatch) || isOSSRawObjectAbsent(err)) {
			hold, beginErr := worker.server.db.Begin(ctx)
			if beginErr != nil {
				return beginErr
			}
			defer hold.Rollback(ctx)
			return deferOSSRawDeletionTx(ctx, hold, job, "raw_terminal_proof_unknown", nil)
		}
		return fmt.Errorf("hold gallery deletion until verified repair: %w", err)
	}
	tx, err = worker.server.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err = tx.QueryRow(ctx, `select id from oss_files where id=$1 for update`, *job.FileID).Scan(&leaseID); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `select id from oss_upload_byte_bindings where id=$1::uuid for update`, b.ID); err != nil {
		return err
	}
	if err = tx.QueryRow(ctx, `select q.id from oss_object_deletion_outbox q join oss_files f on f.id=q.oss_file_id join oss_upload_byte_bindings b on b.file_id=f.id where q.id=$1 and b.id=$2::uuid and jsonb_build_array(to_jsonb(f),to_jsonb(b))=$3::jsonb for update of q,b,f`, job.ID, b.ID, snapshot).Scan(&leaseID); err != nil {
		return err
	}
	if _, err = requireOSSRawDeletionLeaseTx(ctx, tx, job); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `update oss_files set object_key=$2,category=$3,updated_at=now() where id=$1 and status='deleted'`,
		*job.FileID, b.StoredKey, originalCategory); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
