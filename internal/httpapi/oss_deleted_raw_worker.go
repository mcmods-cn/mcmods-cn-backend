package httpapi

import (
	"context"
	"errors"
	"fmt"
	"time"

	aliyunoss "github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss"
	"github.com/jackc/pgx/v5"
)

var errOSSRawDeletionDeferred = errors.New("original upload cleanup has a durable hold")

type ossDeletedRawProof struct {
	BindingID   string
	FileID      int64
	Owner       int64
	SourceSHA   string
	SourceSize  int64
	StoredKey   string
	RetainedKey string
	Active      bool
}

// A hold is an eligibility state, not a failed provider operation. In
// particular a still-live grant must not exhaust the ordinary retry budget.
func deferOSSRawDeletionTx(ctx context.Context, tx pgx.Tx, job ossDeletionJob, reason string, next *time.Time) error {
	if _, err := requireOSSRawDeletionLeaseTx(ctx, tx, job); err != nil {
		return err
	}
	var tagRows int64
	tag, err := tx.Exec(ctx, `update oss_object_deletion_outbox set status='pending',attempts=greatest(attempts-1,0),next_attempt_at=coalesce($3::timestamptz,clock_timestamp()+interval '1 hour'),locked_at=null,locked_by='',last_error='',failure_class='',raw_hold_reason=$4,updated_at=clock_timestamp() where id=$1 and status='processing' and locked_by=$2 and locked_at+make_interval(secs=>$5)>clock_timestamp()`, job.ID, job.LockToken, next, reason, int(ossDeletionLeaseTimeout/time.Second))
	if err == nil {
		tagRows = tag.RowsAffected()
	}
	if err != nil {
		return err
	}
	if tagRows != 1 {
		return errOSSDeletionLeaseLost
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	return errOSSRawDeletionDeferred
}

// Lock the queue lease, original key and exact immutable receipt/file identity.
// This uses the existing terminal-file deletion policy: historical package and
// audit rows remain, while genuinely active sharing/attempts keep a HOLD.
func lockOSSDeletedRawProof(ctx context.Context, tx pgx.Tx, job ossDeletionJob) (ossDeletedRawProof, error) {
	var proof ossDeletedRawProof
	if job.RawUploadBindingID == nil || job.FileID == nil || job.ObjectKey == "" || isOSSSealedObjectKey(job.ObjectKey) {
		return proof, errOSSDeletionTargetIncomplete
	}
	cfg := ossConfigPayload{Bucket: job.Bucket, Endpoint: job.Endpoint}
	if err := lockOSSOriginalUploadKeyTx(ctx, tx, cfg, job.ObjectKey); err != nil {
		return proof, err
	}
	// Same file -> binding -> queue order as tombstone.
	if _, e := tx.Exec(ctx, `select id from oss_files where id=$1 for update`, *job.FileID); e != nil {
		return proof, e
	}
	if _, e := tx.Exec(ctx, `select id from oss_upload_byte_bindings where id=$1 for update`, *job.RawUploadBindingID); e != nil {
		return proof, e
	}
	var live bool
	if err := tx.QueryRow(ctx, `select true from oss_object_deletion_outbox where id=$1 and status='processing' and locked_by=$2 and coalesce(raw_upload_binding_id,legacy_source_binding_id)=$3::uuid and oss_file_id=$4 and bucket=$5 and endpoint=$6 and object_key=$7 for update`, job.ID, job.LockToken, *job.RawUploadBindingID, *job.FileID, job.Bucket, job.Endpoint, job.ObjectKey).Scan(&live); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return proof, errOSSDeletionLeaseLost
		}
		return proof, err
	}
	var status string
	var exact, missingOwner bool
	err := tx.QueryRow(ctx, `select binding.id::text,binding.file_id,binding.owner_id,
 case when role.stored then binding.stored_verified_sha256 else binding.source_verified_sha256 end,
 case when role.stored then binding.stored_verified_size_bytes else binding.source_verified_size_bytes end,binding.stored_object_key,file.status,case when role.stored then binding.stored_object_key else binding.sealed_source_key end,
 coalesce(file.status='active' and file.source_hash_verified and binding.created_at<=clock_timestamp()-interval '7 days'
 and exists(select from oss_raw_retirements r where r.binding_id=binding.id and r.object_key=$5 and r.action_id is null),false),
 coalesce(binding.status='committed' and binding.bucket=$3 and binding.endpoint=$4 and (binding.upload_object_key=$5 or role.legacy)
 and binding.file_endpoint<>'' and file.bucket=binding.bucket and file.endpoint=binding.file_endpoint
 and file.object_key=binding.stored_object_key and file.uploader_id=binding.owner_id
 and file.category=binding.logical_category and file.source=binding.source
 and file.sha256=binding.source_verified_sha256 and file.source_size_bytes=binding.source_verified_size_bytes
 and file.stored_sha256=binding.stored_verified_sha256 and file.size_bytes=binding.stored_verified_size_bytes,false),file.uploader_id is null
 from oss_upload_byte_bindings binding join oss_files file on file.id=binding.file_id
 cross join lateral(select binding.raw_role='stored' and binding.upload_object_key=$5 stored,
 binding.raw_role='stored' and exists(select from oss_upload_maintenance_actions a where a.operation='promote' and a.state='promoted'
 and a.binding_id=binding.id and a.file_id=binding.file_id and a.bucket=binding.bucket and a.endpoint=binding.endpoint
 and a.target_key=binding.upload_object_key and a.source_key=$5 and a.source_key<>a.target_key) legacy) role
 where binding.id=$1::uuid and binding.file_id=$2 for update of binding,file`, *job.RawUploadBindingID, *job.FileID, job.Bucket, job.Endpoint, job.ObjectKey).
		Scan(&proof.BindingID, &proof.FileID, &proof.Owner, &proof.SourceSHA, &proof.SourceSize, &proof.StoredKey, &status, &proof.RetainedKey, &proof.Active, &exact, &missingOwner)
	if errors.Is(err, pgx.ErrNoRows) {
		return proof, deferOSSRawDeletionTx(ctx, tx, job, "raw_receipt_unknown", nil)
	}
	if err != nil {
		return proof, err
	}
	if _, err := requireOSSRawDeletionLeaseTx(ctx, tx, job); err != nil {
		return proof, err
	}
	if missingOwner {
		return proof, deferOSSRawDeletionTx(ctx, tx, job, "raw_owner_missing", nil)
	}
	if (status != "deleted" && !proof.Active) || !exact || proof.SourceSize <= 0 || proof.SourceSize > maxOSSUploadBytes || normalizeSHA256(proof.SourceSHA) != proof.SourceSHA || proof.SourceSHA == "" {
		return proof, deferOSSRawDeletionTx(ctx, tx, job, "raw_terminal_proof_unknown", nil)
	}
	var expiry *time.Time
	if err := tx.QueryRow(ctx, `select max(max_expires_at) from oss_upload_capabilities where bucket=$1 and endpoint=$2 and object_key=$3`, job.Bucket, job.Endpoint, job.ObjectKey).Scan(&expiry); err != nil {
		return proof, err
	}
	if expiry == nil {
		return proof, deferOSSRawDeletionTx(ctx, tx, job, "raw_capability_unknown", nil)
	}
	// Evaluate a new database clock statement after every advisory/row wait.
	var expired bool
	if err := tx.QueryRow(ctx, `select clock_timestamp()>$1::timestamptz+interval '1 second'`, *expiry).Scan(&expired); err != nil {
		return proof, err
	}
	if !expired {
		next := expiry.Add(time.Second)
		return proof, deferOSSRawDeletionTx(ctx, tx, job, "raw_capability_live", &next)
	}
	var shared, preparing, unsettled bool
	if err := tx.QueryRow(ctx, `select exists(select 1 from oss_files where object_key=$1 and status<>'deleted'),exists(select 1 from oss_upload_byte_bindings binding where binding.bucket=$2 and binding.endpoint=$3 and binding.upload_object_key=$1 and binding.status='preparing' and binding.lease_expires_at>clock_timestamp()),exists(select 1 from oss_multipart_sessions where bucket=$2 and endpoint=$3 and object_key=$1 and status not in ('completed','aborted'))`, job.ObjectKey, job.Bucket, job.Endpoint).Scan(&shared, &preparing, &unsettled); err != nil {
		return proof, err
	}
	if shared || preparing || unsettled {
		return proof, deferOSSRawDeletionTx(ctx, tx, job, "raw_active_reference_or_attempt", nil)
	}
	var activeReceipt bool
	if err := tx.QueryRow(ctx, `select exists(select 1 from oss_upload_byte_bindings binding join oss_files file on file.id=binding.file_id where binding.id<>$1::uuid and binding.status='committed' and file.status<>'deleted' and ((binding.bucket=$2 and binding.endpoint=$3 and binding.upload_object_key=$4) or binding.sealed_source_key=$4 or binding.stored_object_key=$4))`, proof.BindingID, job.Bucket, job.Endpoint, job.ObjectKey).Scan(&activeReceipt); err != nil {
		return proof, err
	}
	activeJob, err := catalogImportSourceHasActiveJob(ctx, tx, proof.FileID)
	if err != nil {
		return proof, err
	}
	var pendingProof bool
	if err := tx.QueryRow(ctx, `select exists(select 1 from creator_claim_attachments a join creator_claims claim on claim.id=a.claim_id where a.oss_file_id=$1 and claim.status='pending') or exists(select 1 from minecraft_server_proof_files proof join minecraft_servers server on server.id=proof.server_id where proof.oss_file_id=$1 and server.review_status='pending') or exists(select 1 from project_editor_application_attachments a join project_editor_applications application on application.id=a.application_id where a.oss_file_id=$1 and application.status='pending')`, proof.FileID).Scan(&pendingProof); err != nil {
		return proof, err
	}
	if activeReceipt || activeJob || pendingProof {
		return proof, deferOSSRawDeletionTx(ctx, tx, job, "raw_active_business_reference", nil)
	}
	return proof, nil
}

