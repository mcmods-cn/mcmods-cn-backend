package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"mcmods-cn-backend/internal/lifecycle"
	"mcmods-cn-backend/internal/queue"
	"mcmods-cn-backend/internal/security"
)

const (
	commentLogAttachmentLeaseTTL         = 10 * time.Minute
	commentLogAttachmentRecoveryInterval = 30 * time.Second
	commentLogAttachmentRecoveryBatch    = 100
)

// The last write of an attempt runs with the job row already locked. Each
// transition checks the database wall clock after any publication/binding waits.
const liveCommentLogAttachmentLeaseSQL = `id=$1 and status='processing' and locked_by=$2 and lease_expires_at>clock_timestamp()`

var errCommentLogAttachmentLeaseLost = errors.New("comment log attachment job lease is no longer current")
var errCommentLogAttachmentUnavailable = errors.New("comment log attachment is no longer available for publication")

// Pending comments may be prepared in their own scope before approval. A
// hidden, deleted or spam comment cannot publish an attachment.
const commentLogAttachmentEligibleSQL = `parent.status in ('pending','published') and author.status='active' and parent.author_id=job.requested_by`

type CommentLogAttachmentWorker struct {
	db         *pgxpool.Pool
	queue      *queue.Client
	readSource logSourceReader
	workerID   string
}

type claimedCommentLogAttachmentJob struct {
	id, commentID, fileID, requestedBy int64
	attempts, maxAttempts              int
	lockToken                          string
}

func NewCommentLogAttachmentWorker(server *Server) *CommentLogAttachmentWorker {
	return &CommentLogAttachmentWorker{
		db: server.db, queue: server.queue, readSource: server.readLogOSSObject,
		workerID: "comment-log-worker-" + newExportID(),
	}
}

func (worker *CommentLogAttachmentWorker) Start(ctx context.Context) error {
	if worker == nil || worker.db == nil {
		return queue.ErrUnavailable
	}
	recoveryErr := lifecycle.StartRecovery(ctx, "comment_log_attachment", commentLogAttachmentRecoveryInterval, func(ctx context.Context) error {
		_, err := worker.recoverDueJobs(ctx)
		return err
	})
	if worker.queue == nil {
		return errors.Join(recoveryErr, queue.ErrUnavailable)
	}
	return errors.Join(recoveryErr, worker.queue.SubscribeTask("comment_log_attachment", worker.handleMessage))
}

func (worker *CommentLogAttachmentWorker) handleMessage(ctx context.Context, raw []byte) error {
	var message commentLogAttachmentJobMessage
	if err := json.Unmarshal(raw, &message); err != nil {
		return err
	}
	if message.JobID <= 0 {
		return errors.New("comment log attachment job ID is missing")
	}
	return worker.processJob(ctx, message.JobID)
}

func (worker *CommentLogAttachmentWorker) processJob(ctx context.Context, jobID int64) error {
	job, claimed, err := worker.claimJob(ctx, jobID)
	if err != nil || !claimed {
		return err
	}
	return worker.processClaimedJob(ctx, job)
}

