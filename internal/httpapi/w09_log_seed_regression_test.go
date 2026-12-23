package httpapi

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"mcmods-cn-backend/internal/config"
	"mcmods-cn-backend/internal/runtimelog"
	"mcmods-cn-backend/internal/security"
)

func TestW09RuntimeCursorIsPerBootAndLossAware(t *testing.T) {
	all := make([]runtimelog.Entry, 7)
	for i := range all {
		all[i] = runtimelog.Entry{ID: uint64(i + 4), CreatedAt: time.Unix(1700000000, int64(i)), Line: "password=secret"}
	}
	match := func(runtimelog.Entry) bool { return true }
	page := runtimePage(all, 0, 2, "", "", match, "")
	if page.OmittedCount != 5 || page.LastID != 10 || strings.Contains(page.Items[0].Line, "secret") {
		t.Fatalf("tail %+v", page)
	}
	for _, tt := range []struct {
		after                  uint64
		instance, boot, reason string
	}{
		{6, "other", runtimeBoot, "source_changed"}, {6, runtimeInstance, "old", "source_changed"}, {15, runtimeInstance, runtimeBoot, "ahead"}, {1, runtimeInstance, runtimeBoot, "evicted"}, {6, "", "", "source_changed"},
	} {
		got := runtimePage(all, tt.after, 2, tt.instance, tt.boot, match, "")
		if !got.ResetNeeded || got.ResetReason != tt.reason || got.OmittedCount != 5 || got.Items[1].ID != 10 {
			t.Fatal(got)
		}
	}
	for _, id := range []uint64{4, 6, 8} {
		got := runtimePage(all, id, 2, runtimeInstance, runtimeBoot, match, "")
		if len(got.Items) != 2 || got.LastID != id+2 || got.HasMore != (id < 8) || got.Items[0].ID != id+1 || got.ResetNeeded {
			t.Fatalf("increment %+v", got)
		}
	}
	for _, query := range []string{"afterId=-1", "afterId=", "from=bad", "to=bad", "from=2025-05-03&to=2025-05-01", "limit=0", "limit=3&limit=5"} {
		w := httptest.NewRecorder()
		new(Server).adminRuntimeLogs(w, httptest.NewRequest("GET", "/?"+query, nil))
		if w.Code != 400 {
			t.Errorf("accepted %s", query)
		}
	}
	a, _ := parseLogTime("2026-03-08T00:00:00-05:00", false)
	b, _ := parseLogTime("2026-03-09T00:00:00-04:00", true)
	if b.Sub(a) != 23*time.Hour {
		t.Fatal("local DST day lost")
	}
	ingestor := newAccessLogIngestor(&accessLogWriterStub{}, accessLogIngestorOptions{Capacity: 16, BatchSize: 8, FlushInterval: time.Hour, WriteTimeout: time.Second})
	built := 0
	for i := 0; i < 34; i++ {
		code := 200
		if i >= 32 {
			code = 500
		}
		ingestor.captureLazy("GET", "/api/v1/mods", code, func() accessLogRecord { built++; return accessLogRecord{} })
	}
	if err := ingestor.Close(t.Context()); err != nil || built != 4 || ingestor.Metrics().SampledOut != 30 {
		t.Fatal(built, err)
	}
}