func isOSSRawObjectAbsent(err error) bool {
	var failure *aliyunoss.ServiceError
	return errors.As(err, &failure) && failure.StatusCode == 404 && failure.Code == "NoSuchKey"
}

func (worker *OSSDeletionWorker) deleteOriginalUpload(ctx context.Context, job ossDeletionJob, cfg ossConfigPayload) error {
	if !cfg.Enabled || cfg.AccessKeyID == "" || cfg.AccessKeySecret == "" {
		return errOSSDeletionCredentialsUnavailable
	}
	if job.Bucket == "" || job.Endpoint == "" || job.Region == "" {
		return errOSSDeletionTargetIncomplete
	}
	ctx, cancel := context.WithTimeout(ctx, 2*ossReadBudget(maxOSSUploadBytes)+time.Minute)
	defer cancel()
	initial, err := worker.server.db.Begin(ctx)
	if err != nil {
		return err
	}
	proof, err := lockOSSDeletedRawProof(ctx, initial, job)
	var remaining time.Duration
	if err == nil {
		remaining, err = requireOSSRawDeletionLeaseTx(ctx, initial, job)
	}
	_ = initial.Rollback(ctx)
	if err != nil {
		return err
	}
	cfg.Bucket, cfg.Endpoint, cfg.Region = job.Bucket, job.Endpoint, job.Region
	client := newOSSClient(cfg, cfg.Endpoint, job.UseCName || isCustomOSSEndpoint(cfg.Endpoint))
	// Hash through the actual provider before the final critical section; do not
	// retain a database connection during a potentially large streaming read.
	budget := ossReadBudget(proof.SourceSize)
	if proof.Active {
		budget *= 2
	}
	readCtx, readCancel := context.WithTimeout(ctx, budget)
	err = withOSSLeaseRenewal(readCtx, min(remaining/4, time.Minute), func(c context.Context) error {
		tag, e := worker.server.db.Exec(c, `with locked as materialized(select id,locked_at from oss_object_deletion_outbox where id=$1 and locked_by=$2 and status='processing' for update)
 update oss_object_deletion_outbox set locked_at=clock_timestamp() where id=(select id from locked where locked_at+make_interval(secs=>$3)>clock_timestamp())`, job.ID, job.LockToken, int(ossDeletionLeaseTimeout/time.Second))
		if e == nil && tag.RowsAffected() != 1 {
			return errOSSDeletionLeaseLost
		}
		return e
	}, func(c context.Context) error {
		if proof.Active {
			if !isOSSSealedObjectKey(proof.RetainedKey) {
				return errOSSDeletionTargetIncomplete
			}
			if err := verifyOSSUploadedSourceBytes(c, client, cfg, proof.RetainedKey, proof.SourceSize, proof.SourceSHA); err != nil {
				// Missing retained bytes can never prove absence of the raw key.
				return fmt.Errorf("retained sealed bytes unavailable: %v", err)
			}
		}
		return verifyOSSUploadedSourceBytes(c, client, cfg, job.ObjectKey, proof.SourceSize, proof.SourceSHA)
	})
	readCancel()
	if err != nil && !isOSSRawObjectAbsent(err) {
		return fmt.Errorf("verify terminal original input: %w", err)
	}
	final, err := worker.server.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer final.Rollback(ctx)
	current, err := lockOSSDeletedRawProof(ctx, final, job)
	if err != nil {
		return err
	}
	if current != proof {
		return deferOSSRawDeletionTx(ctx, final, job, "raw_terminal_proof_changed", nil)
	}
	remaining, err = requireOSSRawDeletionLeaseTx(ctx, final, job)
	if err != nil {
		return err
	}
	// Commit an irreversible exact-key fence before any more network IO.
	if err = markRawRetired(ctx, final, job.ObjectKey, proof.BindingID, nil); err != nil {
		return err
	}
	if _, err = requireOSSRawDeletionLeaseTx(ctx, final, job); err != nil {
		return err
	}
	if _, err = final.Exec(ctx, `update oss_object_deletion_outbox set remote_started_at=coalesce(remote_started_at,clock_timestamp()) where id=$1`, job.ID); err != nil {
		return err
	}
	if err = final.Commit(ctx); err != nil {
		return err
	}
	providerCtx, providerCancel := context.WithTimeout(ctx, min(30*time.Second, remaining))
	defer providerCancel()
	if err = requireUnversioned(providerCtx, client, job.Bucket); err != nil {
		return err
	}
	absentMultipart, err := ossDeletedRawMultipartAbsent(providerCtx, client, job.Bucket, job.ObjectKey)
	if err != nil {
		return err
	}
	if !absentMultipart {
		return errOSSDeleteReferenced
	}
	return deleteVerifiedOSSObject(providerCtx, client, job.Bucket, job.ObjectKey)
}

