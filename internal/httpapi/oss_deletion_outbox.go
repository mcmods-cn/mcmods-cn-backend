package httpapi

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"strings"
	"time"

	aliyunoss "github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"mcmods-cn-backend/internal/config"
	"mcmods-cn-backend/internal/diagnostic"
	"mcmods-cn-backend/internal/lifecycle"
)

const (
	ossDeletionPollInterval = 15 * time.Second
	ossDeletionLeaseTimeout = 5 * time.Minute
	ossDeletionBatchSize    = 32
)

var (
	errOSSDeleteAdopted                  = errors.New("adopted OSS object")
	errOSSDeleteReferenced               = errors.New("referenced OSS object")
	errOSSDeletionCredentialsUnavailable = errors.New("OSS credentials are unavailable")
	errOSSDeletionTargetIncomplete       = errors.New("OSS deletion target is incomplete")
	errOSSDeletionLeaseLost              = errors.New("OSS deletion job lease was lost")
)

type ossDeletionTarget struct {
	LegacySourceBindingID *string
	FileID                *int64
	RawUploadBindingID    *string
	Bucket                string
	Endpoint              string
	Region                string
	UseCName              bool
	ObjectKey             string
	Reason                string
}

type ossDeletionJob struct {
	Reason             string
	ID                 int64
	FileID             *int64
	RawUploadBindingID *string
	Bucket             string
	Endpoint           string
	Region             string
	UseCName           bool
	ObjectKey          string
	Attempts           int
	MaxAttempts        int
	LockToken          string
}

type OSSDeletionWorker struct {
	server   *Server
	workerID string
}

func NewOSSDeletionWorker(cfg config.Config, db *pgxpool.Pool) *OSSDeletionWorker {
	return &OSSDeletionWorker{server: &Server{cfg: cfg, db: db}, workerID: "oss-deletion-worker-" + newExportID()}
}

func (worker *OSSDeletionWorker) Start(ctx context.Context) {
	if worker == nil || worker.server == nil || worker.server.db == nil {
		return
	}
	lifecycle.Go(ctx, func() { worker.run(ctx, false) })
	lifecycle.Go(ctx, func() { worker.run(ctx, true) })
	lifecycle.Go(ctx, func() { worker.runInventory(ctx) })
}

func (worker *OSSDeletionWorker) run(ctx context.Context, raw ...bool) {
	ticker := time.NewTicker(ossDeletionPollInterval)
	defer ticker.Stop()
	lifecycle.Run(ctx, func() { worker.drain(ctx, raw...) })
	for {
		select {
		case <-lifecycle.Stopping(ctx):
			return
		case <-ticker.C:
			lifecycle.Run(ctx, func() { worker.drain(ctx, raw...) })
		}
	}
}

