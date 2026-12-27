package httpapi

import (
	"context"
	"errors"
	"fmt"
	"time"

	aliyunoss "github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss"
	"github.com/jackc/pgx/v5"
)

const ossByteBindingCleanupRetry = time.Minute
const ossByteBindingDiscardedRecheck = time.Hour

var errCandidateReferenced = errors.New("OSS candidate has a live reference")

func absenceRecheck(previous int) time.Duration {
	return min(30*24*time.Hour, ossByteBindingDiscardedRecheck<<min(max(previous, 0), 10))
}

func candidateHoldReason(err error) string {
	if errors.Is(err, errCandidateReferenced) {
		return "live_reference"
	}
	if errors.Is(err, errInvalidCandidateKey) {
		return "invalid_attempt_key"
	}
	return ""
}

func holdCandidate(ctx context.Context, tx pgx.Tx, id, reason string) (bool, error) {
	_, err := tx.Exec(ctx, `insert into app_logs(category,level,action,target,payload)
 select 'security','warn','oss_candidate_held',id::text,jsonb_build_object('reason',$2::text) from oss_upload_byte_bindings where id=$1::uuid and reconcile_hold<>$2`, id, reason)
	if err != nil {
		return false, err
	}
	_, err = tx.Exec(ctx, `update oss_upload_byte_bindings set reconcile_hold=$2,lease_expires_at='infinity',updated_at=clock_timestamp() where id=$1::uuid`, id, reason)
	if err != nil {
		return false, err
	}
	if err = tx.Commit(ctx); err != nil {
		return false, err
	}
	return true, fmt.Errorf("candidate cleanup held: %s", reason)
}