func deleteVerifiedOSSObject(ctx context.Context, client *aliyunoss.Client, bucket, key string) error {
	if !validOSSKey(key) {
		return errInvalidCandidateKey
	}
	result, err := client.DeleteObject(ctx, &aliyunoss.DeleteObjectRequest{Bucket: &bucket, Key: &key})
	if err != nil {
		return err
	}
	// A marker can also return NoSuchKey on GET. Reject a policy change
	// between the version check and DELETE before recording removal.
	if result == nil || result.DeleteMarker || result.VersionId != nil && *result.VersionId != "" {
		return lifecycleViolation("versioned")
	}
	return confirmOSSAbsent(ctx, client, bucket, key)
}

func confirmOSSAbsent(ctx context.Context, client *aliyunoss.Client, bucket, key string) error {
	res, err := client.GetObject(ctx, &aliyunoss.GetObjectRequest{Bucket: &bucket, Key: &key})
	if res != nil && res.Body != nil {
		_ = res.Body.Close()
	}
	if isOSSRawObjectAbsent(err) {
		return nil
	}
	if err != nil {
		return err
	}
	return errors.New("OSS object still present")
}

// The caller already owns this queue row. Evaluate the current database clock
// in a new statement after all row/key waits, not in a pre-lock WHERE clause.
func requireOSSRawDeletionLeaseTx(ctx context.Context, tx pgx.Tx, job ossDeletionJob) (time.Duration, error) {
	var owned bool
	var seconds float64
	err := tx.QueryRow(ctx, `select status='processing' and locked_by=$2,coalesce(extract(epoch from(locked_at+make_interval(secs=>$3)-clock_timestamp())),0)::double precision from oss_object_deletion_outbox where id=$1`, job.ID, job.LockToken, int(ossDeletionLeaseTimeout/time.Second)).Scan(&owned, &seconds)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && (!owned || seconds <= 0) {
		return 0, errOSSDeletionLeaseLost
	}
	if err != nil {
		return 0, err
	}
	return time.Duration(seconds * float64(time.Second)), nil
}

