package httpapi

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

var errInvalidCandidateKey = errors.New("refuse byte-binding cleanup outside reserved attempt")

func queueOSSByteBindingCleanupTx(ctx context.Context, tx pgx.Tx, b *ossUploadByteBinding) error {
	keys := []string{b.SourceKey}
	if b.StoredKey != "" && b.StoredKey != b.SourceKey {
		keys = append(keys, b.StoredKey)
	}
	if err := guardOrphanCandidates(ctx, tx, b, keys); err != nil {
		return err
	}
	for _, key := range keys {
		if !ownedOSSByteBindingCandidate(b, key) {
			return errInvalidCandidateKey
		}
	}
	for _, key := range keys {
		if err := enqueueOSSObjectDeletionTx(ctx, tx, ossDeletionTarget{Bucket: b.cfg.Bucket, Endpoint: b.cfg.Endpoint, Region: b.cfg.Region, UseCName: b.cfg.UseCName, ObjectKey: key, Reason: "upload-byte-binding-not-adopted"}); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) discardOSSByteBinding(b *ossUploadByteBinding) {
	if b == nil {
		return
	}
	if b.stop != nil {
		b.stop()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	tx, err := s.db.Begin(ctx)
	if err != nil {
		s.observeOSSWriteFailure("byte_binding_cleanup", b.UploadKey, err)
		return
	}
	defer tx.Rollback(ctx)
	var status, token string
	err = tx.QueryRow(ctx, `select status,run_token,stored_object_key from oss_upload_byte_bindings where id=$1::uuid for update`, b.ID).Scan(&status, &token, &b.StoredKey)
	if err == nil && status == "committed" {
		return
	}
	if err == nil && token != b.Token {
		err = errOSSByteBindingLeaseLost
	}
	if err == nil {
		_, err = tx.Exec(ctx, `update oss_upload_byte_bindings set status='cleanup_pending',lease_expires_at=clock_timestamp()+interval '1 minute',updated_at=clock_timestamp() where id=$1::uuid`, b.ID)
	}
	if err == nil {
		err = queueOSSByteBindingCleanupTx(ctx, tx, b)
		if reason := candidateHoldReason(err); reason != "" {
			_, err = holdCandidate(ctx, tx, b.ID, reason)
		}
	}
	if err == nil {
		err = tx.Commit(ctx)
	}
	if err != nil {
		s.observeOSSWriteFailure("byte_binding_cleanup", b.UploadKey, err)
	}
}

// Recovery uses the same receipt row lock as adoption. Only expired unadopted
// attempts are queued; the deletion worker still protects active shared files.
func (s *Server) recoverOSSByteBindingAttempt(ctx context.Context) (bool, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)
	b := &ossUploadByteBinding{}
	err = tx.QueryRow(ctx, `select id::text,run_token,sealed_source_key,stored_object_key,bucket,endpoint,region,use_cname from oss_upload_byte_bindings where status='preparing' and lease_expires_at<=statement_timestamp() order by lease_expires_at,id for update skip locked limit 1`).Scan(&b.ID, &b.Token, &b.SourceKey, &b.StoredKey, &b.cfg.Bucket, &b.cfg.Endpoint, &b.cfg.Region, &b.cfg.UseCName)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if _, err = tx.Exec(ctx, `update oss_upload_byte_bindings set status='cleanup_pending',lease_expires_at=clock_timestamp()+interval '1 minute',updated_at=clock_timestamp() where id=$1::uuid`, b.ID); err != nil {
		return false, err
	}
	if err = queueOSSByteBindingCleanupTx(ctx, tx, b); err != nil {
		if reason := candidateHoldReason(err); reason != "" {
			return holdCandidate(ctx, tx, b.ID, reason)
		}
		return false, fmt.Errorf("queue expired byte-binding candidate: %w", err)
	}
	return true, tx.Commit(ctx)
}

// Source verification bytes remain private while their converted file is live.
// File deletion owns both its public stored object and these exclusive sources;
// keep shared active-file protection by leaving FileID nil for source cleanup.
func queueDeletedOSSByteBindingSourcesTx(ctx context.Context, tx pgx.Tx, fileID int64) error {
	rows, err := tx.Query(ctx, `select id::text,upload_object_key,sealed_source_key,stored_object_key,bucket,endpoint,region,use_cname from oss_upload_byte_bindings where file_id=$1 and status='committed'`, fileID)
	if err != nil {
		return err
	}
	var sources []*ossUploadByteBinding
	for rows.Next() {
		b := &ossUploadByteBinding{}
		if err = rows.Scan(&b.ID, &b.UploadKey, &b.SourceKey, &b.StoredKey, &b.cfg.Bucket, &b.cfg.Endpoint, &b.cfg.Region, &b.cfg.UseCName); err != nil {
			rows.Close()
			return err
		}
		sources = append(sources, b)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, b := range sources {
		if !ownedOSSByteBindingCandidate(b, b.SourceKey) || b.UploadKey == "" || isOSSSealedObjectKey(b.UploadKey) || b.UploadKey == b.StoredKey || b.UploadKey == b.SourceKey {
			return errors.New("deleted file source is outside its recorded byte-binding attempt")
		}
		if b.SourceKey != b.StoredKey {
			if err = enqueueOSSObjectDeletionTx(ctx, tx, ossDeletionTarget{Bucket: b.cfg.Bucket, Endpoint: b.cfg.Endpoint, Region: b.cfg.Region, UseCName: b.cfg.UseCName, ObjectKey: b.SourceKey, Reason: "deleted-upload-sealed-source"}); err != nil {
				return err
			}
		}
		if err := queueDeletedOSSOriginalInputTx(ctx, tx, b, fileID); err != nil {
			return err
		}
	}
	return nil
}

func queueDeletedOSSOriginalInputTx(ctx context.Context, tx pgx.Tx, b *ossUploadByteBinding, fileID int64) error {
	// A converted legacy promotion retains two distinct raw aliases. Each
	// needs its own grant, proof, retry budget and absence acknowledgement.
	var legacy *string
	if err := tx.QueryRow(ctx, `select (select a.source_key from oss_upload_maintenance_actions a
	 join oss_upload_byte_bindings b on a.binding_id=b.id and b.raw_role='stored'
	 where a.operation='promote' and a.state='promoted' and a.binding_id=$1::uuid and a.file_id=$2
	 and a.bucket=b.bucket and a.endpoint=b.endpoint and a.target_key=b.upload_object_key and a.source_key<>a.target_key)`, b.ID, fileID).Scan(&legacy); err != nil {
		return err
	}
	target := ossDeletionTarget{FileID: &fileID, RawUploadBindingID: &b.ID, Bucket: b.cfg.Bucket, Endpoint: b.cfg.Endpoint, Region: b.cfg.Region, UseCName: b.cfg.UseCName, ObjectKey: b.UploadKey, Reason: "deleted-upload-original-input"}
	if err := enqueueTerminalRawRole(ctx, tx, target, b.ID); err != nil {
		return err
	}
	if legacy == nil {
		return nil
	}
	if *legacy == "" || isOSSSealedObjectKey(*legacy) {
		return errors.New("invalid promoted original upload key")
	}
	target.RawUploadBindingID = nil
	target.LegacySourceBindingID = &b.ID
	target.ObjectKey = *legacy
	target.Reason = "deleted-legacy-original-input"
	return enqueueTerminalRawRole(ctx, tx, target, b.ID)
}

func enqueueTerminalRawRole(ctx context.Context, tx pgx.Tx, target ossDeletionTarget, bindingID string) error {
	if err := enqueueOSSObjectDeletionTx(ctx, tx, target); err != nil {
		return err
	}
	// The issued SDK deadline can be later than the original request timestamp,
	// and a concurrent old issuer can still commit before this tombstone. The
	// Worker always rereads the latest deadline under the original-key fence.
	tag, err := tx.Exec(ctx, `update oss_object_deletion_outbox set next_attempt_at=greatest(next_attempt_at,coalesce((select max_expires_at+interval '1 second' from oss_upload_capabilities where bucket=$2 and endpoint=$3 and object_key=$4),clock_timestamp())),updated_at=clock_timestamp()
 where coalesce(raw_upload_binding_id,legacy_source_binding_id)=$1::uuid and bucket=$2 and endpoint=$3 and object_key=$4 and status='pending'`, bindingID, target.Bucket, target.Endpoint, target.ObjectKey)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		var owned bool
		if err := tx.QueryRow(ctx, `select exists(select from oss_object_deletion_outbox where coalesce(raw_upload_binding_id,legacy_source_binding_id)=$1::uuid and bucket=$2 and endpoint=$3 and object_key=$4 and oss_file_id=$5 and status='processing')`, bindingID, target.Bucket, target.Endpoint, target.ObjectKey, target.FileID).Scan(&owned); err != nil {
			return err
		}
		if owned {
			return nil
		}
		return errors.New("terminal raw deletion intent does not match its committed receipt")
	}
	return nil
}
