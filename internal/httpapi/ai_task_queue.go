package httpapi

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"

	"mcmods-cn-backend/internal/queue"
	"mcmods-cn-backend/internal/security"
)

const (
	aiTaskRecoveryInterval = time.Minute
	aiTaskStaleAfter       = 15 * time.Minute
	aiTaskRecoveryBatch    = 100
)

type aiTaskExecutionKey struct{}

type aiTaskExecution struct {
	ID      int64
	Started time.Time
}

var errAITaskExecutionLost = errors.New("AI task execution was canceled or superseded")
var errAIExecutionPolicy = errors.New("AI task requester or translation source is no longer eligible")

func claimAITaskExecution(ctx context.Context, db databaseQuery, taskID int64) (aiTaskExecution, error) {
	run := aiTaskExecution{ID: taskID}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	err := db.QueryRow(ctx, `with claimed as (update ai_tasks
		set status='running',started_at=clock_timestamp(),finished_at=null,error='',updated_at=now()
		where id=$1 and status in ('queued','retrying') returning id,started_at), recorded as(
 insert into ai_task_logs(task_id,level,event,message) select id,'info','task_started','AI task claimed' from claimed)
 select started_at from claimed`, taskID).Scan(&run.Started)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		countAIAuditFailure("task_started")
	}
	return run, err
}

// The task lock fences recovery. Read current actor and RBAC on the same
// transaction connection before reserving a supplier call or writing a result.
func authorizeAITaskExecutionTx(ctx context.Context, tx pgx.Tx) (security.Claims, error) {
	var actor security.Claims
	run, ok := ctx.Value(aiTaskExecutionKey{}).(aiTaskExecution)
	if !ok {
		return actor, nil // Synchronous crawler budget and direct persistence callers.
	}
	var started *time.Time
	var status, taskType string
	var reserved int64
	if err := tx.QueryRow(ctx, `select status,started_at,task_type,case when quota_channel='user' then greatest(quota_reserved_tokens,1) else 0 end,coalesce(created_by,0)
		from ai_tasks where id=$1 for update`, run.ID).Scan(&status, &started, &taskType, &reserved, &actor.Subject); err != nil {
		return actor, err
	}
	if status != "running" || started == nil || !started.Equal(run.Started) {
		return actor, errAITaskExecutionLost
	}
	return authorizeAIRequesterTx(ctx, tx, actor.Subject, taskType, reserved)
}

func authorizeAIRequesterTx(ctx context.Context, tx pgx.Tx, actorID int64, taskType string, reserved int64) (security.Claims, error) {
	actor := security.Claims{Subject: actorID}
	err := tx.QueryRow(ctx, `select public_id from users where id=$1 and status='active' for share`, actor.Subject).Scan(&actor.PublicSubject)
	if errors.Is(err, pgx.ErrNoRows) {
		return actor, errAIExecutionPolicy
	}
	if err != nil {
		return actor, err
	}
	resolved, err := resolveUsersRootPermissionsQuery(ctx, tx, []int64{actor.Subject})
	if err != nil {
		return actor, err
	}
	actor.PermissionRules = resolved[actor.Subject].Permissions
	if claimsExplicitlyAllow(actor, "account.banned") {
		return actor, errAIExecutionPolicy
	}
	// User translation routes reserve a positive allowance in the task row.
	// Generic admin tasks carry no user reservation and retain their enqueue gate.
	if reserved == 0 && !claimsAllow(actor, "ai.task.enqueue") {
		return actor, errAIExecutionPolicy
	}
	if reserved > 0 {
		limit := int64(claimsNumericPermissionValue(actor, "user.ai.daily_token_limit"))
		if limit != int64(maxPermissionValue) && reserved > limit {
			return actor, errAIExecutionPolicy
		}
	}
	switch taskType {
	case aiTaskContentTranslation:
		if !claimsAllow(actor, "content.translate") {
			return actor, errAIExecutionPolicy
		}
	case aiTaskNotificationTranslation:
		if !claimsAllow(actor, "notification.translate") {
			return actor, errAIExecutionPolicy
		}
	default:
		if !claimsAllow(actor, "ai.task.enqueue") {
			return actor, errAIExecutionPolicy
		}
	}
	return actor, nil
}

func enqueueAITaskTx(ctx context.Context, tx pgx.Tx, eventType string, taskID int64, taskUID, taskType, traceID string) error {
	if err := recordAITaskTx(ctx, tx, taskID, "info", "task_queued", "AI task queued in reliable outbox", aiTaskMessage{TaskID: taskID, TaskUID: taskUID, TaskType: taskType}); err != nil {
		return err
	}
	_, err := queue.EnqueueTx(ctx, tx, "ai", eventType, "ai_task", taskUID, traceID, aiTaskMessage{
		TaskID: taskID, TaskUID: taskUID, TaskType: taskType,
	})
	return err
}