func (worker *OSSDeletionWorker) drain(ctx context.Context, raw ...bool) {
	if len(raw) > 0 && !raw[0] {
		if e := worker.server.drainSkinInvalidations(ctx); e != nil {
			log.Print("texture invalidation deferred")
		}
	}
	if worker.server.cfg.OSSGate.Blocked() || !worker.server.ossWorkReady(ctx) {
		return
	}
	if lifecycle.CanClaim(ctx) && (len(raw) == 0 || !raw[0]) {
		if err := worker.server.releaseOSSCandidates(ctx); err != nil {
			log.Print("OSS candidate release deferred")
		}
		if err := worker.server.releaseExpiredProjectFiles(ctx); err != nil {
			log.Printf("retire project files: %v", classifyOSSDeletionFailure(err).class)
		}
		if err := worker.scheduleActiveRawRetirements(ctx); err != nil {
			log.Printf("schedule retained OSS originals: %v", classifyOSSDeletionFailure(err).class)
		}
	}
	if _, err := worker.deadLetterExhaustedLeases(ctx); err != nil {
		log.Printf("dead-letter exhausted OSS deletion leases: %v", classifyOSSDeletionFailure(err).class)
		return
	}
	for processed := 0; processed < ossDeletionBatchSize; processed++ {
		if !lifecycle.CanClaim(ctx) {
			return
		}
		job, err := worker.claim(ctx, raw...)
		if errors.Is(err, pgx.ErrNoRows) || ctx.Err() != nil {
			return
		}
		if err != nil {
			log.Printf("claim OSS deletion outbox job: %v", classifyOSSDeletionFailure(err).class)
			return
		}
		if err = worker.deleteObject(ctx, job); err != nil {
			if errors.Is(err, errOSSDeleteAdopted) {
				if e := worker.settleLease(ctx, job, `update oss_object_deletion_outbox set status='completed',outcome='adopted',deleted_at=null,locked_at=null,locked_by='',updated_at=now() where id=$1 and locked_by=$2 and status='processing'`, job.ID, job.LockToken); e != nil {
					log.Printf("record adopted object: %v", classifyOSSDeletionFailure(e).class)
				}
				continue
			}
			if errors.Is(err, errOSSDeleteReferenced) || classifyOSSDeletionFailure(err).class == "configuration" {
				reason := "configuration"
				if errors.Is(err, errOSSDeleteReferenced) {
					reason = "live_reference"
				}
				if e := worker.settleLease(ctx, job, `update oss_object_deletion_outbox set attempts=greatest(0,attempts-1),status='pending',outcome=$3,raw_hold_reason=$3,next_attempt_at=now()+interval '5 minutes',locked_at=null,locked_by='',updated_at=now() where id=$1 and locked_by=$2 and status='processing'`, job.ID, job.LockToken, reason); e != nil {
					log.Printf("defer OSS deletion: %v", classifyOSSDeletionFailure(e).class)
				}
				continue
			}
			if errors.Is(err, errOSSRawDeletionDeferred) {
				continue
			}
			if errors.Is(err, errOSSDeletionLeaseLost) {
				continue
			}
			if ctx.Err() != nil {
				return
			}
			dead, persistErr := worker.recordFailure(ctx, job, err)
			if persistErr != nil {
				log.Printf("persist OSS deletion failure for job %d: %v", job.ID, classifyOSSDeletionFailure(persistErr).class)
			} else if dead {
				log.Printf("OSS deletion job %d entered dead state after attempt %d/%d: %v", job.ID, job.Attempts, job.MaxAttempts, classifyOSSDeletionFailure(err).class)
			}
			continue
		}
		if err = worker.complete(ctx, job); err != nil {
			log.Printf("complete OSS deletion outbox job %d: %v", job.ID, classifyOSSDeletionFailure(err).class)
		}
	}
}

func (worker *OSSDeletionWorker) claim(ctx context.Context, raw ...bool) (ossDeletionJob, error) {
	var class *bool
	if len(raw) > 0 {
		class = &raw[0]
	}
	job := ossDeletionJob{LockToken: worker.workerID + ":" + newExportID()}
	err := worker.server.db.QueryRow(ctx, `update oss_object_deletion_outbox set
		status='processing',attempts=attempts+1,locked_at=now(),locked_by=$2,updated_at=now()
		where id=(select id from oss_object_deletion_outbox
			where (put_until is null or put_until<statement_timestamp()) and ($3::boolean is null or (coalesce(raw_upload_binding_id,legacy_source_binding_id) is not null)=$3) and attempts<max_attempts and ((status='pending' and next_attempt_at<=now())
			   or (status='processing' and locked_at<now()-make_interval(secs => $1)))
			order by next_attempt_at,id for update skip locked limit 1)
		returning id,oss_file_id,bucket,endpoint,region,use_cname,object_key,attempts,max_attempts,coalesce(raw_upload_binding_id,legacy_source_binding_id)::text,reason`,
		int(ossDeletionLeaseTimeout/time.Second), job.LockToken, class).
		Scan(&job.ID, &job.FileID, &job.Bucket, &job.Endpoint, &job.Region, &job.UseCName, &job.ObjectKey, &job.Attempts, &job.MaxAttempts, &job.RawUploadBindingID, &job.Reason)
	return job, err
}