func (worker *OSSDeletionWorker) completeOriginalUpload(ctx context.Context, job ossDeletionJob) error {
	tx, err := worker.server.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var id int64
	err = tx.QueryRow(ctx, `select id from oss_object_deletion_outbox where id=$1 and status='processing' and locked_by=$2 and object_key=$3 and bucket=$4 and endpoint=$5 and coalesce(raw_upload_binding_id,legacy_source_binding_id)=$6::uuid and remote_started_at is not null for update`, job.ID, job.LockToken, job.ObjectKey, job.Bucket, job.Endpoint, job.RawUploadBindingID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return errOSSDeletionLeaseLost
	}
	if err != nil {
		return err
	}
	if _, err = requireOSSRawDeletionLeaseTx(ctx, tx, job); err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, `update oss_object_deletion_outbox set status='completed',outcome='removed',deleted_at=clock_timestamp(),dead_at=null,locked_at=null,locked_by='',last_error='',failure_class='',raw_hold_reason='',updated_at=clock_timestamp() where id=$1 and status='processing' and locked_by=$2 and locked_at+make_interval(secs=>$3)>clock_timestamp()`, job.ID, job.LockToken, int(ossDeletionLeaseTimeout/time.Second))
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return errOSSDeletionLeaseLost
	}
	if _, err = tx.Exec(ctx, `update oss_raw_retirements set removed_at=clock_timestamp() where binding_id=$1::uuid and object_key=$2`, job.RawUploadBindingID, job.ObjectKey); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// An object HEAD404 alone does not prove that a later multipart completion
