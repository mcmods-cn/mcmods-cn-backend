package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"mcmods-cn-backend/internal/config"
	"mcmods-cn-backend/internal/security"
)

func TestOCT02AggregatedNotificationInvalidatesTranslationsIntegration(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	pool := newOCT02IsolatedDatabase(t, ctx)
	var recipient, firstActor, secondActor int64
	for name, id := range map[string]*int64{"recipient": &recipient, "first": &firstActor, "second": &secondActor} {
		if err := pool.QueryRow(ctx, `insert into users(username,email,password_hash) values($1,$2,'not-used') returning id`, "oct02notify-"+name, name+"@example.invalid").Scan(id); err != nil {
			t.Fatal(err)
		}
	}
	worker := NewNotificationWorker(pool, nil, nil, config.SMTPConfig{}, "")
	send := func(event notificationEvent) error {
		raw, err := json.Marshal(event)
		if err != nil {
			return err
		}
		return worker.handleEvent(ctx, raw)
	}
	for _, action := range []string{"follow", "comment_watch"} {
		t.Run(action, func(t *testing.T) {
			event := notificationEvent{Action: action, RecipientID: recipient, ActorID: firstActor, Title: "first source", Body: "first body", SourceLocale: "zh-CN", Data: map[string]any{"watchId": int64(9007199254741099), "replyCount": 1}}
			if action == "follow" {
				if err := pool.QueryRow(ctx, `insert into user_follows(follower_id,followed_id) values($1,$2) returning generation::text`, event.ActorID, recipient).Scan(&event.Generation); err != nil {
					t.Fatal(err)
				}
			}
			if err := send(event); err != nil {
				t.Fatal(err)
			}
			kind := "new_follower"
			if action == "comment_watch" {
				kind = "comment_watch_reply"
			}
			var notificationID int64
			if err := pool.QueryRow(ctx, `select id from notifications where recipient_id=$1 and kind=$2`, recipient, kind).Scan(&notificationID); err != nil {
				t.Fatal(err)
			}
			if _, err := pool.Exec(ctx, `insert into notification_translations(notification_id,user_id,locale,title,body) values($1,$2,'en-US','obsolete title','obsolete body')`, notificationID, recipient); err != nil {
				t.Fatal(err)
			}
			event.ActorID = secondActor
			event.Body = "second source body"
			if action == "follow" {
				if err := pool.QueryRow(ctx, `insert into user_follows(follower_id,followed_id) values($1,$2) returning generation::text`, event.ActorID, recipient).Scan(&event.Generation); err != nil {
					t.Fatal(err)
				}
			}
			if err := send(event); err != nil {
				t.Fatal(err)
			}
			var cached int
			if err := pool.QueryRow(ctx, `select count(*) from notification_translations where notification_id=$1`, notificationID).Scan(&cached); err != nil {
				t.Fatal(err)
			}
			if cached != 0 {
				t.Fatal("source changed but obsolete successful translation survived")
			}
			var count int
			if err := pool.QueryRow(ctx, `select count(*) from notifications where recipient_id=$1 and kind=$2`, recipient, kind).Scan(&count); err != nil || count != 1 {
				t.Fatalf("aggregation broke: %d %v", count, err)
			}
			if err := send(event); err != nil {
				t.Fatal(err)
			}
			if action == "follow" {
				var actors, emails int
				if err := pool.QueryRow(ctx, `select actor_count,(select count(*) from nats_outbox where payload->>'action'='email') from notifications where id=$1`, notificationID).Scan(&actors, &emails); err != nil || actors != 2 || emails != 1 {
					t.Fatal(actors, emails, err)
				}
				if _, err := pool.Exec(ctx, `update user_follows set generation=gen_random_uuid() where follower_id=$1`, secondActor); err != nil {
					t.Fatal(err)
				}
				if _, err := pool.Exec(ctx, markAllNotificationsReadSQL, recipient); err != nil {
					t.Fatal(err)
				}
				if err := send(event); err != nil {
					t.Fatal(err)
				}
				if err := pool.QueryRow(ctx, `select count(*) from notifications where kind='new_follower'`).Scan(&count); err != nil || count != 1 {
					t.Fatal(count, err)
				}
			} else {
				var watch string
				if err := pool.QueryRow(ctx, `select data->>'watchId',(data->>'replyCount')::int from notifications where id=$1`, notificationID).Scan(&watch, &count); err != nil || watch != "9007199254741099" || count != 3 {
					t.Fatal(watch, count, err)
				}
				if _, err := pool.Exec(ctx, markAllNotificationsReadSQL, recipient); err != nil {
					t.Fatal(err)
				}
				if err := send(event); err != nil {
					t.Fatal(err)
				}
				if err := pool.QueryRow(ctx, `select (data->>'replyCount')::int from notifications where id>$1 and kind='comment_watch_reply'`, notificationID).Scan(&count); err != nil || count != 1 {
					t.Fatal(count, err)
				}
			}
		})
	}
	for _, id := range []int64{999999, 1000000} {
		event := notificationEvent{Action: "comment_watch", RecipientID: recipient, ActorID: firstActor, Title: "Boundary", Body: "Delivered", Data: map[string]any{"watchId": id}}
		for range 2 {
			if err := send(event); err != nil {
				t.Fatal(err)
			}
		}
		var n, delta int
		if err := pool.QueryRow(ctx, `select count(*),max((data->>'replyCount')::int) from notifications where kind='comment_watch_reply' and data->>'watchId'=$1::bigint::text`, id).Scan(&n, &delta); err != nil || n != 1 || delta != 2 {
			t.Fatal(id, n, delta, err)
		}
	}
	t.Run("literal_template_values_are_persisted", func(t *testing.T) {
		if _, err := pool.Exec(ctx, `update users set preferred_ui_language='en-US' where id=$1`, recipient); err != nil {
			t.Fatal(err)
		}
		event := notificationEvent{Action: "direct", Kind: "system", RecipientID: recipient, TemplateKey: "project_updated", TemplateValues: map[string]string{"project_name": "Mod {unknown} {changed_sections}", "changed_sections": "description {project_name}"}}
		if err := send(event); err != nil {
			t.Fatal(err)
		}
		var body string
		if err := pool.QueryRow(ctx, `select body from notifications where recipient_id=$1 and kind='system'`, recipient).Scan(&body); err != nil {
			t.Fatal(err)
		}
		if body != "Mod {unknown} {changed_sections} updated description {project_name}." {
			t.Fatalf("literal values changed during persistence: %q", body)
		}
	})
}