func (worker *OSSDeletionWorker) complete(ctx context.Context, job ossDeletionJob) error {
	if job.RawUploadBindingID != nil {
		return worker.completeOriginalUpload(ctx, job)
	}
	return worker.settleLease(ctx, job, `update oss_object_deletion_outbox set status='completed',deleted_at=now(),outcome='removed',raw_hold_reason='',dead_at=null,locked_at=null,locked_by='',last_error='',failure_class='',updated_at=now() where id=$1 and status='processing' and locked_by=$2`, job.ID, job.LockToken)
}
func (worker *OSSDeletionWorker) settleLease(ctx context.Context, job ossDeletionJob, query string, args ...any) error {
	return pgx.BeginFunc(ctx, worker.server.db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `select id from oss_object_deletion_outbox where id=$1 for update`, job.ID); err != nil {
			return err
		}
		if _, err := requireOSSRawDeletionLeaseTx(ctx, tx, job); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, query, args...)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return errOSSDeletionLeaseLost
		}
		return nil
	})
}

func (worker *OSSDeletionWorker) deleteObject(ctx context.Context, job ossDeletionJob) error {
	cfg, readErr := worker.server.ossConfigFromSettingsStrictWithQueryer(ctx, worker.server.db)
	if readErr != nil {
		return readErr
	}
	if !fileMatchesConfig(cfg, job.Bucket, job.Endpoint, job.Region) {
		return errOSSDeletionCredentialsUnavailable
	}
	if err := worker.restoreDeletedGalleryReceipt(ctx, job, cfg); err != nil {
		return err
	}
	if job.RawUploadBindingID != nil {
		return worker.deleteOriginalUpload(ctx, job, cfg)
	}
	if (job.Reason == externalImageExpiryReason || job.Reason == externalAdoptionExpiry) && job.FileID != nil {
		remove, err := worker.retireExternalImage(ctx, job)
		if err == nil && !remove {
			return errOSSDeleteAdopted
		}
		if err != nil {
			return err
		}
	}
	tx, err := worker.server.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin OSS deletion lease guard: %w", err)
	}
	defer tx.Rollback(ctx)
	var ownedID int64
	err = tx.QueryRow(ctx, `select id from oss_object_deletion_outbox
		where id=$1 and status='processing' and locked_by=$2 and locked_at>clock_timestamp()-make_interval(secs=>$3) for update`, job.ID, job.LockToken, int(ossDeletionLeaseTimeout/time.Second)).Scan(&ownedID)
	if errors.Is(err, pgx.ErrNoRows) {
		return errOSSDeletionLeaseLost
	}
	if err != nil {
		return fmt.Errorf("lock OSS deletion lease: %w", err)
	}
	// Serialize against the registration trigger. Persist the fence before
	// releasing the connection, including when a DELETE response is lost.
	if _, err = tx.Exec(ctx, `select oss_lock_retirement_key($1,true)`, job.ObjectKey); err != nil {
		return err
	}
	{
		var registered bool
		if err := tx.QueryRow(ctx, `select exists(
			select 1 from oss_files where object_key=$1 and status<>'deleted')
			or exists(select 1 from oss_upload_byte_bindings b join oss_files f on f.id=b.file_id
				where b.status='committed' and (f.status<>'deleted' or b.repair_until>clock_timestamp())
				and b.bucket=$2 and b.endpoint=$3 and (b.stored_object_key=$1 or b.sealed_source_key=$1))`, job.ObjectKey, job.Bucket, job.Endpoint).Scan(&registered); err != nil {
			return fmt.Errorf("guard unregistered OSS object deletion: %w", err)
		}
		if registered {
			if job.Reason == "generated-candidate" || job.Reason == "gallery-candidate" || job.Reason == "texture-candidate" {
				return errOSSDeleteAdopted
			}
			return errOSSDeleteReferenced
		}
	}
	if !cfg.Enabled || cfg.AccessKeyID == "" || cfg.AccessKeySecret == "" {
		return errOSSDeletionCredentialsUnavailable
	}
	remaining, err := requireOSSRawDeletionLeaseTx(ctx, tx, job)
	if err != nil {
		return err
	}
	if remaining <= time.Second {
		return errOSSDeletionLeaseLost
	}
	remote, cancel := context.WithTimeout(ctx, min(remaining-time.Second, 20*time.Second))
	defer cancel()
	if _, err = tx.Exec(remote, `update oss_object_deletion_outbox set remote_started_at=clock_timestamp() where id=$1`, job.ID); err != nil {
		return err
	}
	if err = tx.Commit(remote); err != nil {
		return err
	}
	client := newOSSClient(cfg, cfg.Endpoint, job.UseCName || isCustomOSSEndpoint(cfg.Endpoint))
	if err = requireUnversioned(remote, client, cfg.Bucket); err != nil {
		return err
	}
	return deleteVerifiedOSSObject(remote, client, cfg.Bucket, job.ObjectKey)
}

