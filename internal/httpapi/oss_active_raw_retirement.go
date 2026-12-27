package httpapi

import (
	"context"
	"github.com/jackc/pgx/v5"
	"path"
	"strings"
	"time"
)

func markRawRetired(ctx context.Context, tx pgx.Tx, key, binding string, action *string) error {
	if _, err := tx.Exec(ctx, `select oss_lock_retirement_key($1,true)`, key); err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, `insert into oss_raw_retirements(object_key,binding_id,action_id)
 select $1,$2::uuid,$3::uuid where not exists(select from oss_files where object_key=$1 and status<>'deleted')
 on conflict(object_key) do update set binding_id=excluded.binding_id
 where oss_raw_retirements.binding_id=excluded.binding_id and oss_raw_retirements.action_id is not distinct from excluded.action_id`, key, binding, action)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return errOSSMaintenanceConflict
	}
	return nil
}

// Only issued, adopted, fully proved inputs can enter automatic retirement.
// No cross-owner reuse or public access follows from a matching digest.
func (worker *OSSDeletionWorker) scheduleActiveRawRetirements(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	cfg, err := worker.server.ossConfigFromSettingsStrictWithQueryer(ctx, worker.server.db)
	if err != nil || !cfg.Enabled {
		return err
	}
	tx, err := worker.server.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	rows, err := tx.Query(ctx, `select binding.id::text,file.id,i.object_key,binding.sealed_source_key,binding.stored_object_key
 from oss_upload_intents i join oss_upload_byte_bindings binding on binding.upload_object_key=i.object_key and binding.endpoint=i.endpoint and binding.bucket=i.bucket
 join oss_files file on file.id=binding.file_id
 join oss_upload_capabilities c on c.bucket=i.bucket and c.endpoint=i.endpoint and c.object_key=i.object_key
 where i.state='adopted' and i.cleanup_after<statement_timestamp() and i.bucket=$1 and i.endpoint=$2 and i.region=$3 and i.use_cname=$4
 and i.owner_id=binding.owner_id and i.sha256=binding.source_verified_sha256 and i.size_bytes=binding.source_verified_size_bytes
 and file.status='active' and file.source_hash_verified and binding.created_at<=statement_timestamp()-interval '7 days'
 and c.max_expires_at<statement_timestamp()-interval '1 second' and binding.raw_role='source'
 and `+ossByteBindingCurrentFileProofSQL+`
 order by i.cleanup_after,i.object_key for update of i skip locked limit 8`, cfg.Bucket, cfg.Endpoint, cfg.Region, cfg.UseCName)
	if err != nil {
		return err
	}
	var ids []int64
	var keys []string
	var batch []*ossUploadByteBinding
	for rows.Next() {
		b := &ossUploadByteBinding{cfg: cfg}
		var id int64
		if err = rows.Scan(&b.ID, &id, &b.UploadKey, &b.SourceKey, &b.StoredKey); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
		keys = append(keys, b.UploadKey)
		batch = append(batch, b)
	}
	if err = rows.Err(); err != nil || len(ids) == 0 {
		return err
	}
	if _, err = tx.Exec(ctx, `update oss_upload_intents set retirement_hold='incomplete_or_busy',cleanup_after=now()+interval '1 day' where object_key=any($1)`, keys); err != nil {
		return err
	}
	for i, b := range batch {
		leaf := strings.Split(path.Base(b.UploadKey), ".")[0]
		hold := "legacy_reference_review"
		if ossMaintenanceUUIDPattern.MatchString(leaf) {
			if strings.HasPrefix(b.UploadKey, ossRoleRoot(cfg, "raw")+"/") {
				leaf = "raw:" + leaf
			}
			var used bool
			if err = tx.QueryRow(ctx, `select exists(select from oss_literal_refs where token=$1 and uses>0)`, leaf).Scan(&used); err != nil {
				return err
			}
			hold = ""
			if used {
				hold = "literal_reference"
			}
		}
		if hold != "" {
			if _, err = tx.Exec(ctx, `update oss_upload_intents set retirement_hold=$2 where object_key=$1`, b.UploadKey, hold); err != nil {
				return err
			}
			continue
		}
		if !ownedOSSByteBindingCandidate(b, b.SourceKey) || !ownedOSSByteBindingCandidate(b, b.StoredKey) || isOSSSealedObjectKey(b.UploadKey) || !isAllowedObjectKey(b.UploadKey, cfg.Prefix) {
			continue
		}
		var ready bool
		if err = tx.QueryRow(ctx, `select pg_try_advisory_xact_lock(hashtextextended('oss-completion:'||$1,0))`, cfg.Bucket+":"+cfg.Endpoint+":"+b.UploadKey).Scan(&ready); err != nil {
			return err
		}
		if !ready {
			continue
		}
		if err = tx.QueryRow(ctx, `select exists(select from oss_upload_capabilities where object_key=$1 and bucket=$2 and endpoint=$3 and max_expires_at<clock_timestamp()-interval '1 second')
    and not exists(select from oss_upload_byte_bindings where upload_object_key=$1 and id<>$4::uuid and status<>'discarded')
    and not exists(select from oss_upload_maintenance_actions where (target_key=$1 or source_key=$1) and state<>'failed')
    and not exists(select from oss_object_deletion_outbox where object_key=$1)
    and not exists(select from oss_user_upload_quota_reservations where object_key=$1)
    and not exists(select from oss_multipart_sessions where object_key=$1 and status not in ('completed','aborted'))`, b.UploadKey, cfg.Bucket, cfg.Endpoint, b.ID).Scan(&ready); err != nil {
			return err
		}
		if !ready {
			continue
		}
		if err = markRawRetired(ctx, tx, b.UploadKey, b.ID, nil); err != nil {
			return err
		}
		if err = enqueueOSSObjectDeletionTx(ctx, tx, ossDeletionTarget{FileID: &ids[i], RawUploadBindingID: &b.ID, Bucket: cfg.Bucket, Endpoint: cfg.Endpoint, Region: cfg.Region, UseCName: cfg.UseCName, ObjectKey: b.UploadKey, Reason: "retained-upload-original-input"}); err != nil {
			return err
		}
		if _, err = tx.Exec(ctx, `update oss_upload_intents set retirement_hold='',cleanup_after='infinity' where object_key=$1`, b.UploadKey); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}