func (worker *CommentLogAttachmentWorker) processClaimedJob(ctx context.Context, job claimedCommentLogAttachmentJob) error {
	var publicFileID string
	var target commentTargetInfo
	workErr := worker.db.QueryRow(ctx, `select file.public_id,parent.target_type,parent.target_id,parent.target_version_id
		from comment_log_attachment_jobs job
		join comments parent on parent.id=job.comment_id
		join users author on author.id=parent.author_id
		join comment_attachments attachment on attachment.comment_id=job.comment_id and attachment.attachment_file_id=job.attachment_file_id
		join oss_files file on file.id=attachment.attachment_file_id
		where job.id=$1 and job.status='processing' and job.locked_by=$2 and `+commentLogAttachmentEligibleSQL, job.id, job.lockToken).
		Scan(&publicFileID, &target.Type, &target.InternalID, &target.VersionID)
	if errors.Is(workErr, pgx.ErrNoRows) {
		workErr = errCommentLogAttachmentUnavailable
	}
	if workErr == nil {
		workErr = requireCommentLogAttachmentTarget(ctx, worker.db, target, job.requestedBy)
	}
	var prepared preparedFileLogShare
	if workErr == nil {
		var release func()
		release, workErr = reserveMedia(ctx, 384<<20)
		if workErr == nil {
			defer release()
		}
	}
	if workErr == nil {
		prepared, workErr = prepareFileLogShare(ctx, worker.db, worker.readSource, job.requestedBy, publicFileID, &job.commentID)
	}
	if workErr == nil {
		workErr = worker.completeJob(ctx, job, prepared)
	}
	if workErr == nil {
		return nil
	}
	var invalid permanentLogInputError
	if errors.As(workErr, &invalid) {
		workErr = permanentLogInputError{fmt.Errorf("invalid log source sha256=%s redaction_version=%d: %w", prepared.Digest, logRedactionVersion, invalid.error)}
	}
	persistErr := worker.failJob(ctx, job, workErr)
	return errors.Join(workErr, persistErr)
}

func requireCommentLogAttachmentTarget(ctx context.Context, queryer permissionQuery, target commentTargetInfo, requester int64) error {
	rules, err := resolveUsersRootPermissionsQuery(ctx, queryer, []int64{requester})
	if err != nil {
		return err
	}
	claims := security.Claims{Subject: requester, PermissionRules: rules[requester].Permissions}
	if !claimsAllow(claims, "comment.create") || claimsExplicitlyAllow(claims, "account.banned") {
		return errCommentLogAttachmentUnavailable
	}
	_, err = resolveCommentTargetByInternalWithQueryer(ctx, queryer, target.Type, target.InternalID, target.VersionID, claims)
	if errors.Is(err, pgx.ErrNoRows) {
		return errCommentLogAttachmentUnavailable
	}
	return err
}

func (worker *CommentLogAttachmentWorker) claimJob(ctx context.Context, jobID int64) (claimedCommentLogAttachmentJob, bool, error) {
	job := claimedCommentLogAttachmentJob{id: jobID, lockToken: worker.workerID + ":" + newExportID()}
	const due = `attempts<max_attempts and (
 (status='queued' and next_attempt_at<=now()) or
 (status='processing' and coalesce(lease_expires_at,updated_at)<=now()))`
	where := "id=$3 and " + due
	args := []any{job.lockToken, pgInterval(commentLogAttachmentLeaseTTL)}
	if jobID == 0 {
		where = `id=(select id from comment_log_attachment_jobs where ` + due + `
 order by case when status='processing' then coalesce(lease_expires_at,updated_at) else next_attempt_at end,id
 limit 1 for update skip locked)`
	} else {
		args = append(args, jobID)
	}
	err := worker.db.QueryRow(ctx, `update comment_log_attachment_jobs set
 status='processing',attempts=attempts+1,started_at=coalesce(started_at,now()),finished_at=null,
 locked_by=$1,lease_expires_at=clock_timestamp()+$2::interval,updated_at=clock_timestamp()
 where `+where+` returning id,comment_id,attachment_file_id,requested_by,attempts,max_attempts`, args...).Scan(
		&job.id, &job.commentID, &job.fileID, &job.requestedBy, &job.attempts, &job.maxAttempts)
	if errors.Is(err, pgx.ErrNoRows) {
		return claimedCommentLogAttachmentJob{}, false, nil
	}
	if err != nil {
		return claimedCommentLogAttachmentJob{}, false, err
	}
	return job, true, nil
}