func TestOCT02NotificationTranslationDeduplicationIncludesSourceSnapshotIntegration(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	pool := newOCT02IsolatedDatabase(t, ctx)
	server := &Server{db: pool, cfg: config.Load()}
	cfg := defaultAIConfig()
	cfg.Providers[0].Enabled = true
	cfg.Providers[0].APIKey = "synthetic-unused-key"
	cfg.Models[0].Enabled = true
	cfg.Models[0].MaxOutputTokens = 100
	for i := range cfg.TaskModels {
		cfg.TaskModels[i].ModelKey = "openai/gpt-4.1-mini"
	}
	sealed, err := server.sealSystemSetting(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `insert into system_settings(key,value) values('ai.config',$1::jsonb) on conflict(key) do update set value=excluded.value`, sealed); err != nil {
		t.Fatal(err)
	}
	var user, notification int64
	var publicID string
	if err = pool.QueryRow(ctx, `insert into users(username,email,password_hash) values('notification-source','notification-source@example.invalid','unused') returning id`).Scan(&user); err != nil {
		t.Fatal(err)
	}
	if err = pool.QueryRow(ctx, `insert into notifications(recipient_id,kind,title,body,source_locale) values($1,'comment_watch_reply','first title','first body','zh-CN') returning id,public_id`, user).Scan(&notification, &publicID); err != nil {
		t.Fatal(err)
	}
	claims := security.Claims{Subject: user, PermissionRules: []security.PermissionRule{{Code: "user.ai.daily_token_limit.100000", Allow: true}}}
	invoke := func() string {
		request := httptest.NewRequest(http.MethodPost, "/api/v1/notifications/"+publicID+"/translate", strings.NewReader(`{"targetLocale":"en-US"}`))
		request.SetPathValue("id", publicID)
		request = request.WithContext(context.WithValue(ctx, claimsContextKey, claims))
		response := httptest.NewRecorder()
		server.translateNotification(response, request)
		if response.Code != http.StatusAccepted {
			t.Fatalf("enqueue status=%d body=%s", response.Code, response.Body.String())
		}
		var envelope struct {
			Data struct {
				TaskID string `json:"taskId"`
			} `json:"data"`
		}
		if err := json.Unmarshal(response.Body.Bytes(), &envelope); err != nil || envelope.Data.TaskID == "" {
			t.Fatalf("task response: %s/%v", response.Body.String(), err)
		}
		return envelope.Data.TaskID
	}
	first := invoke()
	if same := invoke(); same != first {
		t.Fatal("identical source snapshot created another task")
	}
	const resultJSON = `{"items":[{"key":"title","text":"English title"},{"key":"body","text":"English body"}]}`
	var payload []byte
	if err = pool.QueryRow(ctx, `update ai_tasks set status='completed',result=$2 where task_uid=$1 returning payload`, first, resultJSON).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	var result map[string]any
	if err = json.Unmarshal([]byte(resultJSON), &result); err != nil {
		t.Fatal(err)
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	// A second request misses the projection and must wait while the
	// completion is committed. Verify the actual waiting lock via pg_locks.
	if _, err = tx.Exec(ctx, `select pg_advisory_xact_lock(hashtext('notification:'||$1::bigint::text||':en-US:actor:'||$2::bigint::text))`, notification, user); err != nil {
		t.Fatal(err)
	}
	var owner int
	if err = tx.QueryRow(ctx, `select pg_backend_pid()`).Scan(&owner); err != nil {
		t.Fatal(err)
	}
	translate := func(locale string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", "/translate", strings.NewReader(`{"targetLocale":"`+locale+`"}`))
		r.SetPathValue("id", publicID)
		w := httptest.NewRecorder()
		server.translateNotification(w, r.WithContext(context.WithValue(ctx, claimsContextKey, claims)))
		return w
	}
	waiter := make(chan *httptest.ResponseRecorder, 1)
	go func() { waiter <- translate("en-US") }()
	until := time.Now().Add(5 * time.Second)
	for {
		var blocked bool
		if err = pool.QueryRow(ctx, `select exists(select from pg_locks where locktype='advisory' and not granted and $1=any(pg_blocking_pids(pid)))`, owner).Scan(&blocked); err != nil {
			t.Fatal(err)
		}
		if blocked {
			break
		}
		if time.Now().After(until) {
			t.Fatal("second translation did not wait")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err = persistNotificationTranslationTx(ctx, tx, user, payload, result); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if w := <-waiter; w.Code != 200 || !strings.Contains(w.Body.String(), `"cached":true`) {
		t.Fatal(w.Code, w.Body)
	}
	poll := func(want int) {
		t.Helper()
		request := httptest.NewRequest("GET", "/translations/"+first, nil)
		request.SetPathValue("id", first)
		response := httptest.NewRecorder()
		server.notificationTranslationResult(response, request.WithContext(context.WithValue(ctx, claimsContextKey, claims)))
		if response.Code != want || want != 200 && strings.Contains(response.Body.String(), "English body") {
			t.Fatalf("poll %d %s", response.Code, response.Body)
		}
	}
	poll(200)
	if _, err = pool.Exec(ctx, `update notification_translations set body='manual override' where user_id=$1`, user); err != nil {
		t.Fatal(err)
	}
	poll(409)
	if _, err = pool.Exec(ctx, `update notification_translations set body='English body' where user_id=$1`, user); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `update notifications set body='changed body',source_locale='en-US' where id=$1`, notification); err != nil {
		t.Fatal(err)
	}
	poll(409)
	if w := translate("en-US"); w.Code != 200 || !strings.Contains(w.Body.String(), `"original":true`) {
		t.Fatal(w.Code, w.Body)
	}
	if _, err = pool.Exec(ctx, `update notifications set source_locale='fr-FR' where id=$1`, notification); err != nil {
		t.Fatal(err)
	}
	if changed := invoke(); changed == first {
		t.Fatal("changed source reused obsolete queued task")
	}
	var tasks, outbox int
	if err = pool.QueryRow(ctx, `select (select count(*) from ai_tasks where created_by=$1),(select count(*) from nats_outbox where aggregate_type='ai_task')`, user).Scan(&tasks, &outbox); err != nil || tasks != 2 || outbox != 2 {
		t.Fatalf("tasks/outbox=%d/%d err=%v", tasks, outbox, err)
	}
}
