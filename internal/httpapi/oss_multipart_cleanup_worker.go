package httpapi

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync/atomic"
	"time"

	aliyunoss "github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"mcmods-cn-backend/internal/config"
	"mcmods-cn-backend/internal/lifecycle"
)

const (
	ossMultipartCleanupPollInterval = time.Minute
	ossMultipartCleanupLease        = 2 * time.Minute
	ossMultipartCleanupBatchSize    = 32
)

type ossMultipartCleanupJob struct {
	Uncertain                bool
	Size                     int64
	SHA                      string
	ID                       int64
	Attempts, MaxAttempts    int
	Bucket, Endpoint, Region string
	UseCName                 bool
	ObjectKey, UploadID      string
	LockToken                string
}

type OSSMultipartCleanupWorker struct {
	nextClaim      atomic.Uint32
	server         *Server
	workerID       string
	providerWorker bool
	abortFn        func(context.Context, ossMultipartCleanupJob) error
}

func NewOSSMultipartCleanupWorker(cfg config.Config, db *pgxpool.Pool) *OSSMultipartCleanupWorker {
	worker := &OSSMultipartCleanupWorker{server: &Server{cfg: cfg, db: db}, workerID: "oss-multipart-cleanup-" + newExportID()}
	worker.providerWorker = true
	worker.abortFn = worker.abortProviderUpload
	return worker
}

func (worker *OSSMultipartCleanupWorker) Start(ctx context.Context) error {
	if worker == nil || worker.server == nil || worker.server.db == nil {
		return nil
	}
	if err := worker.checkBucketLifecycle(ctx, true); err != nil && worker.server.cfg.OSSStartupPolicy != "capability" {
		return err
	}
	lifecycle.Go(ctx, func() { worker.run(ctx) })
	lifecycle.Go(ctx, func() { worker.run(ctx, true) })
	return nil
}

// ValidateBucketLifecycle checks upload safety without starting a cleanup worker.
func (worker *OSSMultipartCleanupWorker) ValidateBucketLifecycle(ctx context.Context) error {
	return worker.validateBucketLifecycle(ctx)
}

func (worker *OSSMultipartCleanupWorker) validateBucketLifecycle(ctx context.Context) error {
	return worker.checkBucketLifecycle(ctx, false)
}
func (worker *OSSMultipartCleanupWorker) checkBucketLifecycle(ctx context.Context, reuse bool) error {
	s := worker.server
	gate := s.cfg.OSSGate
	if gate != nil {
		gate.Check.Lock()
		defer gate.Check.Unlock()
	}
	check, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	cfg, err := readOSSConfig(check, s.db, s.cfg.SettingsEncryptionKey, s.cfg.SettingsEncryptionKeyPrevious)
	if err != nil {
		gate.Publish(OSSFailureState(err), cfg.revision)
		return err
	}
	cfg.environment = s.cfg.Env
	if prior := gate.Health(); reuse && !prior.Blocked() && !prior.CheckedAt.IsZero() && time.Since(prior.CheckedAt) < 15*time.Second && prior.Revision == cfg.revision {
		return nil
	}
	state := "ready"
	if !cfg.Enabled {
		state = "disabled"
		if cfg.revision == [32]byte{} {
			state = "unconfigured"
		}
	} else if err = checkOSSLifecycleOnce(check, cfg); err != nil {
		gate.Publish(storagePolicyError(err), cfg.revision)
		return &OSSConfigError{storagePolicyError(err), err}
	}
	gate.Publish(state, cfg.revision)
	return nil
}
func verifyOSSLifecycle(ctx context.Context, cfg ossConfigPayload) error {
	if !cfg.Enabled {
		return nil
	}
	if cfg.AccessKeyID == "" || cfg.AccessKeySecret == "" || cfg.Bucket == "" || cfg.Endpoint == "" || cfg.Region == "" {
		return errOSSConfigurationUnavailable
	}
	if err := validateStoredOrigin(cfg, cfg.environment); err != nil {
		return err
	}
	if err := checkPrivateDelivery(cfg); err != nil {
		return err
	}
	checkContext, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	client := newOSSClient(cfg, cfg.Endpoint, cfg.UseCName || isCustomOSSEndpoint(cfg.Endpoint))
	if view := inspectBucketAccess(checkContext, cfg, cfg.environment); view["state"] != "private" {
		return lifecycleViolation(view["state"].(string))
	}
	if err := requireUnversioned(checkContext, client, cfg.Bucket); err != nil {
		return err
	}
	result, err := client.GetBucketLifecycle(checkContext, &aliyunoss.GetBucketLifecycleRequest{Bucket: aliyunoss.Ptr(cfg.Bucket)})
	if err != nil {
		return fmt.Errorf("verify OSS multipart lifecycle: %w", err)
	}
	if result.LifecycleConfiguration == nil {
		return lifecycleViolation("missing")
	}
	return checkMultipartRules(result.LifecycleConfiguration.Rules, cfg.Prefix)
}

