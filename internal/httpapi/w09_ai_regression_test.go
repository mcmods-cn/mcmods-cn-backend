package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"mcmods-cn-backend/internal/config"
	"mcmods-cn-backend/internal/queue"
)

func waveAIConfig() aiConfigPayload {
	cfg := defaultAIConfig()
	cfg.Providers[0].Enabled = true
	cfg.Providers[0].APIKey = "private-key-fixture"
	cfg.Models[0].Enabled = true
	cfg.Models[0].InputPricePerMillion = 1
	cfg.Models[0].OutputPricePerMillion = 2
	for i := range cfg.TaskModels {
		cfg.TaskModels[i].ModelKey = "openai/" + cfg.Models[0].Model
		cfg.TaskModels[i].TimeoutSeconds = 30
	}
	return cfg
}

func TestW09ExecutableBindingsAndAudit(t *testing.T) {
	active := config.NATSConfig{Tasks: []config.NATSTaskConfig{{Code: "ai", Enabled: true, TimeoutSeconds: 60}}}
	server := &Server{queue: queue.New(t.Context(), active)}
	t.Cleanup(server.queue.Close)
	server.cfg.NATS.Tasks = []config.NATSTaskConfig{{Code: "ai", TimeoutSeconds: 300}}
	if got := server.aiQueueTimeout(); got != 60 {
		t.Fatalf("expected active queue timeout, got %d", got)
	}
	if fields, _ := validateAIExecution(defaultAIConfig(), 60); len(fields) != 0 {
		t.Fatalf("unbound drafts: %v", fields)
	}
	cfg := waveAIConfig()
	if fields, typical := validateAIExecution(cfg, 60); len(fields) > 0 || typical[aiTaskContentTranslation] <= 4096 {
		t.Fatalf("valid: %v, %v", fields, typical)
	}
	for description, breakConfig := range map[string]func(*aiConfigPayload){
		"timeout":   func(c *aiConfigPayload) { c.TaskModels[0].TimeoutSeconds = 51 },
		"price":     func(c *aiConfigPayload) { c.Models[0].InputPricePerMillion = 0 },
		"key":       func(c *aiConfigPayload) { c.Providers[0].APIKey = "" },
		"binding":   func(c *aiConfigPayload) { c.TaskModels[0].ModelKey = "openai/absent" },
		"capacity":  func(c *aiConfigPayload) { c.Models[0].ContextTokens = 4 },
		"duplicate": func(c *aiConfigPayload) { c.Models = append(c.Models, c.Models[0]) },
		"quota":     func(c *aiConfigPayload) { c.Quotas[0].TokenLimit = 5 },
	} {
		c := waveAIConfig()
		breakConfig(&c)
		if fields, _ := validateAIExecution(c, 60); len(fields) == 0 {
			t.Errorf("accepted %s", description)
		}
	}
	cfg.Translation.Glossary = "private-data"
	cfg.TaskModels[0].Prompt = "private-instruction"
	cfg.Models[0].DisplayName = "private-display"
	audit, _ := json.Marshal(aiConfigChanges(aiConfigSetting{config: defaultAIConfig()}, cfg, "after"))
	if strings.Contains(string(audit), "private-") || !strings.Contains(string(audit), "replace") {
		t.Fatal("invalid audit projection")
	}
}