// Retire the key durably before the provider call. A delete can succeed remotely
// even when its response is lost; any subsequent import must use a fresh key.
func (worker *OSSDeletionWorker) retireExternalImage(ctx context.Context, job ossDeletionJob) (bool, error) {
	tx, err := worker.server.db.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)
	var status, scan string
	var leased bool
	if err = tx.QueryRow(ctx, `select status,scan_status,coalesce(mirror_deadline>clock_timestamp(),false) from oss_files where id=$1 and bucket=$2 and object_key=$3 for update`, *job.FileID, job.Bucket, job.ObjectKey).Scan(&status, &scan, &leased); err != nil {
		return false, err
	}
	var id int64
	err = tx.QueryRow(ctx, `select id from oss_object_deletion_outbox where id=$1 and status='processing' and locked_by=$2 for share`, job.ID, job.LockToken).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, errOSSDeletionLeaseLost
	}
	if err != nil {
		return false, err
	}
	if _, err = requireOSSRawDeletionLeaseTx(ctx, tx, job); err != nil {
		return false, err
	}
	if leased {
		return false, errOSSDeleteReferenced
	}
	if job.Reason == externalAdoptionExpiry && status == "active" {
		if used, e := hasOSSOwner(ctx, tx, *job.FileID); e != nil {
			return false, e
		} else if used {
			return false, errOSSDeleteReferenced
		}
		var used bool
		err = tx.QueryRow(ctx, `select exists(select from creators where avatar_file_id=$1)
 or exists(select from mods where right(icon_url,length($2)+1)='/'||$2)
 or exists(select from modpacks where right(icon_url,length($2)+1)='/'||$2)
 or exists(select from simple_projects where right(icon_url,length($2)+1)='/'||$2)
 or exists(select from users where avatar_file_id=$1 or profile_background_file_id=$1)
 or exists(select from mod_gallery_images where oss_file_id=$1)
 or exists(select from modpack_gallery_images where oss_file_id=$1)`, *job.FileID, job.ObjectKey).Scan(&used)
		if err != nil || used {
			return false, err
		}
		// Pending proposals can still be rejected. Keep the expiry until a durable
		// binding exists or the final proposal no longer references these bytes.
		if err = tx.QueryRow(ctx, `select exists(select from change_requests c join content_revisions r on r.id=c.proposed_revision_id
 where c.status='pending' and (right(r.snapshot->>'iconUrl',length($1)+1)='/'||$1 or strpos(r.snapshot::text,$1)>0
 or strpos(r.snapshot::text,(select public_id from oss_files where id=$2))>0))`, job.ObjectKey, *job.FileID).Scan(&used); err != nil {
			return false, err
		}
		if used {
			return false, errOSSDeleteReferenced
		}
	}
	switch {
	case status == "deleted":
		return true, nil
	case status == "pending" && scan == "pending" || job.Reason == externalAdoptionExpiry && status == "active" && trustedOSSScanStatus(scan):
		if _, err = tx.Exec(ctx, `update oss_files set status='deleted',updated_at=now() where id=$1`, *job.FileID); err != nil {
			return false, err
		}
		return true, tx.Commit(ctx)
	default:
		return false, nil
	}
}

