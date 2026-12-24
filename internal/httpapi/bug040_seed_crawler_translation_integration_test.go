package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"mcmods-cn-backend/internal/config"
	"mcmods-cn-backend/internal/database"
	"mcmods-cn-backend/internal/security"
)

func TestBUG040SeedCrawlerTranslationsReachDraftAndSubmittedProjectIntegration(t *testing.T) {
	if os.Getenv("MCMODS_RUN_DB_INTEGRATION") != "1" {
		t.Skip("set MCMODS_RUN_DB_INTEGRATION=1 to verify seed crawler translation publication")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	provider := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		response.Header().Set("Content-Type", "application/json")
		switch request.URL.Path {
		case "/project/bug040-seed":
			_, _ = response.Write([]byte(`{"id":"bug040-external","slug":"bug040-seed","title":"English name","description":"English summary","body":"English body","project_type":"mod","status":"approved","client_side":"required","server_side":"required","categories":["utility"],"game_versions":["1.20.1"],"loaders":["fabric"],"license":{"id":"MIT"}}`))
		case "/project/bug040-external/version":
			_, _ = response.Write([]byte(`[]`))
		case "/project/bug040-plugin":
			_, _ = response.Write([]byte(`{"id":"bug040-plugin-external","slug":"bug040-plugin","title":"English plugin","description":"English plugin summary","body":"English plugin body","project_type":"plugin","status":"approved","categories":["utility"],"game_versions":["1.20.1"],"loaders":["paper"],"license":{"id":"MIT"}}`))
		case "/project/bug040-plugin-external/version":
			_, _ = response.Write([]byte(`[]`))
		case "/project/legacy-active", "/project/legacy-submitted", "/project/legacy-mod":
			id := strings.TrimPrefix(request.URL.Path, "/project/")
			kind, loader := "plugin", "paper"
			if id == "legacy-mod" {
				kind, loader = "mod", "fabric"
			}
			_ = json.NewEncoder(response).Encode(map[string]any{"id": id, "slug": id, "title": id, "description": "English summary", "body": "English body", "project_type": kind, "status": "approved", "categories": []string{"utility"}, "game_versions": []string{"1.20.1"}, "loaders": []string{loader}, "license": map[string]string{"id": "MIT"}})
		case "/project/legacy-active/version", "/project/legacy-submitted/version", "/project/legacy-mod/version":
			_, _ = response.Write([]byte("[]"))
		default:
			http.NotFound(response, request)
		}
	}))
	defer provider.Close()

	aiCalls := 0
	failOnce := true
	aiProvider := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		aiCalls++
		var body struct {
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(request.Body).Decode(&body); err != nil || len(body.Messages) < 2 {
			t.Errorf("decode AI request: messages=%d err=%v", len(body.Messages), err)
			http.Error(response, "bad request", http.StatusBadRequest)
			return
		}
		prompt := body.Messages[len(body.Messages)-1].Content
		locale := "unknown"
		for _, candidate := range supportedContentLocaleList() {
			if strings.Contains(prompt, `"targetLocale":"`+candidate+`"`) {
				locale = candidate
				break
			}
		}
		if locale == "fr-FR" && failOnce {
			failOnce = false
			_ = json.NewEncoder(response).Encode(map[string]any{
				"choices": []map[string]any{{"message": map[string]string{"content": `{"items":[]}`}}},
				"usage":   map[string]int{"prompt_tokens": 3, "completion_tokens": 4},
			})
			return
		}
		nameKey := "primaryName"
		if strings.Contains(prompt, `"key":"name"`) {
			nameKey = "name"
		}
		translated, err := json.Marshal(map[string]any{"items": []map[string]string{
			{"key": nameKey, "text": locale + " name"},
			{"key": "summary", "text": locale + " summary"},
			{"key": "bodyMarkdown", "text": locale + " body"},
		}})
		if err != nil {
			t.Error(err)
			return
		}
		response.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(response).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]string{"content": string(translated)}}},
			"usage":   map[string]int{"prompt_tokens": 3, "completion_tokens": 4},
		})
	}))
	defer aiProvider.Close()

	loaded := config.Load()
	poolConfig, err := pgxpool.ParseConfig(loaded.DB.ConnString())
	if err != nil {
		t.Fatal(err)
	}
	poolConfig.MaxConns = 1
	poolConfig.MinConns = 1
	pool, err := pgxpool.NewWithConfig(ctx, poolConfig)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err = database.InstallEphemeralSchema(ctx, pool); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if dropErr := database.DropEphemeralSchema(context.Background(), pool); dropErr != nil {
			t.Errorf("drop ephemeral schema: %v", dropErr)
		}
	}()

	// These single-connection fixtures install current DDL without production seeds.
	if _, err = pool.Exec(ctx, "insert into seed_crawler_configs(id) values(true)"); err != nil {
		t.Fatal(err)
	}
	actor := seedAuthorizedAutomationFixture(t, ctx, pool, "project.edit", "project.create", "project.create.mod", "project.create.plugin", "content.no-review")
	actorID := actor.Subject
	worker := NewSeedCrawlerWorker(loaded, pool)
	importConfig := defaultModImportConfig()
	importConfig.Modrinth.BaseURL = provider.URL
	importConfig.Modrinth.Token = ""
	sealedImportConfig, err := worker.server.sealSystemSetting(importConfig)
	if err != nil {
		t.Fatal(err)
	}
	aiConfig := aiConfigPayload{
		Providers: []aiProviderConfig{{Code: "bug040", Name: "BUG040", Enabled: true, BaseURL: aiProvider.URL,
			APIKey: "integration-test", Protocol: "openai-compatible"}},
		Models: []aiModelConfig{{Provider: "bug040", Model: "translator", DisplayName: "BUG040 translator", Enabled: true,
			ContextTokens: 8192, MaxOutputTokens: 4096}},
		TaskModels: []aiTaskModelConfig{{TaskType: aiTaskContentTranslation, ModelKey: "bug040/translator",
			TimeoutSeconds: 30}},
	}
	sealedAIConfig, err := worker.server.sealSystemSetting(aiConfig)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `insert into system_settings(key,value,updated_by) values
		($1,$2::jsonb,$4),('ai.config',$3::jsonb,$4)`, modImportConfigSettingKey, sealedImportConfig, sealedAIConfig, actorID); err != nil {
		t.Fatal(err)
	}
	var crawlerRunID int64
	if err = pool.QueryRow(ctx, `insert into seed_crawler_runs(dry_run) values(false) returning id`).Scan(&crawlerRunID); err != nil {
		t.Fatal(err)
	}
	// A direct business integration call still carries a real owned run lease;
	// it cannot manufacture publication authority after the queue owner changed.
	const leaseOwner = "bug040-owned-positive-fixture"
	if _, err = pool.Exec(ctx, `update seed_crawler_runs set actor_id=$2,status='running',lease_owner=$3,lease_expires_at=now()+interval '2 minutes' where id=$1`, crawlerRunID, actorID, leaseOwner); err != nil {
		t.Fatal(err)
	}
	ctx = withSeedCrawlerRunLease(ctx, crawlerRunID, leaseOwner)
	if _, err = pool.Exec(ctx, `update seed_crawler_configs set enabled=true,ai_daily_token_budget=10000 where id`); err != nil {
		t.Fatal(err)
	}
	var candidateID int64
	if err = pool.QueryRow(ctx, `insert into seed_crawler_candidates(first_seen_run_id,last_seen_run_id,external_project_id,project_type,downloads,payload)
		values($1,$1,'bug040-external','mod',1000,'{}') returning id`, crawlerRunID).Scan(&candidateID); err != nil {
		t.Fatal(err)
	}
	hit := seedModrinthHit{ProjectID: "bug040-external", Slug: "bug040-seed", Title: "English name", Downloads: 1000}
	process := func() (string, error) {
		return worker.createSeedDraft(ctx, candidateID, actor, "mod", hit, seedCrawlerRuntimeConfig{AIDailyTokenBudget: 10000, AutoSubmitReview: true})
	}
	wantTranslations := len(supportedEditableContentLocales) - 1
	if status, err := process(); err == nil || status != "" || aiCalls != wantTranslations {
		t.Fatalf("incomplete candidate: status=%q calls=%d err=%v", status, aiCalls, err)
	}
	if _, err = process(); err == nil || aiCalls != wantTranslations {
		t.Fatalf("paid language retried automatically: calls=%d error=%v", aiCalls, err)
	}
	adminID, _, token := createTEST044User(t, ctx, pool, loaded, "seed_retry_admin", "UTC")
	grantTEST044Permissions(t, ctx, pool, adminID, "seed_crawler.run")
	admin, err := security.ParseToken(loaded.JWTSecret, token)
	if err != nil {
		t.Fatal(err)
	}
	admin.Subject = adminID
	req := httptest.NewRequest(http.MethodPost, "/", nil).WithContext(context.WithValue(ctx, claimsContextKey, admin))
	req.SetPathValue("id", hit.ProjectID)
	req.SetPathValue("locale", "fr-FR")
	detail := httptest.NewRecorder()
	worker.server.seedCrawlerCandidateDetail(detail, req)
	var progress struct {
		Data seedCrawlerCandidateDetailResponse
	}
	if detail.Code != 200 || json.Unmarshal(detail.Body.Bytes(), &progress) != nil {
		t.Fatalf("candidate detail %d %s", detail.Code, detail.Body)
	}
	required := 0
	for _, item := range progress.Data.Translations {
		if item.RetryRequired {
			required++
			if item.Locale != "fr-FR" || item.Attempts != 1 {
				t.Fatalf("unexpected paid attempt: %+v", item)
			}
		}
	}
	if required != 1 {
		t.Fatalf("retry-required languages: %d", required)
	}
	for _, want := range []int{http.StatusAccepted, http.StatusConflict} {
		rec := httptest.NewRecorder()
		body := `{"confirmPaidRetry":true,"attempt":1}`
		req.Body = io.NopCloser(strings.NewReader(body))
		req.ContentLength = int64(len(body))
		worker.server.retrySeedTranslation(rec, req)
		if rec.Code != want {
			t.Fatalf("explicit retry returned %d, want %d: %s", rec.Code, want, rec.Body)
		}
	}
	if _, err = pool.Exec(ctx, `create function pg_temp.fail_translated_draft() returns trigger language plpgsql as $$
	begin raise exception 'translated draft save interrupted'; end $$;
	create trigger fail_translated_draft before insert on user_drafts for each row execute function pg_temp.fail_translated_draft()`); err != nil {
		t.Fatal(err)
	}
	if _, err = process(); err == nil || !strings.Contains(err.Error(), "translated draft save interrupted") || aiCalls != wantTranslations+1 {
		t.Fatalf("failed draft save: calls=%d err=%v", aiCalls, err)
	}
	if _, err = pool.Exec(ctx, `drop trigger fail_translated_draft on user_drafts`); err != nil {
		t.Fatal(err)
	}
	status, createErr := process()
	if createErr != nil || status != "submitted" || aiCalls != wantTranslations+1 {
		t.Fatalf("create translated seed draft = %q, calls=%d err=%v", status, aiCalls, createErr)
	}

	var draftPayload []byte
	var submittedAt *time.Time
	if err = pool.QueryRow(ctx, `select payload,submitted_at from user_drafts where draft_key='seed-crawler:bug040-external'`).
		Scan(&draftPayload, &submittedAt); err != nil {
		t.Fatal(err)
	}
	var draft map[string]any
	if err = json.Unmarshal(draftPayload, &draft); err != nil {
		t.Fatal(err)
	}
	draftLocalizations, _ := draft["localizations"].([]any)
	if len(draftLocalizations) != len(supportedEditableContentLocales) {
		t.Errorf("submitted draft localizations=%d, want %d", len(draftLocalizations), len(supportedEditableContentLocales))
	}
	if _, deadField := draft["seedTranslations"]; deadField {
		t.Error("submitted draft still stores translations in the unconsumed seedTranslations field")
	}
	if submittedAt == nil {
		t.Error("auto-submitted draft has no submitted_at")
	}

	var generated, original int
	if err = pool.QueryRow(ctx, `select count(*) filter(where provenance='ai' and source_locale='en-US'),count(*) filter(where provenance='human')
		from content_localizations l join mods m on l.subject_id=m.id and l.subject_type='mod' where m.modrinth_project_id='bug040-external'`).Scan(&generated, &original); err != nil || generated != wantTranslations || original != 1 {
		t.Fatalf("published seed provenance ai/human %d/%d: %v", generated, original, err)
	}
	var publishedLocalizations, snapshotLocalizations, completedTranslations int
	var inputTokens, outputTokens int64
	if err = pool.QueryRow(ctx, `select
		(select count(*)::int from content_localizations localization join mods mod
			on localization.subject_type='mod' and localization.subject_id=mod.id
			where mod.modrinth_project_id='bug040-external'),
		(select jsonb_array_length(revision.snapshot->'localizations') from content_revisions revision join mods mod
			on mod.published_revision_id=revision.id where mod.modrinth_project_id='bug040-external'),
		(select count(*)::int from seed_crawler_translation_tasks where candidate_id=$1 and status='completed'),
		(select coalesce(sum(input_tokens),0) from seed_crawler_translation_tasks where candidate_id=$1),
		(select coalesce(sum(output_tokens),0) from seed_crawler_translation_tasks where candidate_id=$1)`, candidateID).
		Scan(&publishedLocalizations, &snapshotLocalizations, &completedTranslations, &inputTokens, &outputTokens); err != nil {
		t.Fatal(err)
	}
	if aiCalls != wantTranslations+1 || completedTranslations != wantTranslations || inputTokens != int64((wantTranslations+1)*3) || outputTokens != int64((wantTranslations+1)*4) {
		t.Errorf("AI work calls/completed/tokens=%d/%d/%d/%d, want %d/%d/%d/%d", aiCalls, completedTranslations,
			inputTokens, outputTokens, wantTranslations+1, wantTranslations, (wantTranslations+1)*3, (wantTranslations+1)*4)
	}
	if publishedLocalizations != len(supportedEditableContentLocales) || snapshotLocalizations != len(supportedEditableContentLocales) {
		t.Errorf("published/snapshot localizations=%d/%d, want %d/%d after paid translations", publishedLocalizations,
			snapshotLocalizations, len(supportedEditableContentLocales), len(supportedEditableContentLocales))
	}

	var pluginCandidateID int64
	if err = pool.QueryRow(ctx, `insert into seed_crawler_candidates(first_seen_run_id,last_seen_run_id,external_project_id,project_type,downloads,payload)
		values($1,$1,'bug040-plugin-external','plugin',2000,'{}') returning id`, crawlerRunID).Scan(&pluginCandidateID); err != nil {
		t.Fatal(err)
	}
	pluginStatus, pluginCreateErr := worker.createSeedDraft(ctx, pluginCandidateID, actor, "plugin", seedModrinthHit{
		ProjectID: "bug040-plugin-external", Slug: "bug040-plugin", Title: "English plugin", Downloads: 2000,
	}, seedCrawlerRuntimeConfig{AIDailyTokenBudget: 10000, AutoSubmitReview: true})
	if pluginCreateErr != nil || pluginStatus != "submitted" {
		t.Fatalf("create translated plugin seed draft = %q, err=%v", pluginStatus, pluginCreateErr)
	}
	if err = pool.QueryRow(ctx, `select payload from user_drafts where draft_key='seed-crawler:bug040-plugin-external'`).
		Scan(&draftPayload); err != nil {
		t.Fatal(err)
	}
	draft = nil
	if err = json.Unmarshal(draftPayload, &draft); err != nil {
		t.Fatal(err)
	}
	draftLocalizations, _ = draft["localizations"].([]any)
	if len(draftLocalizations) != len(supportedEditableContentLocales) {
		t.Errorf("plugin draft localizations=%d, want %d", len(draftLocalizations), len(supportedEditableContentLocales))
	}
	if _, deadField := draft["seedTranslations"]; deadField {
		t.Error("plugin draft still stores translations in the unconsumed seedTranslations field")
	}
	if err = pool.QueryRow(ctx, `select
		(select count(*)::int from simple_project_localizations localization join simple_projects project on project.id=localization.project_id
			where project.project_type='plugin' and project.modrinth_project_id='bug040-plugin-external'),
		(select jsonb_array_length(revision.snapshot->'localizations') from content_revisions revision join simple_projects project
			on project.published_revision_id=revision.id where project.project_type='plugin' and project.modrinth_project_id='bug040-plugin-external'),
		(select count(*)::int from seed_crawler_translation_tasks where candidate_id=$1 and status='completed'),
		(select coalesce(sum(input_tokens),0) from seed_crawler_translation_tasks where candidate_id=$1),
		(select coalesce(sum(output_tokens),0) from seed_crawler_translation_tasks where candidate_id=$1)`, pluginCandidateID).
		Scan(&publishedLocalizations, &snapshotLocalizations, &completedTranslations, &inputTokens, &outputTokens); err != nil {
		t.Fatal(err)
	}
	if aiCalls != wantTranslations*2+1 || completedTranslations != wantTranslations || inputTokens != int64(wantTranslations*3) || outputTokens != int64(wantTranslations*4) {
		t.Errorf("plugin AI work total-calls/completed/tokens=%d/%d/%d/%d, want %d/%d/%d/%d", aiCalls,
			completedTranslations, inputTokens, outputTokens, wantTranslations*2+1, wantTranslations, wantTranslations*3, wantTranslations*4)
	}
	if publishedLocalizations != len(supportedEditableContentLocales) || snapshotLocalizations != len(supportedEditableContentLocales) {
		t.Errorf("plugin published/snapshot localizations=%d/%d, want %d/%d", publishedLocalizations,
			snapshotLocalizations, len(supportedEditableContentLocales), len(supportedEditableContentLocales))
	}
	// Generation 172 could already have staged or published the original
	// language. Exercise recovery on both sides of that immutable receipt.
	for _, ext := range []string{"legacy-active", "legacy-submitted", "legacy-mod"} {
		kind := "plugin"
		if ext == "legacy-mod" {
			kind = "mod"
		}
		hit := seedModrinthHit{ProjectID: ext, Slug: ext, Title: ext, Downloads: 2000}
		candidate, err := worker.upsertSeedCrawlerCandidate(ctx, crawlerRunID, kind, hit, true)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = worker.createSeedDraft(ctx, candidate.ID, actor, kind, hit, seedCrawlerRuntimeConfig{AutoSubmitReview: ext != "legacy-active"}); err != nil {
			t.Fatal(err)
		}
		if _, err = pool.Exec(ctx, `insert into seed_crawler_translation_tasks(candidate_id,locale,status) values($1,'fr-FR','failed')`, candidate.ID); err != nil {
			t.Fatal(err)
		}
		if _, err = pool.Exec(ctx, `update seed_crawler_candidates c set translation_source=d.payload,translation_retry_at=now()
			from user_drafts d where c.id=$1 and d.draft_key='seed-crawler:'||c.external_project_id`, candidate.ID); err != nil {
			t.Fatal(err)
		}
	}
	stats := map[string]int{}
	if err = worker.recoverLegacySeedTranslations(ctx, actor, seedCrawlerRuntimeConfig{AIDailyTokenBudget: 10000, ProjectTypes: []string{"plugin", "mod"}, BatchSize: 3}, stats); err != nil || stats["failed"] != 0 {
		var reasons []string
		_ = pool.QueryRow(ctx, `select array_agg(last_error) from seed_crawler_candidates where external_project_id like 'legacy-%'`).Scan(&reasons)
		t.Fatalf("legacy repair: %v, %v, %v", stats, err, reasons)
	}
	var activeLocales, receiptLocales, proposedLocales int
	if err = pool.QueryRow(ctx, `select
		(select jsonb_array_length(payload->'localizations') from user_drafts where draft_key='seed-crawler:legacy-active'),
		(select jsonb_array_length(payload->'localizations') from user_drafts where draft_key='seed-crawler:legacy-submitted'),
		(select jsonb_array_length(rev.snapshot->'localizations') from change_requests req join content_revisions rev on rev.id=req.proposed_revision_id
			where req.status='pending' and req.entity_type='plugin' and req.metadata ? 'seedCandidateId')`).Scan(&activeLocales, &receiptLocales, &proposedLocales); err != nil {
		t.Fatal(err)
	}
	if activeLocales != 8 || receiptLocales != 1 || proposedLocales != 8 {
		t.Errorf("legacy locales active/receipt/proposal=%d/%d/%d", activeLocales, receiptLocales, proposedLocales)
	}
	var recoveredModID, proposalID int64
	var snapshotBytes []byte
	if err = pool.QueryRow(ctx, `select cr.entity_id,r.id,r.snapshot from change_requests cr join content_revisions r on r.id=cr.proposed_revision_id
		where cr.status='pending' and cr.entity_type='mod' and cr.metadata ? 'seedCandidateId'`).Scan(&recoveredModID, &proposalID, &snapshotBytes); err != nil {
		t.Fatal(err)
	}
	var proposal createModRequest
	if err = json.Unmarshal(snapshotBytes, &proposal); err != nil {
		t.Fatal(err)
	}
	func() {
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		if _, err = tx.Exec(ctx, `insert into content_localizations(subject_type,subject_id,locale,name,provenance,review_status) values('mod',$1,'fr-FR','Human before approval','human','approved')`, recoveredModID); err != nil {
			t.Fatal(err)
		}
		if err = publishRecoveredModTranslationsTx(ctx, tx, recoveredModID, proposalID, actorID, proposal); err != nil {
			t.Fatal(err)
		}
		var human, generated int
		if err = tx.QueryRow(ctx, `select count(*) filter(where locale='fr-FR' and name='Human before approval' and provenance='human'),count(*) filter(where provenance='ai' and published_revision_id=$2)
			from content_localizations where subject_type='mod' and subject_id=$1`, recoveredModID, proposalID).Scan(&human, &generated); err != nil || human != 1 || generated != wantTranslations-1 {
			t.Fatalf("recovery provenance: human=%d generated=%d error=%v", human, generated, err)
		}
		if _, err = tx.Exec(ctx, "update content_localizations set name='changed source' where subject_type='mod' and subject_id=$1 and locale=$2", recoveredModID, proposal.DefaultLocale); err != nil {
			t.Fatal(err)
		}
		if err = publishRecoveredModTranslationsTx(ctx, tx, recoveredModID, proposalID, actorID, proposal); !errors.Is(err, errSeedTranslationSourceChanged) {
			t.Fatalf("approved stale source: %v", err)
		}
	}()
	var attempts, requests int
	if err = pool.QueryRow(ctx, `select count(distinct (payload->>'seedAttempt')::int),count(*) from ai_task_logs
		where event=$1 and payload->>'seedCandidateId'=$2::bigint::text and payload->>'seedLocale'='fr-FR'`, aiRequestBudgetEvent, candidateID).Scan(&attempts, &requests); err != nil || attempts != 2 || requests != 2 {
		t.Fatalf("paid French attempts must retain both distinct request receipts: %d/%d: %v", attempts, requests, err)
	}
	callsBeforeReplacement := aiCalls
	var oldUID, newUID string
	var oldCharges int64
	var legacyID int64
	if err = pool.QueryRow(ctx, `select c.id,c.bound_draft_id,(select sum(input_tokens+output_tokens+quota_reserved_tokens) from seed_crawler_translation_tasks where candidate_id=c.id)
		from seed_crawler_candidates c where external_project_id='legacy-active'`).Scan(&legacyID, &oldUID, &oldCharges); err != nil {
		t.Fatal(err)
	}
	if err = pool.QueryRow(ctx, `with original as (delete from user_drafts where public_id=$1 returning *)
		insert into user_drafts(user_id,draft_key,project_key,project_title,kind,title,edit_url,payload,expires_at)
		select user_id,draft_key,project_key,project_title,kind,title,edit_url,payload,expires_at from original returning public_id`, oldUID).Scan(&newUID); err != nil || newUID == oldUID {
		t.Fatalf("replacement: %s %v", newUID, err)
	}
	for _, unbound := range []bool{false, true} {
		if _, err = pool.Exec(ctx, `update seed_crawler_candidates c set translation_source=d.payload,translation_retry_at=now(),bound_draft_id=case when $3 then null else c.bound_draft_id end
			from user_drafts d where c.id=$1 and d.public_id=$2`, legacyID, newUID, unbound); err != nil {
			t.Fatal(err)
		}
		if err = worker.repairLegacySeedDraft(ctx, legacyID, actor, 10000); err != nil {
			t.Fatal(err)
		}
		var closed bool
		var retained int64
		if err = pool.QueryRow(ctx, `select translation_source is not null and review_state='binding_required' and translation_retry_at='infinity',(select sum(input_tokens+output_tokens+quota_reserved_tokens) from seed_crawler_translation_tasks where candidate_id=c.id)
			from seed_crawler_candidates c where id=$1`, legacyID).Scan(&closed, &retained); err != nil || !closed || aiCalls != callsBeforeReplacement || retained != oldCharges {
			t.Fatalf("replacement or unbound recovery crossed original receipt: closed=%v calls=%d charges=%d error=%v", closed, aiCalls, retained, err)
		}
	}
	// A superseded proposal is reviewable by locale, with an exact version
	// precondition. Confirming one language must not publish the others.
	if _, err = pool.Exec(ctx, `update change_requests set status='rejected' where proposed_revision_id=$1 and status='pending'`, proposalID); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `update seed_crawler_candidates c set review_baseline=r.id,review_snapshot=r.snapshot,review_state='revision_changed'
 from user_drafts d join change_requests cr on cr.id=d.change_request_id join content_revisions r on r.id=cr.proposed_revision_id
 where d.public_id=c.bound_draft_id and c.external_project_id='legacy-mod'`); err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest("GET", "/?reviewLocale=fr-FR", nil).WithContext(req.Context())
	request.SetPathValue("id", "legacy-mod")
	view := httptest.NewRecorder()
	worker.server.seedCrawlerCandidateDetail(view, request)
	var data struct {
		Data seedCrawlerCandidateDetailResponse
	}
	if view.Code != 200 || json.Unmarshal(view.Body.Bytes(), &data) != nil || data.Data.Review == nil || len(data.Data.Review.Diff) == 0 || data.Data.Review.Current == nil {
		t.Fatalf("manual review %d %s", view.Code, view.Body)
	}
	v := data.Data.Review
	for attempt, want := range []int{409, 202, 409} {
		revision := *v.Current
		if attempt == 0 {
			revision++
		}
		body, _ := json.Marshal(map[string]any{"currentRevision": revision, "baselineRevision": v.Baseline})
		review := httptest.NewRequest("POST", "/", strings.NewReader(string(body))).WithContext(req.Context())
		review.SetPathValue("id", "legacy-mod")
		review.SetPathValue("locale", "fr-FR")
		recorder := httptest.NewRecorder()
		worker.server.reviewSeedTranslation(recorder, review)
		if recorder.Code != want {
			t.Fatalf("review returned %d, want %d %s", recorder.Code, want, recorder.Body)
		}
	}
	var receipts int
	if err = pool.QueryRow(ctx, `select count(*) from seed_translation_receipts st join change_requests cr on cr.proposed_revision_id=st.revision_id where cr.status='pending' and cr.entity_type='mod' and cr.entity_id=$1`, recoveredModID).Scan(&receipts); err != nil || receipts != 1 {
		t.Fatalf("isolated manual translation %d %v", receipts, err)
	}
}