func TestW09ArchivePrivacyAndBudget(t *testing.T) {
	var buf bytes.Buffer
	archive := zip.NewWriter(&buf)
	for _, name := range []string{"ok.log", "binary.jpg", "incomplete.txt"} {
		f, err := archive.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		data := []byte("api_key=example")
		if name == "incomplete.txt" {
			data = []byte{0}
		}
		if _, err = f.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	if err := archive.Close(); err != nil {
		t.Fatal(err)
	}
	budget := logExpansionBudget{}
	entries, _, err := budget.sanitizeLogFile("logs.zip", "application/zip", buf.Bytes())
	if err != nil || len(entries) != 1 || len(budget.skipped) != 2 || budget.skipped[0] != (skippedLogEntry{1, "non_text"}) || budget.skipped[1] != (skippedLogEntry{2, "decode_failed"}) {
		t.Fatal(entries, budget.skipped, err)
	}
	long := strings.Repeat("测", 150)
	title, name, entries := publicLogNames("contact private@example.org", "private@example.org.zip", []logShareEntryWrite{{Name: long + "1.log"}, {Name: long + "2.log"}, {Name: "private@example.org.log"}})
	if strings.Contains(title+name+entries[2].Name, "private") || entries[0].Name == entries[1].Name || !strings.HasSuffix(entries[0].Name, ".log") {
		t.Fatal("public metadata leak or collision", title, name, entries)
	}
	dto := publicLogShareResponse{Entries: make([]logShareEntryMetadata, 200)}
	for i := range dto.Entries {
		dto.Entries[i].Name = strings.Repeat("&", 300)
	}
	if _, err = encodeLogMetadata(dto); err == nil {
		t.Fatal("escaped metadata exceeds the final DTO limit")
	}
	decoded, err := decodeLogText(bytes.Repeat([]byte{0xd6, 0xd0}, (7 << 20)))
	if err != nil || int64(len(decoded)) <= maxLogSourceBytes || budget.chargeSanitized(decoded) != nil {
		t.Fatal("GBK decoded limit", len(decoded), err)
	}
	if err = budget.chargeSanitized(strings.Repeat("x", int(maxLogSanitizedBytes)+1)); err == nil {
		t.Fatal("sanitized cap bypassed")
	}
}

func BenchmarkW09Redaction(b *testing.B) {
	input := strings.Repeat("password='private value' username=abc 10.10.0.1\n", 1024)
	b.SetBytes(int64(len(input)))
	b.ReportAllocs()
	for b.Loop() {
		_, counts := redactLogText(input)
		if counts["secret_field"] != 1024 {
			b.Fatal(counts)
		}
	}
}

type waveBlockedWriter struct {
	*httptest.ResponseRecorder
	entered chan struct{}
	release chan struct{}
}

func (w waveBlockedWriter) Write(p []byte) (int, error) {
	select {
	case <-w.entered:
	default:
		close(w.entered)
	}
	<-w.release
	return w.ResponseRecorder.Write(p)
}

func TestW09LogUpgradeAndSlowArchiveIntegration(t *testing.T) {
	ctx := t.Context()
	db := newOCT02IsolatedDatabase(t, ctx)
	var owner int64
	if e := db.QueryRow(ctx, `select id from users where username='autobot'`).Scan(&owner); e != nil {
		t.Fatal(e)
	}
	conf := db.Config()
	conf.MaxConns = 1
	single, err := pgxpool.NewWithConfig(ctx, conf)
	if err != nil {
		t.Fatal(err)
	}
	defer single.Close()
	s := &Server{db: single}
	// Under raw JSON this would fit. HTML escaping of '&' makes it too large.
	large := make([]logShareEntryWrite, maxLogArchiveFiles)
	for i := range large {
		large[i] = makeLogShareEntry(fmt.Sprintf("%03d%s.log", i, strings.Repeat("&", 174)), strings.Repeat("&", 120), "body")
	}
	if _, err = s.persistReadyLogShare(ctx, owner, "file", 0, "large", "large.zip", time.Now().Add(time.Hour), map[string]int{}, large); err == nil {
		t.Fatal("unreadable publication committed")
	}
	var id int64
	if err = db.QueryRow(ctx, `select count(*) from log_shares where title='large'`).Scan(&id); err != nil || id != 0 {
		t.Fatal("metadata rollback", err)
	}
	if err = db.QueryRow(ctx, `insert into log_shares(public_code,owner_user_id,source_type,title,original_name,status,redaction_version,redaction_applied_version,expires_at)
 values('legacy-wave09',$1,'file','private@example.org','logs.zip','ready',1,1,now()+interval '1 day') returning id`, owner).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(ctx, `insert into log_share_entries(log_share_id,entry_index,safe_display_name,content_type,sanitized_text,byte_size,line_count,checksum,status)
 select $1,n,n||'.log','text/plain','password=secret',15,1,'','ready' from generate_series(0,17) n`, id); err != nil {
		t.Fatal(err)
	}
	if _, _, err = s.loadLogShareMetadata(ctx, "legacy-wave09", security.Claims{}); !errors.Is(err, errRedactionPending) {
		t.Fatal("legacy visible before migration", err)
	}
	if err = s.upgradeLogBatch(ctx, id, false); !errors.Is(err, errRedactionPending) {
		t.Fatal("must commit one batch", err)
	}
	var n int
	if err = db.QueryRow(ctx, `select count(*) from log_share_entries where log_share_id=$1 and applied_version=$2`, id, logRedactionVersion).Scan(&n); err != nil || n != 16 {
		t.Fatalf("batch %d %v", n, err)
	}
	if err = s.upgradeLogBatch(ctx, id, false); err != nil {
		t.Fatal(err)
	}
	share, record, err := s.loadLogShareMetadata(ctx, "legacy-wave09", security.Claims{})
	if err != nil || len(share.Entries) != 18 || strings.Contains(share.Title, "private") || share.RedactionCounts["secret_field"] != 18 {
		t.Fatal("upgrade final", err, share)
	}
	w := waveBlockedWriter{httptest.NewRecorder(), make(chan struct{}), make(chan struct{})}
	done := make(chan error, 1)
	go func() {
		done <- s.sendLogArchive(w, httptest.NewRequest("GET", "/", nil).WithContext(ctx), share, record)
	}()
	select {
	case <-w.entered:
	case err := <-done:
		t.Fatalf("no response: %v", err)
	case <-time.After(10 * time.Second):
		close(w.release)
		t.Fatal("blocked generating archive")
	}
	check, cancel := context.WithTimeout(ctx, time.Second)
	err = single.Ping(check)
	cancel()
	close(w.release)
	if send := <-done; err != nil || send != nil {
		t.Fatalf("writer pinned connection: %v %v", err, send)
	}
	z, err := zip.NewReader(bytes.NewReader(w.Body.Bytes()), int64(w.Body.Len()))
	if err != nil || len(z.File) != 18 {
		t.Fatal("zip", err)
	}
}

func TestW09PolicyVersionsAndManualSeedReplayIntegration(t *testing.T) {
	ctx := t.Context()
	db := newOCT02IsolatedDatabase(t, ctx)
	cfg := config.Load()
	user, _, token := createTEST044User(t, ctx, db, cfg, "wave09operator", "UTC")
	grantTEST044Permissions(t, ctx, db, user, "seed_crawler.run", "seed_crawler.configure", "log.read", "log.write")
	actor, err := security.ParseToken(cfg.JWTSecret, token)
	if err != nil {
		t.Fatal(err)
	}
	actor.Subject = user
	s := &Server{db: db, cfg: cfg}
	invoke := func(handler http.HandlerFunc, body any) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest("PUT", "/admin", bytes.NewReader(raw)).WithContext(context.WithValue(ctx, claimsContextKey, actor))
		req.Header.Set("Idempotency-Key", "wave-manual-run-key-12345")
		rec := httptest.NewRecorder()
		handler(rec, req)
		return rec
	}
	race := func(handler http.HandlerFunc, body any) {
		outcomes := make(chan *httptest.ResponseRecorder, 2)
		for range 2 {
			go func() { outcomes <- invoke(handler, body) }()
		}
		a, b := <-outcomes, <-outcomes
		if a.Code != 200 {
			a, b = b, a
		}
		if a.Code != 200 || b.Code != 409 {
			t.Fatalf("concurrent policy update %d %s %d %s", a.Code, a.Body, b.Code, b.Body)
		}
	}
	var entry int64
	if err = db.QueryRow(ctx, `insert into app_logs(category,level,action,target,payload) values('system','info','diagnostics','private-needle','{"data":"private-needle"}') returning id`).Scan(&entry); err != nil {
		t.Fatal(err)
	}
	page, err := s.loadLogPage(ctx, logPageRequest{Category: "system", Limit: 10})
	serialized, _ := json.Marshal(page.Items)
	if err != nil || !bytes.Contains(serialized, []byte("diagnostics")) || bytes.Contains(serialized, []byte("private-needle")) {
		t.Fatalf("log summary %s: %v", serialized, err)
	}
	for _, test := range []struct {
		category, purpose string
		want              int
	}{{"system", "", 400}, {"download", "incident", 404}, {"system", "incident", 200}} {
		rec := invoke(s.adminLogDetail, map[string]any{"category": test.category, "id": entry, "purpose": test.purpose})
		if rec.Code != test.want || strings.Contains(rec.Body.String(), "private-needle") != (test.want == 200) {
			t.Fatal(rec.Code, rec.Body)
		}
	}
	var readCount int
	if err = db.QueryRow(ctx, `select count(*) from app_logs where actor_id=$1 and action='read_log_detail'`, user).Scan(&readCount); err != nil || readCount != 1 {
		t.Fatal(readCount, err)
	}
	logCfg := defaultLogConfig()
	logCfg.Enabled = false
	race(s.updateLogConfig, logCfg)
	for _, test := range []struct {
		revision int
		want     int
	}{{0, 428}, {1, 409}, {2, 200}} {
		rec := invoke(s.runLogCleanup, map[string]int{"revision": test.revision})
		if rec.Code != test.want || rec.Code == 200 && !strings.Contains(rec.Body.String(), `"disabled":true`) {
			t.Fatal(rec.Code, rec.Body)
		}
	}
	prior, err := loadSeedConfig(ctx, db, "")
	if err != nil {
		t.Fatal(err)
	}
	seed := prior.Config
	seed.Enabled = true
	seed.ProjectTypes = []string{" MOD ", "mod", "plugin", "mod", "resource_pack"}
	seed.TargetLocales = []string{"fr-FR", "fr-FR"}
	race(s.adminSeedCrawler, seed)
	after, err := loadSeedConfig(ctx, db, "")
	if err != nil || after.Config.Revision != 2 || len(after.Config.ProjectTypes) != 3 || len(after.Config.TargetLocales) != 1 || after.NextRunAt == nil {
		t.Fatal(after, err)
	}
	first := invoke(s.queueSeedRun, map[string]bool{"dryRun": true})
	replay := invoke(s.queueSeedRun, map[string]bool{"dryRun": true})
	conflict := invoke(s.queueSeedRun, map[string]bool{"dryRun": false})
	if first.Code != 202 || replay.Code != 202 || first.Body.String() != replay.Body.String() || conflict.Code != 409 {
		t.Fatalf("replay %d %s, %d %s, %d %s", first.Code, first.Body, replay.Code, replay.Body, conflict.Code, conflict.Body)
	}
	var runs int
	if err = db.QueryRow(ctx, `select count(*) from seed_crawler_runs where requested_by=$1`, user).Scan(&runs); err != nil || runs != 1 {
		t.Fatal(runs, err)
	}
}