func hasBoundedOSSMultipartLifecycle(rules []aliyunoss.LifecycleRule, objectPrefix string) bool {
	return checkMultipartRules(rules, objectPrefix) == nil
}

// Report the closest matching rule regardless of provider ordering.
func checkMultipartRules(rules []aliyunoss.LifecycleRule, objectPrefix string) error {
	prefix := ossRoot(objectPrefix) + "/"
	best := 0
	covered := false
	for _, rule := range rules {
		if rule.Expiration != nil && (rule.Status == nil || !strings.EqualFold(*rule.Status, "Disabled")) && (rule.Prefix == nil || strings.HasPrefix(prefix, *rule.Prefix) || strings.HasPrefix(*rule.Prefix, prefix)) {
			return lifecycleViolation("expiration")
		}
		if rule.AbortMultipartUpload == nil {
			continue
		}
		best = max(best, 1)
		if rule.Status == nil || !strings.EqualFold(*rule.Status, "Enabled") {
			continue
		}
		best = max(best, 2)
		if rule.Prefix != nil && !strings.HasPrefix(prefix, *rule.Prefix) {
			continue
		}
		best = max(best, 3)
		if rule.Filter != nil || len(rule.Tags) != 0 {
			continue
		}
		best = max(best, 4)
		days := rule.AbortMultipartUpload.Days
		if days != nil && *days >= 1 && *days <= 7 {
			covered = true
		}
	}
	if covered {
		return nil
	}
	return [...]lifecycleViolation{"missing", "disabled", "prefix", "filtered", "days"}[best]
}

func (worker *OSSMultipartCleanupWorker) run(ctx context.Context, reconcile ...bool) {
	ticker := time.NewTicker(ossMultipartCleanupPollInterval)
	defer ticker.Stop()
	lifecycle.Run(ctx, func() { worker.drain(ctx, reconcile...) })
	for {
		select {
		case <-lifecycle.Stopping(ctx):
			return
		case <-ticker.C:
			lifecycle.Run(ctx, func() { worker.drain(ctx, reconcile...) })
		}
	}
}

func (worker *OSSMultipartCleanupWorker) drain(ctx context.Context, reconcile ...bool) {
	if worker.server.cfg.OSSGate.Blocked() || worker.providerWorker && !worker.server.ossWorkReady(ctx) {
		return
	}
	if len(reconcile) > 0 {
		for i := 0; i < ossMultipartCleanupBatchSize && lifecycle.CanClaim(ctx); i++ {
			more, err := worker.server.retireExpiredUpload(ctx)
			if err != nil {
				log.Printf("expire OSS ticket: %v", classifyOSSDeletionFailure(err).class)
				break
			}
			if !more {
				break
			}
		}
		for i := 0; i < ossMultipartCleanupBatchSize && lifecycle.CanClaim(ctx); i++ {
			more, err := worker.server.recoverOSSByteBindingAttempt(ctx)
			if err != nil {
				log.Printf("recover OSS upload byte binding: %v", classifyOSSDeletionFailure(err).class)
				if more {
					continue
				}
				break
			}
			if !more {
				break
			}
		}
		for i := 0; i < ossMultipartCleanupBatchSize && lifecycle.CanClaim(ctx); i++ {
			more, err := worker.server.reconcileOSSByteBindingCleanup(ctx, i%2 == 0)
			if err != nil {
				log.Printf("reconcile OSS upload candidate cleanup: %v", classifyOSSDeletionFailure(err).class)
				if more {
					continue
				}
				break
			}
			if !more {
				break
			}
		}
		return
	}
	if _, err := worker.deadLetterExhausted(ctx); err != nil {
		log.Printf("dead-letter exhausted OSS multipart sessions: %v", classifyOSSDeletionFailure(err).class)
		return
	}
	for processed := 0; processed < ossMultipartCleanupBatchSize; processed++ {
		if !lifecycle.CanClaim(ctx) {
			return
		}
		job, err := worker.claim(ctx)
		if errors.Is(err, pgx.ErrNoRows) || ctx.Err() != nil {
			return
		}
		if err != nil {
			log.Printf("claim OSS multipart cleanup: %v", classifyOSSDeletionFailure(err).class)
			return
		}
		if job.Uncertain {
			var recovered bool
			recovered, err = worker.recoverMergedUpload(ctx, job)
			if recovered && err == nil {
				continue
			}
		}
		if err == nil {
			err = worker.abortFn(ctx, job)
		}
		if err == nil && job.Uncertain {
			var recovered bool
			recovered, err = worker.recoverMergedUpload(ctx, job)
			if recovered && err == nil {
				continue
			}
		}
		if err != nil {
			if _, persistErr := worker.recordFailure(ctx, job, err); persistErr != nil {
				log.Printf("persist OSS multipart cleanup failure %d: %v", job.ID, classifyOSSDeletionFailure(persistErr).class)
			}
			continue
		}
		if err = worker.complete(ctx, job); err != nil {
			log.Printf("complete OSS multipart cleanup %d: %v", job.ID, classifyOSSDeletionFailure(err).class)
		}
	}
}