// Provider cancellation is not proof that a remote copy cannot finish late.
// Keep discarded receipts in a bounded, indexed reconciliation schedule. A
// currently absent private candidate can be queued again if it appears later.
func (s *Server) reconcileOSSByteBindingCleanup(ctx context.Context, preferFresh ...bool) (bool, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)
	b := &ossUploadByteBinding{}
	var checks int
	var priorHold string
	selection := "status in ('cleanup_pending','discarded')"
	if len(preferFresh) > 0 && preferFresh[0] {
		selection = "status='cleanup_pending'"
	}
	err = tx.QueryRow(ctx, `select id::text,run_token,sealed_source_key,stored_object_key,bucket,endpoint,region,use_cname,absent_checks,reconcile_hold
 from oss_upload_byte_bindings where `+selection+` and file_id is null and lease_expires_at<=statement_timestamp()
 order by lease_expires_at,id for update skip locked limit 1`).Scan(&b.ID, &b.Token, &b.SourceKey, &b.StoredKey, &b.cfg.Bucket, &b.cfg.Endpoint, &b.cfg.Region, &b.cfg.UseCName, &checks, &priorHold)
	if errors.Is(err, pgx.ErrNoRows) && len(preferFresh) > 0 && preferFresh[0] {
		if err = tx.Rollback(ctx); err != nil {
			return false, err
		}
		return s.reconcileOSSByteBindingCleanup(ctx)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	keys := []string{b.SourceKey}
	if b.StoredKey != "" && b.StoredKey != b.SourceKey {
		keys = append(keys, b.StoredKey)
	}
	for _, key := range keys {
		if !ownedOSSByteBindingCandidate(b, key) {
			return holdCandidate(ctx, tx, b.ID, "invalid_attempt_key")
		}
	}
	if err := guardOrphanCandidates(ctx, tx, b, keys); err != nil {
		if errors.Is(err, errCandidateReferenced) {
			return holdCandidate(ctx, tx, b.ID, "live_reference")
		}
		return false, err
	}
	if priorHold != "" {
		if err = queueOSSByteBindingCleanupTx(ctx, tx, b); err != nil {
			return false, err
		}
		if _, err = tx.Exec(ctx, `update oss_upload_byte_bindings set reconcile_hold='',absent_checks=0 where id=$1::uuid`, b.ID); err != nil {
			return false, err
		}
	}
	var completed bool
	if err = tx.QueryRow(ctx, `select count(*)=$4 and coalesce(bool_and(status='completed'),false) from oss_object_deletion_outbox where bucket=$1 and endpoint=$2 and object_key=any($3::text[])`, b.cfg.Bucket, b.cfg.Endpoint, keys, len(keys)).Scan(&completed); err != nil {
		return false, err
	}
	if !completed {
		var held bool
		if err = tx.QueryRow(ctx, `select count(*)<>$4 or bool_or(status='dead') from oss_object_deletion_outbox where bucket=$1 and endpoint=$2 and object_key=any($3::text[])`, b.cfg.Bucket, b.cfg.Endpoint, keys, len(keys)).Scan(&held); err != nil {
			return false, err
		}
		if held {
			return holdCandidate(ctx, tx, b.ID, "missing_or_dead_cleanup")
		}
		// Leave pending/dead deletion jobs observable. Never call an arbitrary
		// provider failure or a missing deletion row a completed compensation.
		if _, err = tx.Exec(ctx, `update oss_upload_byte_bindings set lease_expires_at=clock_timestamp()+make_interval(secs=>$2),updated_at=clock_timestamp() where id=$1::uuid`, b.ID, int(ossByteBindingCleanupRetry/time.Second)); err != nil {
			return false, err
		}
		return true, tx.Commit(ctx)
	}
	var claimDeadline time.Time
	if err = tx.QueryRow(ctx, `update oss_upload_byte_bindings set lease_expires_at=clock_timestamp()+make_interval(secs=>$2),updated_at=clock_timestamp() where id=$1::uuid returning lease_expires_at`, b.ID, int(ossByteBindingLease/time.Second)).Scan(&claimDeadline); err != nil {
		return false, err
	}
	if err = tx.Commit(ctx); err != nil {
		return false, err
	}
	// No database transaction or pool connection is retained during HEAD.
	inspectCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	cfg, cfgErr := s.ossConfigFromSettingsStrictWithQueryer(inspectCtx, s.db)
	var present bool
	if cfgErr == nil && (!fileMatchesConfig(cfg, b.cfg.Bucket, b.cfg.Endpoint, b.cfg.Region) || cfg.UseCName != b.cfg.UseCName || cfg.AccessKeyID == "" || cfg.AccessKeySecret == "") {
		cfgErr = errOSSDeletionCredentialsUnavailable
	}
	if cfgErr == nil {
		cfg.Bucket, cfg.Endpoint, cfg.Region, cfg.UseCName = b.cfg.Bucket, b.cfg.Endpoint, b.cfg.Region, b.cfg.UseCName
		client := newOSSClient(cfg, cfg.Endpoint, cfg.UseCName || isCustomOSSEndpoint(cfg.Endpoint))
		for _, key := range keys {
			if cfgErr = cleanupOSSByteBindingMultiparts(inspectCtx, client, b, key); cfgErr != nil {
				break
			}
			_, headErr := client.HeadObject(inspectCtx, &aliyunoss.HeadObjectRequest{Bucket: aliyunoss.Ptr(cfg.Bucket), Key: aliyunoss.Ptr(key)})
			if headErr == nil {
				present = true
				continue
			}
			if confirmOSSAbsent(inspectCtx, client, cfg.Bucket, key) == nil {
				continue
			}
			cfgErr = headErr
			break
		}
	}
	finish, err := s.db.Begin(ctx)
	if err != nil {
		return true, err
	}
	defer finish.Rollback(ctx)
	var token, status string
	var deadline time.Time
	err = finish.QueryRow(ctx, `select run_token,status,lease_expires_at from oss_upload_byte_bindings where id=$1::uuid and file_id is null for update`, b.ID).Scan(&token, &status, &deadline)
	if err != nil {
		return true, err
	}
	if token != b.Token || !deadline.Equal(claimDeadline) || (status != "cleanup_pending" && status != "discarded") {
		return true, errOSSByteBindingLeaseLost
	}
	var live bool
	if err = finish.QueryRow(ctx, `select lease_expires_at>clock_timestamp() from oss_upload_byte_bindings where id=$1::uuid`, b.ID).Scan(&live); err != nil {
		return true, err
	}
	if !live {
		return true, errOSSByteBindingLeaseLost
	}
	next := absenceRecheck(checks)
	nextStatus := "discarded"
	if cfgErr != nil || present {
		next = ossByteBindingCleanupRetry
		nextStatus = "cleanup_pending"
	}
	if cfgErr == nil && present {
		if err = queueOSSByteBindingCleanupTx(ctx, finish, b); err != nil {
			return true, err
		}
	}
	if _, err = finish.Exec(ctx, `update oss_upload_byte_bindings set status=$2,reconcile_hold='',absent_checks=case when $2='discarded' then least(11,absent_checks+1) else 0 end,lease_expires_at=case when $2='discarded' and absent_checks>=10 then 'infinity'::timestamptz else clock_timestamp()+make_interval(secs=>$3) end,updated_at=clock_timestamp() where id=$1::uuid`, b.ID, nextStatus, int(next/time.Second)); err != nil {
		return true, err
	}
	if err = finish.Commit(ctx); err != nil {
		return true, err
	}
	if cfgErr != nil {
		return true, fmt.Errorf("inspect private byte-binding candidate: %w", cfgErr)
	}
	return true, nil
}

// Shared lock order with adoption: binding first, then re-read all live
// references. A conflicting candidate is held, never treated as an orphan.
func guardOrphanCandidates(ctx context.Context, tx pgx.Tx, b *ossUploadByteBinding, keys []string) error {
	var used bool
	err := tx.QueryRow(ctx, `select exists(select 1 from oss_files where object_key=any($1) and status<>'deleted')
 or exists(select 1 from oss_upload_byte_bindings where id<>$2::uuid and status in ('committed','preparing')
 and bucket=$3 and endpoint=$4 and (sealed_source_key=any($1) or stored_object_key=any($1)))`, keys, b.ID, b.cfg.Bucket, b.cfg.Endpoint).Scan(&used)
	if err != nil {
		return err
	}
	if used {
		return errCandidateReferenced
	}
	return nil
}