type ossDeletionFailureDecision struct {
	class     string
	retryable bool
}

func classifyOSSDeletionFailure(err error) ossDeletionFailureDecision {
	var policy lifecycleViolation
	var cfg *OSSConfigError
	if errors.As(err, &policy) || errors.As(err, &cfg) {
		return ossDeletionFailureDecision{class: "configuration"}
	}
	if errors.Is(err, errOSSDeletionCredentialsUnavailable) || errors.Is(err, errOSSConfigurationUnavailable) {
		return ossDeletionFailureDecision{class: "configuration"}
	}
	if errors.Is(err, errOSSDeletionTargetIncomplete) {
		return ossDeletionFailureDecision{class: "invalid_target"}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return ossDeletionFailureDecision{class: "timeout", retryable: true}
	}
	var serviceErr *aliyunoss.ServiceError
	if errors.As(err, &serviceErr) {
		code := strings.ToLower(serviceErr.Code)
		switch serviceErr.StatusCode {
		case 400, 404:
			return ossDeletionFailureDecision{class: "invalid_target"}
		case 401:
			return ossDeletionFailureDecision{class: "authentication"}
		case 403:
			if strings.Contains(code, "accesskey") || strings.Contains(code, "signature") || strings.Contains(code, "token") {
				return ossDeletionFailureDecision{class: "authentication"}
			}
			return ossDeletionFailureDecision{class: "authorization"}
		case 408:
			return ossDeletionFailureDecision{class: "timeout", retryable: true}
		case 429:
			return ossDeletionFailureDecision{class: "rate_limit", retryable: true}
		}
		if serviceErr.StatusCode >= 500 {
			return ossDeletionFailureDecision{class: "remote_transient", retryable: true}
		}
	}
	var networkErr net.Error
	if errors.As(err, &networkErr) {
		return ossDeletionFailureDecision{class: "network", retryable: true}
	}
	return ossDeletionFailureDecision{class: "unknown", retryable: true}
}

func (worker *OSSDeletionWorker) recordFailure(ctx context.Context, job ossDeletionJob, deletionErr error) (bool, error) {
	decision := classifyOSSDeletionFailure(deletionErr)
	dead := !decision.retryable || job.Attempts >= job.MaxAttempts
	tx, err := worker.server.db.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)
	{
		var id int64
		if err = tx.QueryRow(ctx, `select id from oss_object_deletion_outbox where id=$1 and status='processing' and locked_by=$2 for update`, job.ID, job.LockToken).Scan(&id); errors.Is(err, pgx.ErrNoRows) {
			return false, errOSSDeletionLeaseLost
		} else if err != nil {
			return false, err
		}
		if _, err = requireOSSRawDeletionLeaseTx(ctx, tx, job); err != nil {
			return false, err
		}
	}
	lastError := truncateOSSDeletionError(deletionErr)
	var tag pgconn.CommandTag
	if dead {
		tag, err = tx.Exec(ctx, `update oss_object_deletion_outbox set status='dead',dead_at=now(),
		next_attempt_at=now(),locked_at=null,locked_by='',last_error=$3,failure_class=$4,raw_hold_reason='',updated_at=now()
			where id=$1 and status='processing' and locked_by=$2`, job.ID, job.LockToken, lastError, decision.class)
	} else {
		nextAttempt := time.Now().Add(ossDeletionRetryDelay(job.Attempts))
		tag, err = tx.Exec(ctx, `update oss_object_deletion_outbox set status='pending',next_attempt_at=$3,
			locked_at=null,locked_by='',last_error=$4,failure_class=$5,raw_hold_reason='',updated_at=now()
			where id=$1 and status='processing' and locked_by=$2`, job.ID, job.LockToken, nextAttempt, lastError, decision.class)
	}
	if err != nil {
		return false, err
	}
	if tag.RowsAffected() != 1 {
		return false, errOSSDeletionLeaseLost
	}
	if dead {
		if err = insertOSSDeletionDeadAlertTx(ctx, tx, job.ID, job.Attempts, job.MaxAttempts, decision.class, lastError); err != nil {
			return false, err
		}
	}
	if err = tx.Commit(ctx); err != nil {
		return false, err
	}
	return dead, nil
}