func (worker *OSSMultipartCleanupWorker) claim(ctx context.Context) (ossMultipartCleanupJob, error) {
	job := ossMultipartCleanupJob{LockToken: worker.workerID + ":" + newExportID()}
	// Each head is an ordered index probe. Rotate priority even under a permanent backlog.
	heads := multipartClaimHeads
	first := int(worker.nextClaim.Add(1)-1) % len(heads)
	for i := range heads {
		err := worker.server.db.QueryRow(ctx, multipartClaimSQL(heads[(first+i)%len(heads)]),
			int(ossMultipartCleanupLease/time.Second), job.LockToken).
			Scan(&job.ID, &job.Bucket, &job.Endpoint, &job.Region, &job.UseCName, &job.ObjectKey, &job.UploadID, &job.Attempts, &job.MaxAttempts, &job.Uncertain, &job.Size, &job.SHA)
		if !errors.Is(err, pgx.ErrNoRows) {
			return job, err
		}
	}
	return job, pgx.ErrNoRows
}

func (worker *OSSMultipartCleanupWorker) abortProviderUpload(ctx context.Context, job ossMultipartCleanupJob) error {
	cfg, readErr := worker.server.ossConfigFromSettingsStrictWithQueryer(ctx, worker.server.db)
	if readErr != nil {
		return readErr
	}
	if !cfg.Enabled || cfg.AccessKeyID == "" || cfg.AccessKeySecret == "" {
		return errOSSDeletionCredentialsUnavailable
	}
	if !fileMatchesConfig(cfg, job.Bucket, job.Endpoint, job.Region) {
		return errOSSDeletionCredentialsUnavailable
	}
	client := newOSSClient(cfg, cfg.Endpoint, cfg.UseCName || isCustomOSSEndpoint(cfg.Endpoint))
	return abortOSSMultipartUpload(ctx, client, cfg, job.ObjectKey, job.UploadID)
}

func (worker *OSSMultipartCleanupWorker) complete(ctx context.Context, job ossMultipartCleanupJob) error {
	return worker.server.finishOSSMultipartAbort(ctx, ossMultipartSettlement{ID: job.ID, Token: job.LockToken})
}