func TestW09TranslationStructuralValidation(t *testing.T) {
	fence := strings.Repeat("`", 3)
	valid := `{"items":[{"key":"summary","text":""}]}`
	if _, err := parseAIJSONResult(fence + "JsOn\n" + valid + "\n" + fence); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{fence + "\n" + valid, valid + "\n" + fence, fence + "json\n" + valid + "\n" + fence + " extra", `{"items":[],"items":[]}`} {
		if _, err := parseAIJSONResult(bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	result, err := parseAIJSONResult(strings.Replace(valid, `"text":""`, `"text":"invented"`, 1))
	if err != nil || validateAITranslationResult(aiTaskContentTranslation, []byte(valid), result) == nil {
		t.Fatal("invented empty summary")
	}
	if !sameAIProtectedTokens("[a](../path_(1)) and https://e.test/a(b)。", "[甲](../path_(1)) 与 https://e.test/a(b).") ||
		sameAIProtectedTokens("[a](../path_(1))", "[甲](../path_(2))") || sameAIProtectedTokens("https://e.test/a(b)", "https://e.test/a(b") || sameAIProtectedTokens("`a()`", "`b()`") {
		t.Fatal("protected Markdown mismatch")
	}
}

func TestW09BackoffAndCircuitAdmission(t *testing.T) {
	for i := 0; i < 12; i++ {
		base := 500 * time.Millisecond << min(i, 4)
		if delay := aiAdmissionBackoff(i); delay < base || delay >= 2*base {
			t.Fatal(delay)
		}
	}
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("circuit allowed transport") }))
	defer provider.Close()
	for range providerFailures {
		finish, err := providerCircuits.begin(provider.URL)
		if err != nil {
			t.Fatal(err)
		}
		finish(true, false)
	}
	defer func() {
		providerCircuits.mu.Lock()
		delete(providerCircuits.origins, provider.URL)
		providerCircuits.mu.Unlock()
	}()
	invoked := 0
	ctx := context.WithValue(t.Context(), aiAdmissionKey{}, aiAdmission(func(*aiProviderPermit) (context.Context, context.CancelFunc, error) {
		invoked++
		return nil, nil, errors.New("unexpected paid admission")
	}))
	_, _, err := requestAICompletion(ctx, aiProviderConfig{Code: "openai", BaseURL: provider.URL, APIKey: "fixture"}, "test", "prompt", 10)
	if !errors.Is(err, errProviderCoolingDown) || invoked != 0 {
		t.Fatalf("circuit gate %v paid=%d", err, invoked)
	}
}

const waveNotification = `{"notificationId":17,"sourceLocale":"en-US","targetLocale":"zh-CN","items":[{"key":"title","text":"Hello"},{"key":"body","text":"Example"}]}`

func TestW09AtomicSettlementCancellationAndRecoveryIntegration(t *testing.T) {
	db := oct02AIDeliveryPool(t)
	ctx := t.Context()
	worker := NewAIWorker(db, nil, "")
	if _, err := db.Exec(ctx, `insert into notifications(id,recipient_id,title,body,kind) values(17,42,'Hello','Example','reply_mention')`); err != nil {
		t.Fatal(err)
	}
	create := func(name string) (aiTaskExecution, context.Context) {
		var id int64
		if err := db.QueryRow(ctx, `insert into ai_tasks(task_uid,task_type,payload,quota_reserved_tokens) values($1,$2,$3,100) returning id`, name, aiTaskNotificationTranslation, waveNotification).Scan(&id); err != nil {
			t.Fatal(err)
		}
		run, err := claimAITaskExecution(ctx, db, id)
		if err != nil {
			t.Fatal(err)
		}
		return run, context.WithValue(ctx, aiTaskExecutionKey{}, run)
	}
	check := func(run aiTaskExecution, held, tokens int64) {
		var ok bool
		if err := db.QueryRow(ctx, `select status='failed' and quota_reserved_tokens=$2 and input_tokens+output_tokens=$3 from ai_tasks where id=$1`, run.ID, held, tokens).Scan(&ok); err != nil || !ok {
			t.Fatalf("task %d held=%d tokens=%d %v", run.ID, held, tokens, err)
		}
	}
	p := preparedAITask{taskType: aiTaskNotificationTranslation, rawPayload: []byte(waveNotification), reservationTokens: 100, timeout: time.Second, provider: aiProviderConfig{Code: "openai"}, model: aiModelConfig{Model: "fixture"}}
	for _, mode := range []string{"prepare", "quota"} {
		run, c := create(mode)
		cause := errors.New("prepare failed")
		if mode == "quota" {
			limited := p
			limited.quotas = []aiQuotaConfig{{Scope: "site", Period: "day", TokenLimit: 5}}
			_, _, cause = worker.reserveProviderRequestBudget(c, limited)
			if cause == nil {
				t.Fatal("quota admission")
			}
		}
		if err := worker.failTask(c, run.ID, cause); err != nil {
			t.Fatal(err)
		}
		check(run, 0, 0)
	}
	run, c := create("sent")
	ledger, b, err := worker.reserveProviderRequestBudget(c, p)
	if err != nil {
		t.Fatal(err)
	}
	if err = pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		_, e := (&Server{db: db}).changeAITaskExecutionTx(ctx, tx, "sent", true, oct02AIDeliveryClaims())
		return e
	}); err != nil {
		t.Fatal(err)
	}
	check(run, 100, 0)
	if _, err = db.Exec(ctx, `alter table app_logs add constraint wave_reject check(category<>'ai_call')`); err != nil {
		t.Fatal(err)
	}
	usage := aiTaskUsage{InputTokens: 9, OutputTokens: 7, CostMicros: 0}
	if err = worker.settleProviderRequestBudget(c, ledger, b, usage); err == nil {
		t.Fatal("missing atomic audit failure")
	}
	check(run, 100, 0)
	if _, err = db.Exec(ctx, `alter table app_logs drop constraint wave_reject`); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 5 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if e := worker.settleProviderRequestBudget(c, ledger, b, usage); e != nil {
				t.Error(e)
			}
		}()
	}
	wg.Wait()
	check(run, 0, 16)
	var periods int
	if err = db.QueryRow(ctx, `select count(*) from ai_quota_periods where requests=1 and tokens=16`).Scan(&periods); err != nil || periods != 12 {
		t.Fatalf("periods %d: %v", periods, err)
	}
	timed, c := create("timeout")
	l, b, err := worker.reserveProviderRequestBudget(c, p)
	if err != nil {
		t.Fatal(err)
	}
	if err = worker.settleProviderRequestBudget(c, l, b, aiTaskUsage{}); err != nil {
		t.Fatal(err)
	}
	if err = worker.failTask(c, timed.ID, context.DeadlineExceeded); err != nil {
		t.Fatal(err)
	}
	check(timed, 100, 0)
	crashed, _ := create("crash")
	if _, err = db.Exec(ctx, `update ai_tasks set updated_at=now()-interval '1 day',input_tokens=19 where id=$1`, crashed.ID); err != nil {
		t.Fatal(err)
	}
	if err = pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error { _, err := recoverAITaskOutboxTx(ctx, tx, time.Minute, 32); return err }); err != nil {
		t.Fatal(err)
	}
	check(crashed, 0, 19)
	lost, c := create("lost")
	l, b, err = worker.reserveProviderRequestBudget(c, p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(ctx, `update ai_tasks set started_at=started_at+interval '1 minute' where id=$1`, lost.ID); err != nil {
		t.Fatal(err)
	}
	if err = worker.settleProviderRequestBudget(ctx, l, b, usage); err != nil {
		t.Fatal(err)
	}
	var state string
	if err = db.QueryRow(ctx, `select request_state from ai_task_logs where id=$1`, l).Scan(&state); err != nil || state != "reconcile" {
		t.Fatal(state, err)
	}
}