func (worker *OSSDeletionWorker) deadLetterExhaustedLeases(ctx context.Context) (int, error) {
	tx, err := worker.server.db.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	rows, err := tx.Query(ctx, `select id,attempts,max_attempts from oss_object_deletion_outbox
		where attempts>=max_attempts and (status='pending' or
			(status='processing' and locked_at<now()-make_interval(secs => $1)))
		order by updated_at,id for update skip locked limit $2`, int(ossDeletionLeaseTimeout/time.Second), ossDeletionBatchSize)
	if err != nil {
		return 0, err
	}
	type exhaustedJob struct {
		id                    int64
		attempts, maxAttempts int
	}
	jobs := make([]exhaustedJob, 0)
	for rows.Next() {
		var job exhaustedJob
		if err = rows.Scan(&job.id, &job.attempts, &job.maxAttempts); err != nil {
			rows.Close()
			return 0, err
		}
		jobs = append(jobs, job)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	rows.Close()
	const lastError = "OSS deletion worker lease expired after the maximum number of attempts"
	for _, job := range jobs {
		tag, updateErr := tx.Exec(ctx, `update oss_object_deletion_outbox set status='dead',dead_at=now(),
			locked_at=null,locked_by='',last_error=$2,failure_class='worker_lost',updated_at=now()
			where id=$1 and status in ('pending','processing')`, job.id, lastError)
		if updateErr != nil {
			return 0, updateErr
		}
		if tag.RowsAffected() != 1 {
			return 0, errOSSDeletionLeaseLost
		}
		if err = insertOSSDeletionDeadAlertTx(ctx, tx, job.id, job.attempts, job.maxAttempts, "worker_lost", lastError); err != nil {
			return 0, err
		}
	}
	if err = tx.Commit(ctx); err != nil {
		return 0, err
	}
	return len(jobs), nil
}

func insertOSSDeletionDeadAlertTx(ctx context.Context, tx pgx.Tx, jobID int64, attempts, maxAttempts int, failureClass, lastError string) error {
	_, err := tx.Exec(ctx, `insert into app_logs(category,level,action,target,payload)
		values('infrastructure','error','oss_deletion_dead',$1::text,jsonb_build_object(
			'attempts',$2::integer,'maxAttempts',$3::integer,'failureClass',$4::text,'lastError',$5::text))`,
		fmt.Sprintf("%d", jobID), attempts, maxAttempts, failureClass, lastError)
	return err
}

func ossDeletionRetryDelay(attempts int) time.Duration {
	if attempts < 1 {
		attempts = 1
	}
	if attempts > 12 {
		attempts = 12
	}
	delay := time.Second * time.Duration(1<<uint(attempts))
	if delay > time.Hour {
		return time.Hour
	}
	return delay
}

func truncateOSSDeletionError(err error) string {
	if err == nil {
		return ""
	}
	return diagnostic.Text(err.Error(), 2000)
}

func (s *Server) tombstoneOSSFileTx(ctx context.Context, tx pgx.Tx, fileID int64, reason string) error {
	var target ossDeletionTarget
	var status string
	target.FileID = &fileID
	target.Reason = strings.TrimSpace(reason)
	err := tx.QueryRow(ctx, `select bucket,`+userFileStorageEndpoint+`,region,object_key,status,use_cname from oss_files file where id=$1 for update`, fileID).
		Scan(&target.Bucket, &target.Endpoint, &target.Region, &target.ObjectKey, &status, &target.UseCName)
	if err != nil {
		return err
	}
	if status == "deleted" {
		return nil
	}
	if target.ObjectKey == "" {
		return errors.New("OSS file object key is empty")
	}
	if target.Endpoint == "" || target.Bucket == "" || target.Region == "" {
		return errOSSDeletionTargetIncomplete
	}
	target.UseCName = target.UseCName || isCustomOSSEndpoint(target.Endpoint)
	if _, err = tx.Exec(ctx, `update oss_files set status='deleted',updated_at=now() where id=$1`, fileID); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `update log_shares set status='source_deleted',deleted_at=now()
		where source_file_id=$1 and deleted_at is null`, fileID); err != nil {
		return err
	}
	if err = queueDeletedOSSByteBindingSourcesTx(ctx, tx, fileID); err != nil {
		return err
	}
	return enqueueOSSObjectDeletionTx(ctx, tx, target)
}