func (worker *CommentLogAttachmentWorker) completeJob(ctx context.Context, job claimedCommentLogAttachmentJob, prepared preparedFileLogShare) error {
	if prepared.CommentScopeID == nil || *prepared.CommentScopeID != job.commentID || prepared.FileID != job.fileID {
		return errCommentLogAttachmentUnavailable
	}
	tx, err := worker.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	// Serialize against moderation, banning and attachment removal before
	// creating a share. A new lease cannot win while these rows are locked.
	var eligible bool
	var target commentTargetInfo
	err = tx.QueryRow(ctx, `with owned as materialized (
		select job.lease_expires_at,parent.target_type,parent.target_id,parent.target_version_id,
		       (`+commentLogAttachmentEligibleSQL+`) eligible from comments parent
		join users author on author.id=parent.author_id
		join comment_attachments attachment on attachment.comment_id=parent.id
		join comment_log_attachment_jobs job on job.comment_id=attachment.comment_id and job.attachment_file_id=attachment.attachment_file_id
		where parent.id=$1 and attachment.attachment_file_id=$2 and job.id=$3 and job.requested_by=$4
		and job.status='processing' and job.locked_by=$5
		for share of parent,attachment,author for update of job
	) select eligible,target_type,target_id,target_version_id from owned where lease_expires_at>clock_timestamp()`,
		job.commentID, prepared.FileID, job.id, job.requestedBy, job.lockToken).Scan(&eligible, &target.Type, &target.InternalID, &target.VersionID)
	if errors.Is(err, pgx.ErrNoRows) {
		return errCommentLogAttachmentLeaseLost
	}
	if err != nil {
		return err
	}
	if !eligible {
		return errCommentLogAttachmentUnavailable
	}
	if err = requireCommentLogAttachmentTarget(ctx, tx, target, job.requestedBy); err != nil {
		return err
	}
	share, err := publishFileLogShareTx(ctx, tx, job.requestedBy, prepared, time.Now().UTC().AddDate(1, 0, 0))
	if err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, `insert into comment_log_bindings(comment_id,attachment_file_id,log_share_id)
		values($1,$2,$3)
		on conflict(comment_id,attachment_file_id) do update set log_share_id=excluded.log_share_id`,
		job.commentID, job.fileID, share.id)
	if err != nil || tag.RowsAffected() != 1 {
		return errors.Join(err, errors.New("comment log binding was not persisted"))
	}
	tag, err = tx.Exec(ctx, `update comment_attachments set kind='log',processing_status='ready'
		where comment_id=$1 and attachment_file_id=$2`, job.commentID, job.fileID)
	if err != nil || tag.RowsAffected() != 1 {
		return errors.Join(err, errors.New("comment log attachment was not finalized"))
	}
	// Reads or writes above can wait on another transaction. Recheck target
	// visibility before making the scoped result and attachment ready together.
	if err = requireCommentLogAttachmentTarget(ctx, tx, target, job.requestedBy); err != nil {
		return err
	}
	tag, err = tx.Exec(ctx, `update comment_log_attachment_jobs set
		status='completed',next_attempt_at=clock_timestamp(),lease_expires_at=null,locked_by='',last_error='',finished_at=clock_timestamp(),updated_at=clock_timestamp()
		where `+liveCommentLogAttachmentLeaseSQL, job.id, job.lockToken)
	return commitCommentLogAttachmentAttempt(ctx, tx, tag, err)
}

