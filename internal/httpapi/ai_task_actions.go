package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"mcmods-cn-backend/internal/security"
)

const aiTaskExecutionLinksSQL = `t.retry_of_task_uid as "retryOfTaskId",
	(select child.task_uid from ai_tasks child where child.retry_of_task_uid=t.task_uid) as "retriedByTaskId",
	(t.input_tokens+t.output_tokens>0 or exists(select 1 from ai_task_logs log where log.request_task_id=t.id)) as "possiblyCharged"`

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
	case errors.Is(err, errAIAlreadyActive):
		writeAPIError(w, 409, "AI_TASK_ACTIVE", "matching task already active", 0, map[string]string{"taskId": nextUID})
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
	var status, kind, key, clientKey, channel string
	var priority int
	var raw []byte
	err := tx.QueryRow(ctx, `select id,status,task_type,coalesce(created_by,0),payload,concurrency_key,quota_reserved_tokens,client_key,quota_channel,priority from ai_tasks where task_uid=$1 for update`, uid).Scan(&id, &status, &kind, &actorID, &raw, &key, &reserved, &clientKey, &channel, &priority)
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
		  quota_reserved_tokens=`+aiTerminalReservationSQL+` where id=$1`, id)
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
		userTranslation := channel == "user"
		if userTranslation {
			reserved = 1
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
		var retryPayload map[string]any
		if err = decodeExactJSON(raw, &retryPayload); err != nil || retryPayload == nil {
			return "", errAIExecutionPolicy
		}
		freezeAIBinding(retryPayload, binding)
		freezeTranslationGlossary(retryPayload, cfg.config.Translation.Glossary)
		raw = catalogJSON(retryPayload)
		var match []byte
		if userTranslation {
			key, err = userAIKey(kind, raw, actorID)
			if err != nil {
				return "", err
			}
			if kind == aiTaskNotificationTranslation {
				match = raw
			}
		} else {
			key = adminAIKey(kind, provider.Code, model.Model, clientKey, raw, actorID)
		}
		active, _, activeErr := lockActiveAITask(ctx, tx, kind, key, match)
		if activeErr == nil {
			return active, errAIAlreadyActive
		}
		if !errors.Is(activeErr, pgx.ErrNoRows) {
			return "", activeErr
		}
		plan, err := planAITranslation(kind, binding, model, raw)
		if err != nil {
			return "", errAIExecutionPolicy
		}
		if userTranslation {
			if reserved, err = reserveAITaskQuotaTx(ctx, tx, actorID, int64(claimsNumericPermissionValue(actor, "user.ai.daily_token_limit")), plan); err != nil {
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
		if err = tx.QueryRow(ctx, `insert into ai_tasks(task_uid,task_type,provider,model,status,concurrency_key,payload,created_by,queued_at,quota_reserved_tokens,retry_of_task_uid,client_key,priority)
			values($1,$2,$3,$4,'queued',$5,$6,$7,now(),$8,$9,$10,$11) returning id`, nextUID, kind, provider.Code, model.Model, key, raw, actorID, reserved, uid, clientKey, priority).Scan(&nextID); err != nil {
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

var errAIAlreadyActive = errors.New("AI work already active")

func adminAIKey(kind, provider, model, client string, raw []byte, actor int64) string {
	var body any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if dec.Decode(&body) == nil {
		raw, _ = json.Marshal(body)
	}
	encoded, _ := json.Marshal([]any{kind, provider, model, client, sha256Hex(raw), actor})
	return "admin:" + sha256Hex(encoded)
}

func userAIKey(kind string, raw []byte, actor int64) (string, error) {
	var p struct {
		Scope, PostID, SourceLocale, TargetLocale, EntityType, GlossaryHash  string
		NotificationID, SourceRevisionID, InternalEntityID, SourceRevisionNo int64
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return "", err
	}
	if kind == aiTaskNotificationTranslation {
		return notificationAIKey(p.NotificationID, p.TargetLocale, actor), nil
	}
	glossary := ""
	if p.GlossaryHash != "" {
		glossary = ":glossary:" + p.GlossaryHash
	}
	if p.Scope == "community_post" {
		return communityAIKey(p.PostID, p.TargetLocale, p.SourceRevisionID, glossary), nil
	}
	return contentTranslationConcurrencyKey(p.EntityType, p.InternalEntityID, catalogLocalizationPayload{Locale: p.SourceLocale, RevisionNo: p.SourceRevisionNo}, p.TargetLocale, actor) + glossary, nil
}
func notificationAIKey(id int64, target string, actor int64) string {
	return "notification:" + strconv.FormatInt(id, 10) + ":" + target + ":actor:" + strconv.FormatInt(actor, 10)
}
func communityAIKey(post, target string, revision int64, glossary string) string {
	return "community-post:" + post + ":" + target + ":" + strconv.FormatInt(revision, 10) + glossary
}
func lockActiveAITask(ctx context.Context, tx pgx.Tx, kind, key string, payload []byte) (string, string, error) {
	if _, err := tx.Exec(ctx, `select pg_advisory_xact_lock(hashtext($1))`, key); err != nil {
		return "", "", err
	}
	var uid, status string
	err := tx.QueryRow(ctx, `select task_uid,status from ai_tasks where task_type=$1 and md5(concurrency_key)=md5($2) and concurrency_key=$2 and ($3::jsonb is null or payload=$3)
 and status in ('queued','running','retrying') order by created_at desc,id desc limit 1`, kind, key, payload).Scan(&uid, &status)
	return uid, status, err
}