type recoverableAITask struct {
	ID       int64
	UID      string
	TaskType string
	Status   string
}

func recoverAITaskOutboxTx(ctx context.Context, tx pgx.Tx, staleAfter time.Duration, limit int) (int, error) {
	if staleAfter <= 0 {
		staleAfter = aiTaskStaleAfter
	}
	if limit < 1 || limit > 500 {
		limit = aiTaskRecoveryBatch
	}
	rows, err := tx.Query(ctx, `select task.id,task.task_uid,task.task_type,task.status
		from ai_tasks task
		where (task.status in ('queued','retrying') and not exists(
			select 1 from nats_outbox event where event.aggregate_type='ai_task' and event.aggregate_id=task.task_uid
		)) or (task.status='running' and task.updated_at<now()-$1::interval)
		order by task.updated_at,task.id for update of task skip locked limit $2`, fmt.Sprintf("%f seconds", staleAfter.Seconds()), limit)
	if err != nil {
		return 0, err
	}
	tasks := make([]recoverableAITask, 0, limit)
	for rows.Next() {
		var task recoverableAITask
		if err = rows.Scan(&task.ID, &task.UID, &task.TaskType, &task.Status); err != nil {
			rows.Close()
			return 0, err
		}
		tasks = append(tasks, task)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	rows.Close()
	for _, task := range tasks {
		if task.Status == "running" {
			tag, closeErr := tx.Exec(ctx, `update ai_tasks set status='failed',error='interrupted provider request; explicit retry required',finished_at=now(),updated_at=now(),quota_reserved_tokens=`+aiTerminalReservationSQL+`
				where id=$1 and (input_tokens+output_tokens>0 or exists(select 1 from ai_task_logs where request_task_id=$1))`, task.ID)
			if closeErr != nil {
				return 0, closeErr
			}
			if tag.RowsAffected() == 1 {
				if err = recordAITaskTx(ctx, tx, task.ID, "warn", "task_failed", "interrupted provider request", nil); err != nil {
					return 0, err
				}
				continue
			}
			if _, err = tx.Exec(ctx, `update ai_tasks set status='retrying',started_at=null,finished_at=null,
				error='',queued_at=now(),updated_at=now() where id=$1 and status='running'`, task.ID); err != nil {
				return 0, err
			}
		}
		if err = enqueueAITaskTx(ctx, tx, "ai.task.recovered", task.ID, task.UID, task.TaskType, ""); err != nil {
			return 0, err
		}
	}
	return len(tasks), nil
}

// A claimed request cannot be inferred from the error class. No durable
// admission means no send. Absent metering after admission remains reserved.
const aiTerminalReservationSQL = `case when input_tokens+output_tokens>0 or not exists(
 select from ai_task_logs where request_task_id=ai_tasks.id) then 0 else quota_reserved_tokens end`

// The event names are internal constants. Keep the failure metric bounded.
var aiAuditFailures = map[string]*atomic.Uint64{
	"task_started": {}, "task_queued": {}, "task_failed": {}, "task_completed": {}, "provider_request_usage": {}, "other": {},
}

func countAIAuditFailure(event string) {
	counter := aiAuditFailures[event]
	if counter == nil {
		counter = aiAuditFailures["other"]
	}
	counter.Add(1)
}
func aiAuditFailureCounts() map[string]uint64 {
	out := make(map[string]uint64, len(aiAuditFailures))
	for k, v := range aiAuditFailures {
		out[k] = v.Load()
	}
	return out
}

func recordAITaskTx(ctx context.Context, tx pgx.Tx, id int64, level, event, message string, data any) error {
	c, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if data == nil {
		data = map[string]any{}
	}
	_, err := tx.Exec(c, `insert into ai_task_logs(task_id,level,event,message,payload)values($1,$2,$3,$4,$5)`, id, level, event, message, data)
	if err != nil {
		countAIAuditFailure(event)
		logAITranslationFailure(event, fmt.Sprint(id), err)
	}
	return err
}

func (w *AIWorker) deferForCapacity(ctx context.Context, run aiTaskExecution, uid, kind string) error {
	c, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return pgx.BeginFunc(c, w.db, func(tx pgx.Tx) error {
		tag, err := tx.Exec(c, `update ai_tasks set status='retrying',started_at=null,updated_at=now(),queued_at=now()
 where id=$1 and started_at=$2 and status='running' and not exists(select from ai_task_logs where request_task_id=$1)`, run.ID, run.Started)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return errAITaskExecutionLost
		}
		return enqueueAITaskTx(c, tx, "ai.task.capacity_deferred", run.ID, uid, kind, "")
	})
}
