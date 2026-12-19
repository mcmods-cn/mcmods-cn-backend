package httpapi

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5"
	"mcmods-cn-backend/internal/security"
)

const aiTaskExecutionLinksSQL = `t.retry_of_task_uid as "retryOfTaskId",
	(select child.task_uid from ai_tasks child where child.retry_of_task_uid=t.task_uid) as "retriedByTaskId",
	(t.input_tokens+t.output_tokens>0 or exists(select 1 from ai_task_logs log where log.event='provider_request_usage'
	 and log.payload->>'taskId'=t.id::text)) as "possiblyCharged"`

func (s *Server) changeAITaskExecution(w http.ResponseWriter, r *http.Request) {
	uid := strings.TrimSpace(r.PathValue("id"))
	cancelTask := strings.HasSuffix(r.Pattern, "/cancel")
	var nextUID string
	err := pgx.BeginFunc(r.Context(), s.db, func(tx pgx.Tx) error {
		var err error
		nextUID, err = s.changeAITaskExecutionTx(r.Context(), tx, uid, cancelTask, currentClaims(r))
		return err
	})
	switch {
	case errors.Is(err, errAITaskDeliveryActor):
		writeCurrentWriteActorFailure(w, err)
	case errors.Is(err, errAITaskDeliveryDenied):
		writeError(w, 403, "缺少 AI 任务管理权限")
	case errors.Is(err, pgx.ErrNoRows):
		writeError(w, 404, "AI 任务不存在")
	case errors.Is(err, errAIExecutionPolicy), errors.Is(err, errAITaskDeliveryRetryUnavailable):
		writeError(w, 409, "任务状态、来源或原请求人资格已变化")
	case errors.Is(err, errAIQuotaExceeded):
		writeError(w, 429, "原请求人今日 AI Token 余额不足")
	case err != nil:
		writeError(w, 500, "更新 AI 任务失败")
	case cancelTask:
		writeJSON(w, 200, map[string]any{"taskId": uid, "status": "failed"})
	default:
		writeJSON(w, 202, map[string]any{"taskId": nextUID, "retryOfTaskId": uid, "status": "queued"})
	}
}

func (s *Server) changeAITaskExecutionTx(ctx context.Context, tx pgx.Tx, uid string, cancelTask bool, claims security.Claims) (string, error) {
	var id, actorID, reserved int64
	var status, kind, key string
	var raw []byte
	err := tx.QueryRow(ctx, `select id,status,task_type,coalesce(created_by,0),payload,concurrency_key,quota_reserved_tokens from ai_tasks where task_uid=$1 for update`, uid).Scan(&id, &status, &kind, &actorID, &raw, &key, &reserved)
	if err != nil {
		return "", err
	}
	operator, err := resolveCurrentWriteActorTx(ctx, tx, claims)
	if err != nil {
		return "", errors.Join(errAITaskDeliveryActor, err)
	}
	if !canRetryAITaskDelivery(operator) {
		return "", errAITaskDeliveryDenied
	}
	nextUID := uid
	action := "ai_task_canceled"
	if cancelTask {
		if status != "queued" && status != "running" && status != "retrying" {
			return "", errAITaskDeliveryRetryUnavailable
		}
		_, err = tx.Exec(ctx, `update ai_tasks set status='failed',error='canceled by operator',finished_at=now(),updated_at=now(),
		  quota_reserved_tokens=case when input_tokens+output_tokens>0 or not exists(select 1 from ai_task_logs where event=$2 and payload->>'taskId'=$1::bigint::text) then 0 else quota_reserved_tokens end where id=$1`, id, aiRequestBudgetEvent)
	} else {
		if status != "failed" {
			return "", errAITaskDeliveryRetryUnavailable
		}
		var retried bool
		if err = tx.QueryRow(ctx, `select exists(select 1 from ai_tasks where retry_of_task_uid=$1)`, uid).Scan(&retried); err != nil {
			return "", err
		}
		if retried {
			return "", errAITaskDeliveryRetryUnavailable
		}
		userTranslation := kind == aiTaskContentTranslation || kind == aiTaskNotificationTranslation
		if userTranslation {
			reserved = max(reserved, 1)
		}
		actor, err := authorizeAIRequesterTx(ctx, tx, actorID, kind, reserved)
		if err != nil {
			return "", err
		}
		if err = verifyClaimedTranslationSourceTx(ctx, tx, actor, preparedAITask{taskType: kind, rawPayload: raw}); err != nil {
			return "", err
		}
		cfg, err := readAIConfigSetting(ctx, tx, s.cfg.SettingsEncryptionKey, s.cfg.SettingsEncryptionKeyPrevious)
		if err != nil {
			return "", err
		}
		binding, ok := findAITaskModel(cfg.config.TaskModels, kind)
		if !ok {
			return "", errAIExecutionPolicy
		}
		provider, model, ok := resolveAIModel(cfg.config, binding.ModelKey)
		if !ok {
			return "", errAIExecutionPolicy
		}
		reserved, err = aiTranslationReservationForPayload(kind, binding, model, raw)
		if err != nil {
			return "", errAIExecutionPolicy
		}
		if userTranslation {
			if err = reserveAITaskQuotaTx(ctx, tx, actorID, int64(claimsNumericPermissionValue(actor, "user.ai.daily_token_limit")), reserved); err != nil {
				return "", err
			}
		} else {
			reserved = 0
		}
		action = "ai_task_retried"
		suffix, randomErr := secureHex(16)
		if randomErr != nil {
			return "", randomErr
		}
		nextUID = "ai_" + suffix
		var nextID int64
		if err = tx.QueryRow(ctx, `insert into ai_tasks(task_uid,task_type,provider,model,status,concurrency_key,payload,created_by,queued_at,quota_reserved_tokens,retry_of_task_uid)
			values($1,$2,$3,$4,'queued',$5,$6,$7,now(),$8,$9) returning id`, nextUID, kind, provider.Code, model.Model, key, raw, actorID, reserved, uid).Scan(&nextID); err != nil {
			return "", err
		}
		if err = enqueueAITaskTx(ctx, tx, "ai.task.retried", nextID, nextUID, kind, ""); err != nil {
			return "", err
		}
	}
	if err != nil {
		return "", err
	}
	_, err = tx.Exec(ctx, `insert into app_logs(category,level,actor_id,action,target,payload) values('security','warn',$1,$2,$3,jsonb_build_object('taskId',$4::text))`, operator.Subject, action, uid, nextUID)
	return nextUID, err
}