func TestW09TaskRetryChannelConcurrencyAndPagesIntegration(t *testing.T) {
	ctx := t.Context()
	db := oct02AIDeliveryPool(t)
	s := &Server{db: db, cfg: config.Config{SettingsEncryptionKey: "test-only-key-at-least-32-characters-long"}}
	cfg := waveAIConfig()
	sealed, err := s.sealSystemSetting(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(ctx, `insert into system_settings values('ai.config',$1)`, sealed); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(ctx, `insert into notifications(id,recipient_id,title,body,kind) values(17,42,'Hello','Example','reply_mention')`); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(ctx, `insert into ai_tasks(task_uid,task_type,payload,status,priority,quota_reserved_tokens,concurrency_key)
 select name,$1,$2,'failed',9,amount,'obsolete' from (values('admin-a',0),('admin-b',0),('user-a',100),('user-b',100)) v(name,amount)`, aiTaskNotificationTranslation, waveNotification); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(ctx, `update ai_tasks set quota_reserved_tokens=0 where status='failed'`); err != nil {
		t.Fatal(err)
	}
	type attempt struct {
		uid string
		err error
	}
	for _, channel := range []string{"admin", "user"} {
		result := make(chan attempt, 2)
		for _, name := range []string{channel + "-a", channel + "-b"} {
			go func() {
				var uid string
				e := pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
					var err error
					uid, err = s.changeAITaskExecutionTx(ctx, tx, name, false, oct02AIDeliveryClaims())
					return err
				})
				result <- attempt{uid, e}
			}()
		}
		one, two := <-result, <-result
		if one.err != nil {
			one, two = two, one
		}
		if one.err != nil || !errors.Is(two.err, errAIAlreadyActive) || one.uid != two.uid || one.uid == "" {
			t.Fatalf("%s attempts %q %v %q %v", channel, one.uid, one.err, two.uid, two.err)
		}
		var same bool
		if err = db.QueryRow(ctx, `select quota_channel=$2 and priority=9 and (quota_reserved_tokens>0)=($2='user') from ai_tasks where task_uid=$1`, one.uid, channel).Scan(&same); err != nil || !same {
			t.Fatal(channel, err)
		}
	}
	if err = pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		var used int64
		if e := tx.QueryRow(ctx, `select sum(quota_reserved_tokens) from ai_tasks where quota_channel='user'`).Scan(&used); e != nil {
			return e
		}
		got, e := reserveAITaskQuotaTx(ctx, tx, 42, used+49, aiTokenPlan{100, 40})
		if e != nil || got != 49 {
			return fmt.Errorf("clipped=%d err=%v", got, e)
		}
		if _, e = reserveAITaskQuotaTx(ctx, tx, 42, used+39, aiTokenPlan{100, 40}); !errors.Is(e, errAIQuotaExceeded) {
			return errors.New("underfunded prompt admitted")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	get := func(query string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		s.adminAITasks(rec, httptest.NewRequest("GET", "/?"+query, nil))
		if rec.Code != 200 || strings.Contains(rec.Body.String(), `"payload"`) || strings.Contains(rec.Body.String(), "Example") {
			t.Fatalf("unexpected list %d %s", rec.Code, rec.Body)
		}
		return rec
	}
	first := get("limit=1")
	cursor := first.Header().Get("X-Next-Cursor")
	if cursor == "" || first.Header().Get("X-Has-More") != "true" || first.Body.String() == get("limit=1&cursor="+cursor).Body.String() {
		t.Fatal("keyset page")
	}
	if !strings.Contains(get("taskUid=admin-a").Body.String(), "admin-a") || strings.Contains(get("q=Hello").Body.String(), "admin-a") || !strings.Contains(get("q=Hello&searchBody=true").Body.String(), "admin-a") {
		t.Fatal("task search isolation")
	}
}