func (worker *OSSMultipartCleanupWorker) recordFailure(ctx context.Context, job ossMultipartCleanupJob, abortErr error) (string, error) {
	decision := classifyOSSDeletionFailure(abortErr)
	if decision.class == "configuration" {
		var state string
		err := worker.server.db.QueryRow(ctx, lockedMultipartLeaseSQL+`update oss_multipart_sessions set status='cleanup_pending',attempts=greatest(0,attempts-1),failure_class='configuration',locked_by='',lease_expires_at=null,next_attempt_at=now()+interval '1 minute',updated_at=now() where id=(select id from locked_session where lease_expires_at>clock_timestamp()) and locked_by=$2 and status='aborting' returning status`, job.ID, job.LockToken).Scan(&state)
		return state, err
	}
	dead := !decision.retryable || job.Attempts >= job.MaxAttempts
	state := "cleanup_pending"
	if dead {
		state = "dead"
	}
	tx, err := worker.server.db.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback(ctx)
	var persisted string
	err = tx.QueryRow(ctx, lockedMultipartLeaseSQL+`update oss_multipart_sessions set status=$3,next_attempt_at=$4,
		locked_by='',lease_expires_at=null,last_error=$5,failure_class=$6,
		dead_at=case when $3='dead' then now() else null end,updated_at=now()
		where id=(select id from locked_session where lease_expires_at>clock_timestamp()) and status='aborting' and locked_by=$2 returning status`,
		job.ID, job.LockToken, state, time.Now().Add(ossDeletionRetryDelay(job.Attempts)),
		truncateOSSDeletionError(abortErr), decision.class).Scan(&persisted)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", errOSSMultipartSessionLeaseLost
	}
	if err != nil {
		return "", err
	}
	if persisted == "dead" {
		if _, err = tx.Exec(ctx, `insert into app_logs(category,level,action,target,payload)
			values('infrastructure','error','oss_multipart_cleanup_dead',$1::text,jsonb_build_object(
				'attempts',$2::integer,'maxAttempts',$3::integer,'failureClass',$4::text,'lastError',$5::text))`,
			fmt.Sprintf("%d", job.ID), job.Attempts, job.MaxAttempts, decision.class, truncateOSSDeletionError(abortErr)); err != nil {
			return "", err
		}
	}
	if err = tx.Commit(ctx); err != nil {
		return "", err
	}
	return persisted, nil
}

func (worker *OSSMultipartCleanupWorker) deadLetterExhausted(ctx context.Context) (int, error) {
	tx, err := worker.server.db.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	rows, err := tx.Query(ctx, `select id,attempts,max_attempts from oss_multipart_sessions
		where attempts>=max_attempts and (status in ('active','cleanup_pending') or
			(status in ('completing','aborting') and lease_expires_at<now()))
		order by updated_at,id for update skip locked limit $1`, ossMultipartCleanupBatchSize)
	if err != nil {
		return 0, err
	}
	type exhausted struct {
		id                    int64
		attempts, maxAttempts int
	}
	jobs := make([]exhausted, 0)
	for rows.Next() {
		var job exhausted
		if err = rows.Scan(&job.id, &job.attempts, &job.maxAttempts); err != nil {
			rows.Close()
			return 0, err
		}
		jobs = append(jobs, job)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return 0, err
	}
	const message = "OSS multipart cleanup lease expired after the maximum number of attempts"
	for _, job := range jobs {
		if _, err = tx.Exec(ctx, `update oss_multipart_sessions set status='dead',dead_at=now(),locked_by='',
			lease_expires_at=null,last_error=$2,failure_class='worker_lost',updated_at=now() where id=$1`, job.id, message); err != nil {
			return 0, err
		}
		if _, err = tx.Exec(ctx, `insert into app_logs(category,level,action,target,payload)
			values('infrastructure','error','oss_multipart_cleanup_dead',$1::text,jsonb_build_object(
				'attempts',$2::integer,'maxAttempts',$3::integer,'failureClass','worker_lost','lastError',$4::text))`,
			fmt.Sprintf("%d", job.id), job.attempts, job.maxAttempts, message); err != nil {
			return 0, err
		}
	}
	if err = tx.Commit(ctx); err != nil {
		return 0, err
	}
	return len(jobs), nil
}

func (s *Server) ossWorkReady(ctx context.Context) bool {
	cfg, err := s.ossConfigFromSettingsStrictWithQueryer(ctx, s.db)
	if err != nil {
		return false
	}
	_, err = configuredOSSClient(cfg, cfg.UseCName)
	return err == nil
}