func (worker *CommentLogAttachmentWorker) failJob(ctx context.Context, job claimedCommentLogAttachmentJob, cause error) error {
	tx, err := worker.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var attempts, maxAttempts int
	err = tx.QueryRow(ctx, `with owned as materialized (
		select attempts,max_attempts,lease_expires_at from comment_log_attachment_jobs
		where id=$1 and status='processing' and locked_by=$2 for update
	) select attempts,max_attempts from owned where lease_expires_at>clock_timestamp()`, job.id, job.lockToken).Scan(&attempts, &maxAttempts)
	if errors.Is(err, pgx.ErrNoRows) {
		return errCommentLogAttachmentLeaseLost
	}
	if err != nil {
		return err
	}
	lastError := truncateRunes(cause.Error(), 1000)
	var tag pgconn.CommandTag
	var invalid permanentLogInputError
	if attempts >= maxAttempts || errors.As(cause, &invalid) {
		if _, err = tx.Exec(ctx, `update comment_attachments set kind='log',processing_status='failed'
			where comment_id=$1 and attachment_file_id=$2`, job.commentID, job.fileID); err != nil {
			return err
		}
		tag, err = tx.Exec(ctx, `update comment_log_attachment_jobs set
			status='failed',lease_expires_at=null,locked_by='',last_error=$3,finished_at=clock_timestamp(),updated_at=clock_timestamp()
			where `+liveCommentLogAttachmentLeaseSQL, job.id, job.lockToken, lastError)
	} else {
		delay := commentLogAttachmentRetryDelay(attempts)
		tag, err = tx.Exec(ctx, `update comment_log_attachment_jobs set
			status='queued',next_attempt_at=clock_timestamp()+$3::interval,lease_expires_at=null,locked_by='',last_error=$4,updated_at=clock_timestamp()
			where `+liveCommentLogAttachmentLeaseSQL, job.id, job.lockToken, pgInterval(delay), lastError)
	}
	return commitCommentLogAttachmentAttempt(ctx, tx, tag, err)
}

func commitCommentLogAttachmentAttempt(ctx context.Context, tx pgx.Tx, tag pgconn.CommandTag, err error) error {
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return errCommentLogAttachmentLeaseLost
	}
	return tx.Commit(ctx)
}

func commentLogAttachmentRetryDelay(attempts int) time.Duration {
	if attempts < 1 {
		attempts = 1
	}
	delay := 10 * time.Second
	for current := 1; current < attempts && delay < 10*time.Minute; current++ {
		delay *= 2
	}
	if delay > 10*time.Minute {
		return 10 * time.Minute
	}
	return delay
}

func (worker *CommentLogAttachmentWorker) recoverDueJobs(ctx context.Context) (int, error) {
	// A worker can crash after claiming the final attempt. These expired leases
	// cannot be claimed again, but must still leave processing and expose a
	// terminal failure to the UI.
	if _, err := worker.db.Exec(ctx, `with expired as materialized (
		select id from comment_log_attachment_jobs
		where status='processing' and attempts>=max_attempts and coalesce(lease_expires_at,updated_at)<=now()
		order by coalesce(lease_expires_at,updated_at),id for update skip locked limit $1
	), failed as (
		update comment_log_attachment_jobs job set status='failed',lease_expires_at=null,locked_by='',
		last_error='worker lease expired after the final attempt',finished_at=now(),updated_at=now()
		from expired where job.id=expired.id
		returning job.comment_id,job.attachment_file_id
	)
	update comment_attachments attachment set kind='log',processing_status='failed'
	from failed where attachment.comment_id=failed.comment_id and attachment.attachment_file_id=failed.attachment_file_id`, commentLogAttachmentRecoveryBatch); err != nil {
		return 0, err
	}
	// Acquire a runtime concurrency slot *before* starting a lease. A slow
	// download must not age leases waiting behind it in another goroutine.
	const parallelism = 4
	var slots atomic.Int32
	var group sync.WaitGroup
	var counts [parallelism]int
	var failures [parallelism]error
	for i := range parallelism {
		group.Go(func() {
			for slots.Add(1) <= commentLogAttachmentRecoveryBatch {
				var job claimedCommentLogAttachmentJob
				var claimed bool
				err := runDatabaseRecoveryTask(ctx, worker.queue, "comment_log_attachment", func(work context.Context) error {
					var err error
					job, claimed, err = worker.claimJob(work, 0)
					if err != nil || !claimed {
						return err
					}
					return worker.processClaimedJob(work, job)
				})
				if errors.Is(err, queue.ErrTaskDisabled) {
					return
				}
				if err != nil {
					failures[i] = errors.Join(failures[i], fmt.Errorf("process comment log attachment job %d: %w", job.id, err))
				}
				if !claimed {
					return
				}
				counts[i]++
			}
		})
	}
	group.Wait()
	total := 0
	for _, count := range counts {
		total += count
	}
	return total, errors.Join(failures[:]...)
}
