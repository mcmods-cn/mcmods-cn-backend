package httpapi

import (
	"encoding/json"
	"errors"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"mcmods-cn-backend/internal/config"
	"mcmods-cn-backend/internal/security"
)

func TestPaidTaskRecoveryRequiresOriginalActorQuotaAndExplicitRetryIntegration(t *testing.T) {
	ctx := t.Context()
	db := newOCT02IsolatedDatabase(t, ctx)
	cfg := config.Load()
	cfg.JWTSecret = "retry-tests-only-at-least-32-characters"
	cfg.SettingsEncryptionKey = cfg.JWTSecret
	s := &Server{db: db, cfg: cfg}
	uid, _, _ := createTEST044User(t, ctx, db, cfg, "retry-requester", "UTC")
	admin, _, token := createTEST044User(t, ctx, db, cfg, "retry-operator", "UTC")
	grantTEST044Permissions(t, ctx, db, uid, "notification.translate", "user.ai.daily_token_limit.100")
	grantTEST044Permissions(t, ctx, db, admin, "ai.read", "ai.task.enqueue")
	operator, err := security.ParseToken(cfg.JWTSecret, token)
	if err != nil {
		t.Fatal(err)
	}
	operator.Subject = admin
	ai := defaultAIConfig()
	ai.Providers[0].Enabled = true
	ai.Providers[0].APIKey = "fixture"
	ai.Models[0].Enabled = true
	ai.Models[0].MaxOutputTokens = 64
	for i := range ai.TaskModels {
		ai.TaskModels[i].ModelKey = "openai/" + ai.Models[0].Model
	}
	sealed, err := s.sealSystemSetting(ai)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(ctx, "insert into system_settings(key,value) values('ai.config',$1) on conflict(key) do update set value=excluded.value", sealed); err != nil {
		t.Fatal(err)
	}
	var notice, id int64
	if err = db.QueryRow(ctx, `insert into notifications(recipient_id,kind,title,body,source_locale) values($1,'comment_watch_reply','Title','Body','en-US') returning id`, uid).Scan(&notice); err != nil {
		t.Fatal(err)
	}
	payload, _ := json.Marshal(map[string]any{"notificationId": notice, "sourceLocale": "en-US", "targetLocale": "zh-CN", "items": []map[string]string{{"key": "title", "text": "Title"}, {"key": "body", "text": "Body"}}})
	const oldUID = "pr4_old_paid"
	if err = db.QueryRow(ctx, `insert into ai_tasks(task_uid,task_type,status,provider,model,created_by,payload,quota_reserved_tokens,concurrency_key,started_at,updated_at)
		values($1,$2,'running','openai',$3,$4,$5,100,'notification:test',now()-interval '1 hour',now()-interval '1 hour') returning id`, oldUID, aiTaskNotificationTranslation, ai.Models[0].Model, uid, payload).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(ctx, `insert into ai_task_logs(level,event,message,payload) values('info',$1,'reserved',jsonb_build_object('taskId',$2::bigint,'state','reserved'))`, aiRequestBudgetEvent, id); err != nil {
		t.Fatal(err)
	}
	err = pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error { _, err := recoverAITaskOutboxTx(ctx, tx, time.Minute, 10); return err })
	if err != nil {
		t.Fatal(err)
	}
	var status string
	var originalQuota, currentOutbox int64
	if err = db.QueryRow(ctx, `select status,quota_reserved_tokens,(select count(*) from nats_outbox where aggregate_id=$1) from ai_tasks where task_uid=$1`, oldUID).Scan(&status, &originalQuota, &currentOutbox); err != nil || status != "failed" || originalQuota != 100 || currentOutbox != 0 {
		t.Fatalf("paid recovery %s %d %d %v", status, originalQuota, currentOutbox, err)
	}
	change := func(uid string, cancel bool) (string, error) {
		var next string
		err := pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
			var err error
			next, err = s.changeAITaskExecutionTx(ctx, tx, uid, cancel, operator)
			return err
		})
		return next, err
	}
	if _, err = change(oldUID, false); !errors.Is(err, errAIQuotaExceeded) {
		t.Fatalf("retry with exhausted original quota: %v", err)
	}
	grantTEST044Permissions(t, ctx, db, uid, "user.ai.daily_token_limit.1000000")
	type reply struct {
		next string
		err  error
	}
	done := make(chan reply, 2)
	for range 2 {
		go func() { next, err := change(oldUID, false); done <- reply{next, err} }()
	}
	var next string
	accepted := 0
	for range 2 {
		r := <-done
		if r.err == nil {
			accepted++
			next = r.next
		} else if !errors.Is(r.err, errAITaskDeliveryRetryUnavailable) {
			t.Fatal(r.err)
		}
	}
	if accepted != 1 {
		t.Fatalf("concurrent retries accepted %d", accepted)
	}
	var actor, quota int64
	var linked string
	if err = db.QueryRow(ctx, "select created_by,quota_reserved_tokens,retry_of_task_uid from ai_tasks where task_uid=$1", next).Scan(&actor, &quota, &linked); err != nil || actor != uid || quota <= 0 || linked != oldUID {
		t.Fatalf("invalid new attempt %d %d %s %v", actor, quota, linked, err)
	}
	for _, taskID := range []string{oldUID, next} {
		r := httptest.NewRequest("GET", "/api/v1/admin/ai/tasks/"+taskID, nil).WithContext(ctx)
		r.SetPathValue("id", taskID)
		w := httptest.NewRecorder()
		s.adminAITask(w, r)
		var reply struct {
			Data struct {
				RetryOfTaskID, RetriedByTaskID *string
				PossiblyCharged                bool
			}
		}
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &reply) != nil {
			t.Fatalf("read retry linkage: %d %s", w.Code, w.Body)
		}
		if taskID == oldUID && (reply.Data.RetriedByTaskID == nil || *reply.Data.RetriedByTaskID != next || !reply.Data.PossiblyCharged) ||
			taskID == next && (reply.Data.RetryOfTaskID == nil || *reply.Data.RetryOfTaskID != oldUID || reply.Data.PossiblyCharged) {
			t.Fatalf("wrong retry projection: %s", w.Body)
		}
	}
	if _, err = change(next, true); err != nil {
		t.Fatal(err)
	}
	if err = db.QueryRow(ctx, "select quota_reserved_tokens,status from ai_tasks where task_uid=$1", next).Scan(&quota, &status); err != nil || quota != 0 || status != "failed" {
		t.Fatalf("unsent cancellation %d %s %v", quota, status, err)
	}
}