// A lost Complete response is not an abort. Check again after Abort to close
// the race with a provider finishing the merge just after the first lookup.
func (w *OSSMultipartCleanupWorker) recoverMergedUpload(ctx context.Context, j ossMultipartCleanupJob) (bool, error) {
	cfg, err := w.server.ossConfigFromSettingsStrictWithQueryer(ctx, w.server.db)
	if err != nil || !fileMatchesConfig(cfg, j.Bucket, j.Endpoint, j.Region) {
		return false, errOSSDeletionCredentialsUnavailable
	}
	client, err := configuredOSSClient(cfg, cfg.UseCName)
	if err != nil {
		return false, err
	}
	check, stop := context.WithTimeout(ctx, ossReadBudget(j.Size))
	defer stop()
	head, err := client.HeadObject(check, &aliyunoss.HeadObjectRequest{Bucket: &j.Bucket, Key: &j.ObjectKey})
	if err != nil {
		if confirmOSSAbsent(check, client, j.Bucket, j.ObjectKey) == nil {
			return false, nil
		}
		return false, err
	}
	valid := completedOSSMultipartObjectMatches(head, j.Size, j.SHA)
	if valid {
		err = withOSSLeaseRenewal(check, ossMultipartCleanupLease/4, func(c context.Context) error {
			tag, e := w.server.db.Exec(c, lockedMultipartLeaseSQL+`update oss_multipart_sessions set lease_expires_at=clock_timestamp()+interval '2 minutes' where id=(select id from locked_session where lease_expires_at>clock_timestamp()) and locked_by=$2 and status='aborting'`, j.ID, j.LockToken)
			if e == nil && tag.RowsAffected() != 1 {
				return errOSSMultipartSessionLeaseLost
			}
			return e
		}, func(c context.Context) error {
			return verifyOSSUploadedSourceBytes(c, client, cfg, j.ObjectKey, j.Size, j.SHA)
		})
		if err != nil && !errors.Is(err, errOSSByteMismatch) {
			return false, err
		}
		valid = err == nil
	}
	tx, err := w.server.db.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)
	if err = lockOSSOriginalUploadKeyTx(ctx, tx, cfg, j.ObjectKey); err != nil {
		return false, err
	}
	state, reason := "issued", ""
	if !valid {
		state, reason = "quarantined", "merged object byte conflict"
	}
	tag, err := tx.Exec(ctx, lockedMultipartLeaseSQL+`update oss_multipart_sessions set status='completed',merge_uncertain=false,completed_at=now(),locked_by='',lease_expires_at=null,updated_at=now(),last_error=$3 where id=(select id from locked_session where lease_expires_at>clock_timestamp()) and locked_by=$2 and status='aborting'`, j.ID, j.LockToken, reason)
	if err != nil {
		return false, err
	}
	if tag.RowsAffected() != 1 {
		return false, errOSSMultipartSessionLeaseLost
	}
	if _, err = tx.Exec(ctx, `update oss_upload_intents set state=$2,cleanup_after=now()+interval '24 hours' where object_key=$1 and state='issued' and upload_id=$3`, j.ObjectKey, state, j.UploadID); err != nil {
		return false, err
	}
	if valid {
		if _, err = tx.Exec(ctx, `update blueprints set upload_expires_at=now()+interval '24 hours' where original_object_key=$1 and status='uploading'`, j.ObjectKey); err != nil {
			return false, err
		}
	}
	return true, tx.Commit(ctx)
}

var multipartClaimHeads = [...]string{
	"status='active' and expires_at<=statement_timestamp() order by expires_at,id",
	"status='cleanup_pending' and next_attempt_at<=statement_timestamp() order by next_attempt_at,id",
	"status='aborting' and lease_expires_at<statement_timestamp() order by lease_expires_at,id",
	"status='completing' and greatest(expires_at,lease_expires_at)<statement_timestamp() and lease_expires_at is not null order by greatest(expires_at,lease_expires_at),id",
}

func multipartClaimSQL(head string) string {
	return `update oss_multipart_sessions set status='aborting',attempts=attempts+1,
		locked_by=$2,lease_expires_at=now()+make_interval(secs => $1),updated_at=now()
		where id=(select id from oss_multipart_sessions where attempts<max_attempts and ` + head + ` for update skip locked limit 1)
 returning id,bucket,endpoint,region,use_cname,object_key,upload_id,attempts,max_attempts,merge_uncertain,size_bytes,sha256`
}

func requireUnversioned(ctx context.Context, client *aliyunoss.Client, bucket string) error {
	result, err := client.GetBucketVersioning(ctx, &aliyunoss.GetBucketVersioningRequest{Bucket: &bucket})
	if err != nil || result == nil {
		return lifecycleViolation("unknown")
	}
	if result.VersionStatus != nil && *result.VersionStatus != "" {
		return lifecycleViolation("versioned")
	}
	return nil
}