func (s *Server) enqueueUnregisteredOSSObjectDeletion(ctx context.Context, cfg ossConfigPayload, objectKey, reason string) error {
	objectKey = strings.TrimSpace(objectKey)
	if objectKey == "" {
		return nil
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin unregistered OSS object cleanup: %w", err)
	}
	defer tx.Rollback(ctx)
	var registered bool
	if err = tx.QueryRow(ctx, `select exists(
		select 1 from oss_files where object_key=$1 and status<>'deleted')`, objectKey).Scan(&registered); err != nil {
		return fmt.Errorf("guard unregistered OSS object cleanup: %w", err)
	}
	if registered {
		return nil
	}
	target := ossDeletionTarget{
		Bucket:    cfg.Bucket,
		Endpoint:  cfg.Endpoint,
		Region:    cfg.Region,
		UseCName:  cfg.UseCName || isCustomOSSEndpoint(cfg.Endpoint),
		ObjectKey: objectKey,
		Reason:    strings.TrimSpace(reason),
	}
	if err = enqueueOSSObjectDeletionTx(ctx, tx, target); err != nil {
		return fmt.Errorf("queue unregistered OSS object cleanup: %w", err)
	}
	if err = tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit unregistered OSS object cleanup: %w", err)
	}
	return nil
}

// Commit this receipt before sending bytes whose presence would otherwise be
// unknown after a provider timeout or process exit. Random mirror keys have
// no oss_files row until registration; imported images already have one.
func scheduleOSSUploadExpiry(ctx context.Context, db databaseQuery, cfg ossConfigPayload, objectKey, reason string, fileID *int64, planned ...int64) (int64, error) {
	var n int64
	if len(planned) > 0 {
		n = planned[0]
	}
	if !validOSSKey(objectKey) {
		return 0, errInvalidCandidateKey
	}
	var id int64
	var revision []byte
	if cfg.revision != [32]byte{} {
		revision = cfg.revision[:]
	}
	// No provider write precedes the durable claim. The shared lock orders
	// staging against a settings switch, including the empty-bucket check.
	err := db.QueryRow(ctx, `insert into oss_object_deletion_outbox(
		oss_file_id,bucket,endpoint,region,use_cname,object_key,reason,next_attempt_at,planned_bytes)
		select $1,$2,$3,$4,$5,$6,$7,clock_timestamp()+interval '1 day',$8
 where $9::bytea is null or exists(select from system_settings where key='oss.aliyun' and sha256(convert_to(value::text,'UTF8'))=$9 for share) returning id`,
		fileID, cfg.Bucket, cfg.Endpoint, cfg.Region, cfg.UseCName || isCustomOSSEndpoint(cfg.Endpoint), objectKey, reason, n, revision).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, errOSSDeletionCredentialsUnavailable
	}
	return id, err
}

