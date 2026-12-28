package httpapi

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"
)

// This is the latest real SDK-issued write deadline, not source ownership or
// permission. No signed URL, header, token or provider credential is retained.
type ossUploadCapability struct {
	Kind      string
	UploadID  string
	ExpiresAt time.Time
}

func lockOSSOriginalUploadKeyTx(ctx context.Context, tx pgx.Tx, cfg ossConfigPayload, key string) error {
	_, err := tx.Exec(ctx, `select pg_advisory_xact_lock(hashtextextended('oss-completion:'||$1,0))`, cfg.Bucket+":"+cfg.Endpoint+":"+key)
	return err
}

// The normal tombstone transaction creates this durable marker. It never takes
// the original-key mutex while holding the file row; issuers and final adoption
// check the marker under that mutex and the deletion worker rechecks all grants.
func requireOSSOriginalUploadLiveTx(ctx context.Context, tx pgx.Tx, cfg ossConfigPayload, key string) error {
	var retired bool
	if err := tx.QueryRow(ctx, `select exists(select from oss_raw_retirements where object_key=$3) or exists(select 1 from oss_object_deletion_outbox where bucket=$1 and endpoint=$2 and object_key=$3 and coalesce(raw_upload_binding_id,legacy_source_binding_id) is not null)`, cfg.Bucket, cfg.Endpoint, key).Scan(&retired); err != nil {
		return err
	}
	if retired {
		return errOSSRawUploadRetired
	}
	// The separately authorized seven-day maintenance retirement remains final.
	// Its policy and proof requirements are unchanged by terminal-file cleanup.
	if err := tx.QueryRow(ctx, `select exists(select 1 from oss_upload_maintenance_actions where operation='cleanup_raw' and bucket=$1 and endpoint=$2 and target_key=$3)`, cfg.Bucket, cfg.Endpoint, key).Scan(&retired); err != nil {
		return err
	}
	if retired {
		return errOSSRawUploadRetired
	}
	return nil
}

func recordOSSUploadCapabilityTx(ctx context.Context, tx pgx.Tx, cfg ossConfigPayload, key string, actor int64, grant ossUploadCapability) error {
	if actor <= 0 || key == "" || grant.ExpiresAt.IsZero() || (grant.Kind != "put" && grant.Kind != "multipart") || (grant.Kind == "multipart" && grant.UploadID == "") || (grant.Kind == "put" && grant.UploadID != "") {
		return errors.New("invalid actual OSS upload capability")
	}
	if err := lockOSSOriginalUploadKeyTx(ctx, tx, cfg, key); err != nil {
		return err
	}
	if err := requireOSSOriginalUploadLiveTx(ctx, tx, cfg, key); err != nil {
		return err
	}
	var recorded bool
	err := tx.QueryRow(ctx, `insert into oss_upload_capabilities(bucket,endpoint,object_key,last_actor_id,grant_kind,upload_id,max_expires_at)
 select $1,$2,$3,$4,$5,$6,$7 where $7::timestamptz>clock_timestamp()
 on conflict(bucket,endpoint,object_key) do update set
 last_actor_id=excluded.last_actor_id,grant_kind=excluded.grant_kind,upload_id=excluded.upload_id,
 max_expires_at=greatest(oss_upload_capabilities.max_expires_at,excluded.max_expires_at),
 last_issued_at=clock_timestamp(),grant_count=oss_upload_capabilities.grant_count+1
 returning true`, cfg.Bucket, cfg.Endpoint, key, actor, grant.Kind, grant.UploadID, grant.ExpiresAt).Scan(&recorded)
	if errors.Is(err, pgx.ErrNoRows) {
		return errors.New("actual OSS upload capability expired before persistence")
	}
	return err
}

// Resuming creates no new business file/session/job/reward. Its already signed
// authorization must nevertheless be durably recorded before any URL is sent.
func (s *Server) recordResumedOSSUploadCapability(r *http.Request, cfg ossConfigPayload, req ossCompleteUploadRequest, grant ossUploadCapability) error {
	key := req.ObjectKey
	ctx := r.Context()
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err = s.lockOSSSettingsRevision(ctx, tx, cfg); err != nil {
		return err
	}
	if _, err = currentUploadLimits(r, tx, req.scope, req.Category, req.SizeBytes); err != nil {
		return err
	}
	actor := currentClaims(r).Subject
	if err = lockOSSOriginalUploadKeyTx(ctx, tx, cfg, key); err != nil {
		return err
	}
	if err = requireOSSOriginalUploadLiveTx(ctx, tx, cfg, key); err != nil {
		return err
	}
	if err = verifyUploadIntent(ctx, tx, cfg, req, actor, true); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `update oss_upload_intents set cleanup_after=greatest(cleanup_after,$2::timestamptz+interval '24 hours') where object_key=$1`, key, grant.ExpiresAt); err != nil {
		return err
	}
	if err := recordOSSUploadCapabilityTx(ctx, tx, cfg, key, actor, grant); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `update oss_user_upload_quota_reservations set expires_at=greatest(expires_at,$3) where user_id=$1 and object_key=$2`, actor, key, grant.ExpiresAt); err != nil {
		return err
	}
	if grant.UploadID != "" {
		if tag, err := tx.Exec(ctx, `update oss_multipart_sessions set expires_at=greatest(expires_at,$6),updated_at=clock_timestamp() where owner_id=$1 and bucket=$2 and endpoint=$3 and object_key=$4 and upload_id=$5 and status='active' and expires_at>clock_timestamp() and original_name=$7 and content_type=$8 and size_bytes=$9 and sha256=$10 and category=$11 and source=$12 and not merge_uncertain`, actor, cfg.Bucket, cfg.Endpoint, key, grant.UploadID, grant.ExpiresAt, req.OriginalName, req.ContentType, req.SizeBytes, req.SHA256, req.Category, req.Source); err != nil {
			return err
		} else if tag.RowsAffected() != 1 {
			return errOSSCompletedIdentityConflict
		}
	}
	return tx.Commit(ctx)
}