func TestW09SeedDeferralPolicyAndUnsentCircuitIntegration(t *testing.T) {
	ctx := t.Context()
	db := newOCT02IsolatedDatabase(t, ctx)
	id := configureSeededAutomationFixture(t, ctx, db, "project.create", "project.edit")
	worker := NewSeedCrawlerWorker(config.Load(), db)
	var run, candidate int64
	if _, err := db.Exec(ctx, `update seed_crawler_configs set enabled=true,target_locales=array['fr-FR','en-US']`); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(ctx, `insert into seed_crawler_runs(actor_id,status,lease_owner,lease_expires_at) values($1,'running','wave',now()+interval '10 minutes') returning id`, id).Scan(&run); err != nil {
		t.Fatal(err)
	}
	ctx = withSeedCrawlerRunLease(ctx, run, "wave")
	if err := db.QueryRow(ctx, `insert into seed_crawler_candidates(first_seen_run_id,last_seen_run_id,project_type,external_project_id,translation_source)
 values($1,$1,'mod','unseen','{"defaultLocale":"en-US","primaryName":"Hello"}') returning id`, run).Scan(&candidate); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, `insert into system_settings(key,value) values('ai.config','"broken"') on conflict(key) do update set value=excluded.value`); err != nil {
		t.Fatal(err)
	}
	if _, err := worker.translateSeedDraft(ctx, candidate, []byte(`{"defaultLocale":"en-US","primaryName":"Hello"}`), 10000); err == nil {
		t.Fatal("configuration error treated as disabled")
	}
	if _, err := db.Exec(ctx, `delete from system_settings where key='ai.config'`); err != nil {
		t.Fatal(err)
	}
	if err := worker.reserveSeedDraftSlot(ctx, candidate, id); err != nil {
		t.Fatal(err)
	}
	if err := worker.reserveSeedDraftSlot(ctx, candidate, id); !errors.Is(err, errSeedSlotUnavailable) {
		t.Fatalf("busy candidate mistaken for limit: %v", err)
	}
	reserved, ok, err := worker.reserveSeedTranslationBudget(ctx, candidate, "fr-FR", "v1", 1000, 500)
	if err != nil || !ok {
		t.Fatal(err, ok)
	}
	if err = worker.settleSeedTranslationBudget(ctx, reserved, "failed", aiTaskUsage{}, errProviderCoolingDown.Error(), nil); err != nil {
		t.Fatal(err)
	}
	var released bool
	if err = db.QueryRow(ctx, `select t.paid_attempt=0 and t.quota_reserved_tokens=0 and u.reserved=0 and t.failure_kind='unsent' from seed_crawler_translation_tasks t join seed_daily_usage u using(usage_date) where t.candidate_id=$1`, candidate).Scan(&released); err != nil || !released {
		t.Fatal("unsent held", err)
	}
	if _, err = db.Exec(ctx, `update seed_crawler_translation_tasks set paid_attempt=attempts,failure_kind='usage_unknown',retry_at='infinity' where candidate_id=$1`, candidate); err != nil {
		t.Fatal(err)
	}
	due := func(manual bool) {
		var infinite bool
		if e := db.QueryRow(ctx, `select (`+seedNextLanguageSQL+`)='infinity'`, candidate).Scan(&infinite); e != nil || infinite != manual {
			t.Fatalf("manual %v err %v", infinite, e)
		}
	}
	due(true)
	if _, err = db.Exec(ctx, `insert into seed_crawler_translation_tasks(candidate_id,locale,status,retry_at) values($1,'en-US','pending',now())`, candidate); err != nil {
		t.Fatal(err)
	}
	due(false)
	if _, err = db.Exec(ctx, `update seed_crawler_translation_tasks set status='completed' where locale='en-US'`); err != nil {
		t.Fatal(err)
	}
	due(true)
}