func enqueueOSSObjectDeletionTx(ctx context.Context, tx pgx.Tx, target ossDeletionTarget) error {
	target.Bucket = strings.TrimSpace(target.Bucket)
	target.Endpoint = strings.TrimSpace(target.Endpoint)
	target.Region = strings.TrimSpace(target.Region)
	target.ObjectKey = strings.TrimSpace(target.ObjectKey)
	if target.Bucket == "" || target.Endpoint == "" || target.Region == "" || !validOSSKey(target.ObjectKey) {
		return fmt.Errorf("OSS deletion target is incomplete")
	}
	_, err := tx.Exec(ctx, `insert into oss_object_deletion_outbox(
		oss_file_id,bucket,endpoint,region,use_cname,object_key,reason,raw_upload_binding_id,legacy_source_binding_id)
		values($1,$2,$3,$4,$5,$6,$7,$8::uuid,$9::uuid)
		on conflict(bucket,endpoint,object_key) do update set
			legacy_source_binding_id=coalesce(oss_object_deletion_outbox.legacy_source_binding_id,excluded.legacy_source_binding_id),
			raw_upload_binding_id=coalesce(oss_object_deletion_outbox.raw_upload_binding_id,excluded.raw_upload_binding_id),
			oss_file_id=case when oss_object_deletion_outbox.status in ('completed','dead')
				then coalesce(excluded.oss_file_id,oss_object_deletion_outbox.oss_file_id)
				when coalesce(excluded.raw_upload_binding_id,excluded.legacy_source_binding_id) is not null and coalesce(oss_object_deletion_outbox.raw_upload_binding_id,oss_object_deletion_outbox.legacy_source_binding_id) is null then excluded.oss_file_id
				else oss_object_deletion_outbox.oss_file_id end,
			region=case when oss_object_deletion_outbox.status in ('completed','dead')
				then excluded.region else oss_object_deletion_outbox.region end,
			use_cname=case when oss_object_deletion_outbox.status in ('completed','dead')
				then excluded.use_cname else oss_object_deletion_outbox.use_cname end,
			reason=excluded.reason,outcome='',
			status=case when oss_object_deletion_outbox.status in ('completed','dead') then 'pending' else oss_object_deletion_outbox.status end,
			attempts=case when oss_object_deletion_outbox.status in ('completed','dead') then 0 else oss_object_deletion_outbox.attempts end,
			next_attempt_at=case when oss_object_deletion_outbox.status in ('completed','dead') then now()
                when oss_object_deletion_outbox.status='pending' and oss_object_deletion_outbox.attempts=0
                and ((oss_object_deletion_outbox.reason='generated-candidate' and excluded.reason='generated-object-registration-failed')
 or (oss_object_deletion_outbox.reason='texture-candidate' and excluded.reason='minecraft-texture-transaction-aborted'))
                then now() else oss_object_deletion_outbox.next_attempt_at end,
			locked_at=case when oss_object_deletion_outbox.status in ('completed','dead') then null else oss_object_deletion_outbox.locked_at end,
			locked_by=case when oss_object_deletion_outbox.status in ('completed','dead') then '' else oss_object_deletion_outbox.locked_by end,
			last_error=case when oss_object_deletion_outbox.status in ('completed','dead') then '' else oss_object_deletion_outbox.last_error end,
			failure_class=case when oss_object_deletion_outbox.status in ('completed','dead') then '' else oss_object_deletion_outbox.failure_class end,
			deleted_at=case when oss_object_deletion_outbox.status in ('completed','dead') then null else oss_object_deletion_outbox.deleted_at end,
			dead_at=case when oss_object_deletion_outbox.status in ('completed','dead') then null else oss_object_deletion_outbox.dead_at end,
			updated_at=now()`,
		target.FileID, target.Bucket, target.Endpoint, target.Region, target.UseCName, target.ObjectKey, target.Reason, target.RawUploadBindingID, target.LegacySourceBindingID)
	return err
}

func adoptOSSCandidate(ctx context.Context, tx pgx.Tx, id int64, key string) error {
	tag, err := tx.Exec(ctx, `delete from oss_object_deletion_outbox where id=$1 and object_key=$2 and status='pending'
 and attempts=0 and next_attempt_at>clock_timestamp() and oss_file_id is null and reason in ('generated-candidate','gallery-candidate','texture-candidate')`, id, key)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return errOSSDeletionLeaseLost
	}
	return nil
}