// A key prefix establishes the caller's current permission. Only the immutable
// ticket establishes the purpose and byte identity authorized at issuance.
func verifyUploadIntent(ctx context.Context, q ossConfigQueryRower, cfg ossConfigPayload, r ossCompleteUploadRequest, actor int64, lock bool) error {
	if isOSSSealedObjectKey(r.ObjectKey) {
		return errOSSCompletedIdentityConflict
	}
	query := `select state from oss_upload_intents where object_key=$1 and owner_id=$2 and bucket=$3 and endpoint=$4 and region=$5 and use_cname=$6
 and upload_id=$7 and scope=$8 and category=$9 and source=$10 and original_name=$11 and content_type=$12 and sha256=$13 and size_bytes=$14`
	if lock {
		query += " for update"
	}
	var state string
	err := q.QueryRow(ctx, query, r.ObjectKey, actor, cfg.Bucket, cfg.Endpoint, cfg.Region, cfg.UseCName || isCustomOSSEndpoint(cfg.Endpoint), r.MultipartUploadID, r.scope, r.Category, r.Source, r.OriginalName, r.ContentType, r.SHA256, r.SizeBytes).Scan(&state)
	if errors.Is(err, pgx.ErrNoRows) {
		return errOSSCompletedIdentityConflict
	}
	if err != nil {
		return err
	}
	if state == "issued" || (!lock && state == "adopted") {
		return nil
	}
	if state == "retired" {
		return errOSSRawUploadRetired
	}
	return errOSSCompletedIdentityConflict
}

// Retire first, enqueue second, in the same transaction. Try the key mutex to
// avoid waiting in the reverse order of the adoption path.
func (s *Server) retireExpiredUpload(ctx context.Context) (bool, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)
	var d ossDeletionTarget
	err = tx.QueryRow(ctx, `select bucket,endpoint,region,use_cname,object_key from oss_upload_intents where state in ('issued','quarantined') and cleanup_after<=now() order by cleanup_after,object_key for update skip locked limit 1`).Scan(&d.Bucket, &d.Endpoint, &d.Region, &d.UseCName, &d.ObjectKey)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var ready bool
	err = tx.QueryRow(ctx, `select pg_try_advisory_xact_lock(hashtextextended('oss-completion:'||$1,0))`, d.Bucket+":"+d.Endpoint+":"+d.ObjectKey).Scan(&ready)
	if err != nil {
		return false, err
	}
	if !ready {
		if _, err = tx.Exec(ctx, `update oss_upload_intents set cleanup_after=now()+interval '1 minute' where object_key=$1`, d.ObjectKey); err != nil {
			return false, err
		}
		return true, tx.Commit(ctx)
	}
	err = tx.QueryRow(ctx, `select exists(select from oss_upload_capabilities where bucket=$1 and endpoint=$2 and object_key=$3 and max_expires_at<now()-interval '1 hour')
 and not exists(select from oss_multipart_sessions where bucket=$1 and endpoint=$2 and object_key=$3 and status not in ('aborted','completed'))
 and not exists(select from oss_upload_byte_bindings where bucket=$1 and endpoint=$2 and (upload_object_key=$3 or stored_object_key=$3 or sealed_source_key=$3) and status in ('committed','preparing'))
 and not exists(select from oss_files where object_key=$3)
 and not exists(select from blueprints where original_object_key=$3 and status not in ('deleted','failed') and (status<>'uploading' or upload_expires_at>now()))`, d.Bucket, d.Endpoint, d.ObjectKey).Scan(&ready)
	if err != nil {
		return false, err
	}
	if ready {
		d.Reason = "expired-upload"
		if err = enqueueOSSObjectDeletionTx(ctx, tx, d); err != nil {
			return false, err
		}
		_, err = tx.Exec(ctx, `update oss_upload_intents set state='retired' where object_key=$1`, d.ObjectKey)
	} else {
		_, err = tx.Exec(ctx, `update oss_upload_intents set cleanup_after=now()+interval '1 hour' where object_key=$1`, d.ObjectKey)
	}
	if err != nil {
		return false, err
	}
	return true, tx.Commit(ctx)
}