func TestW09ProbeReuseAndRetryAfter(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	if providerRetryDelay("999999", now) != time.Hour || providerRetryDelay(now.Add(time.Minute).Format(http.TimeFormat), now) != time.Minute || providerRetryDelay("-3", now) != 0 {
		t.Fatal("Retry-After bounds")
	}
	calls := 0
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		fmt.Fprint(w, `{"total_hits":1,"hits":[{"project_id":"one","slug":"project","downloads":101}]}`)
	}))
	defer provider.Close()
	var cfg modImportConfig
	cfg.Modrinth.BaseURL = provider.URL
	hits, err := fetchSeedModrinthProjects(t.Context(), provider.Client(), cfg, "mod", 1)
	if err != nil || calls != 1 || len(hits) != 1 {
		t.Fatal(calls, err)
	}
	if _, ok := normalizeSeedCrawlerTypes([]string{"mod", "mod", "mod", "mod", "unknown"}); ok {
		t.Fatal("unknown trailing project type")
	}
}

func TestW09RetentionAndHistoryIntegration(t *testing.T) {
	ctx := t.Context()
	db := newOCT02IsolatedDatabase(t, ctx)
	s := &Server{db: db}
	var owner int64
	if err := db.QueryRow(ctx, `select id from users where username='autobot'`).Scan(&owner); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, `insert into log_shares(public_code,owner_user_id,source_type,title,status,redaction_version,redaction_applied_version,expires_at)
	select 'history-wave09-'||n,$1,'paste','summary',case when n<3 then 'expired' else 'ready' end,1,4,
	now()+make_interval(days=>case n when 1 then -31 when 2 then -1 else 10 end) from generate_series(1,5) n`, owner); err != nil {
		t.Fatal(err)
	}
	type history struct {
		Next  string `json:"nextCursor"`
		Prev  string `json:"previousCursor"`
		Total *int   `json:"total"`
		Items []struct {
			Code    string `json:"public_code"`
			Version int    `json:"redaction_version"`
		} `json:"items"`
	}
	page := func(extra string) history {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("GET", "/?status=ready&limit=2"+extra, nil).WithContext(context.WithValue(ctx, claimsContextKey, security.Claims{Subject: owner}))
		s.myLogShares(rec, req)
		if rec.Code != 200 {
			t.Fatal(rec.Code, rec.Body)
		}
		return decodeTEST022Data[history](t, rec.Body.Bytes())
	}
	first := page("")
	if len(first.Items) != 2 || first.Next == "" || first.Total != nil || first.Items[0].Version != 4 {
		t.Fatal(first)
	}
	next := page("&cursor=" + first.Next + "&includeTotal=true")
	if len(next.Items) != 1 || next.Prev == "" || next.Total == nil || *next.Total != 3 || next.Items[0].Code == first.Items[1].Code {
		t.Fatal(next)
	}
	prev := page("&before=" + next.Prev)
	if len(prev.Items) != 2 || prev.Items[0] != first.Items[0] || prev.Items[1] != first.Items[1] {
		t.Fatal(prev)
	}
	if _, err := db.Exec(ctx, `insert into ai_task_logs(event,payload,created_at)
	select 'provider_request_usage',jsonb_build_object('state',s),now()-interval '95 days' from unnest(array['settled','reserved','usage_unknown','reconcile']) s;
	insert into ai_quota_periods values('site','default','day',now()-interval '122 days',1,2,3);
	insert into app_logs(category,action,created_at) select 'api_access','old',now()-interval '10 years' from generate_series(1,2005);
	insert into app_logs(category,action,created_at) values('security','keep',now()-interval '10 years')`); err != nil {
		t.Fatal(err)
	}
	NewMaintenanceWorker(s).prune(ctx)
	var retained bool
	if err := db.QueryRow(ctx, `select (select count(*)=3 and bool_and(request_state<>'settled') from ai_task_logs where event='provider_request_usage')
	and not exists(select from ai_quota_periods) and not exists(select from log_shares where public_code='history-wave09-1')
	and exists(select from log_shares where public_code='history-wave09-2' and title='')`).Scan(&retained); err != nil || !retained {
		t.Fatal(retained, err)
	}
	conn, err := db.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	cfg := defaultLogConfig()
	cfg.Enabled = true
	stmts := logCleanupStatements(cfg, logCleanupBatchSize)
	out := newLogCleanupResult()
	if err = runLogBatches(ctx, conn, stmts, &out); err != nil {
		t.Fatal(err)
	}
	if err = measureLogBacklog(ctx, conn, stmts, &out); err != nil || out.Deleted["api_access"] != 2005 || out.HasMore || out.RemainingCounts["api_access"] != 0 {
		t.Fatal(out, err)
	}
	if err = conn.QueryRow(ctx, `select exists(select from app_logs where category='security' and action='keep')`).Scan(&retained); err != nil || !retained {
		t.Fatal(retained, err)
	}
}