func TestW09CapacityDeferralAndPeriodLimitsIntegration(t *testing.T) {
	db := oct02AITestPool(t)
	worker := NewAIWorker(db, nil, "")
	ctx := t.Context()
	p := preparedAITask{taskType: aiTaskContentTranslation, provider: aiProviderConfig{Code: "fixture"}, model: aiModelConfig{Model: "small"}, reservationTokens: 20, timeout: time.Minute}
	for range 2 {
		if _, _, e := worker.reserveProviderRequestBudget(ctx, p); e != nil {
			t.Fatal(e)
		}
	}
	short, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if _, _, e := worker.waitForAIRequest(short, p, nil); !errors.Is(e, errAIConcurrencyBusy) {
		t.Fatalf("expected deferral, got %v", e)
	}
	var events int
	if err := db.QueryRow(ctx, `select count(*) from ai_task_logs where request_state='reserved'`).Scan(&events); err != nil || events != 2 {
		t.Fatal(events, err)
	}
}

func TestW09AnomalousUsageCannotPublishIntegration(t *testing.T) {
	db := oct02AITestPool(t)
	worker := NewAIWorker(db, nil, "")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"choices":[{"finish_reason":"stop","message":{"content":"{}"}}],"usage":{"prompt_tokens":101,"completion_tokens":7}}`)
	}))
	defer server.Close()
	p := preparedAITask{taskType: aiTaskContentTranslation, timeout: time.Second, provider: aiProviderConfig{Code: "openai", BaseURL: server.URL, APIKey: "test"}, model: aiModelConfig{Model: "fixture"}, prompt: "hello", reservationTokens: 100, maxOutputTokens: 20}
	result, usage, err := worker.executePreparedTask(t.Context(), p)
	if err == nil || result != nil || usage.InputTokens != 0 {
		t.Fatal("invalid usage accepted", result, usage, err)
	}
	var stored aiRequestBudget
	if err = db.QueryRow(t.Context(), `select payload from ai_task_logs where request_state='usage_unknown'`).Scan(&stored); err != nil || stored.Anomaly != "outside_admission" || stored.ReservedTokens != 100 || stored.Reported == nil || stored.Reported.InputTokens != 101 || stored.Reported.OutputTokens != 7 {
		t.Fatal("missing original counters", stored, err)
	}
}