// cannot recreate it. Never abort an unrecognized upload or widen a prefix to
// object ownership: retain the intent if an exact-key upload or an incomplete
// bounded listing remains. The normal completed-session path lists no upload.
func ossDeletedRawMultipartAbsent(ctx context.Context, client *aliyunoss.Client, bucket, key string) (bool, error) {
	var keyMarker, uploadMarker string
	for range 4 {
		result, err := client.ListMultipartUploads(ctx, &aliyunoss.ListMultipartUploadsRequest{Bucket: aliyunoss.Ptr(bucket), Prefix: aliyunoss.Ptr(key), KeyMarker: aliyunoss.Ptr(keyMarker), UploadIdMarker: aliyunoss.Ptr(uploadMarker), MaxUploads: 32})
		if err != nil {
			return false, err
		}
		for _, upload := range result.Uploads {
			if aliyunoss.ToString(upload.Key) == key {
				return false, nil
			}
		}
		if !result.IsTruncated {
			return true, nil
		}
		nextKey, nextUpload := aliyunoss.ToString(result.NextKeyMarker), aliyunoss.ToString(result.NextUploadIdMarker)
		if nextKey == "" || (nextKey == keyMarker && nextUpload == uploadMarker) {
			return false, nil
		}
		keyMarker, uploadMarker = nextKey, nextUpload
	}
	return false, nil
}

func ossReadBudget(size int64) time.Duration {
	return 30*time.Second + time.Duration((max(size, 0)+(2<<20)-1)/(2<<20))*time.Second
}

func withOSSLeaseRenewal(ctx context.Context, interval time.Duration, renew, work func(context.Context) error) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	done := make(chan struct{})
	go func() {
		defer close(done)
		tick := time.NewTicker(max(interval, time.Millisecond))
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				if err := renew(ctx); err != nil {
					cancel(err)
					return
				}
			}
		}
	}()
	err := work(ctx)
	cancel(nil)
	<-done
	if cause := context.Cause(ctx); cause != nil && !errors.Is(cause, context.Canceled) {
		return cause
	}
	return err
}
