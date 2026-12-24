package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"mcmods-cn-backend/internal/security"
)

func TestTranslationPayloadBoundsGlossaryAndProtectedText(t *testing.T) {
	const source = "a ~~~code~~~ and {{ player name }}"
	input := map[string]any{"sourceLocale": "en-US", "targetLocale": "fr-FR", "items": []map[string]string{{"key": "name", "text": source}}, "glossary": "client supplied", "glossaryHash": "untrusted"}
	hash := freezeTranslationGlossary(input, "Mod = module")
	raw, _ := json.Marshal(input)
	prompt, err := buildTranslationPrompt(aiTaskI18nTranslation, "", raw)
	if err != nil || hash == "" || !strings.Contains(prompt, "Mod = module") || strings.Contains(prompt, "client supplied") {
		t.Fatalf("glossary prompt: %v", err)
	}
	for _, field := range []string{"sourceLocale", "targetLocale", "glossaryHash"} {
		saved := input[field]
		input[field] = "invalid tag!"
		invalid, _ := json.Marshal(input)
		input[field] = saved
		if _, err := buildTranslationPrompt(aiTaskI18nTranslation, "", invalid); err == nil {
			t.Errorf("accepted invalid %s", field)
		}
	}
	for _, damaged := range []string{"a ~~~other~~~ and {{ player name }}", "a ~~~code~~~ and {{ player }}", strings.Repeat("x", 1<<20+1)} {
		if err := validateAITranslationResult(aiTaskI18nTranslation, raw, map[string]any{"items": []any{map[string]any{"key": "name", "text": damaged}}}); err == nil {
			t.Error("accepted altered or oversized translation")
		}
	}
	if _, err := buildTranslationPrompt(aiTaskI18nTranslation, "", append(raw, []byte(strings.Repeat(" ", maxAITranslationPromptBytes))...)); err == nil {
		t.Error("accepted oversized raw payload")
	}
}

func TestProviderSlotsAndApplicableModelPricesIntegration(t *testing.T) {
	db := oct02AITestPool(t)
	first, second := NewAIWorker(db, nil, ""), NewAIWorker(db, nil, "")
	p := preparedAITask{taskType: aiTaskContentTranslation, provider: aiProviderConfig{Code: "first"}, model: aiModelConfig{Model: "model", InputPricePerMillion: 1}, reservationTokens: 10, timeout: time.Minute}
	p.quotas = []aiQuotaConfig{{Scope: "provider", Subject: "first", Period: "day", CostLimitCNY: 1}}
	if _, _, err := first.reserveProviderRequestBudget(t.Context(), p); err == nil {
		t.Fatal("accepted missing output price")
	}
	p.quotas[0].Subject = "other"
	id, budget, err := first.reserveProviderRequestBudget(t.Context(), p)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = second.reserveProviderRequestBudget(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	if _, _, err = first.reserveProviderRequestBudget(t.Context(), p); !errors.Is(err, errAIConcurrencyBusy) {
		t.Fatalf("third same-type reservation: %v", err)
	}
	other := p
	other.taskType = aiTaskI18nTranslation
	if _, _, err = second.reserveProviderRequestBudget(t.Context(), other); err != nil {
		t.Fatal(err)
	}
	if err = first.settleProviderRequestBudget(t.Context(), id, budget, aiTaskUsage{}); err != nil {
		t.Fatal(err)
	}
	if _, _, err = second.reserveProviderRequestBudget(t.Context(), p); err != nil {
		t.Fatalf("slot not returned: %v", err)
	}
}

func TestPublicContentGETDoesNotReserveTranslationIntegration(t *testing.T) {
	f := newTEST013Fixture(t)
	var calls atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }))
	defer provider.Close()
	cfg := defaultAIConfig()
	cfg.Providers[0].Enabled = true
	cfg.Providers[0].BaseURL = provider.URL
	cfg.Providers[0].APIKey = "fixture"
	cfg.Models[0].Enabled = true
	s := &Server{}
	s.cfg.SettingsEncryptionKey = "test013-only-settings-key-at-least-32-characters"
	sealed, err := s.sealSystemSetting(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.db.Exec(f.ctx, `insert into system_settings(key,value) values('ai.config',$1) on conflict(key) do update set value=excluded.value`, sealed); err != nil {
		t.Fatal(err)
	}
	if _, err = f.db.Exec(f.ctx, `insert into content_localizations(subject_type,subject_id,locale,name,summary,content_markdown,provenance,review_status)
		values('mod',$1,'zh-CN','公开模组','','','human','approved') on conflict(subject_type,subject_id,locale) do nothing`, f.modID); err != nil {
		t.Fatal(err)
	}
	count := func() [3]int64 {
		var v [3]int64
		if err := f.db.QueryRow(f.ctx, `select (select count(*) from ai_tasks),(select count(*) from nats_outbox where aggregate_type='ai_task'),(select count(*) from ai_task_logs where event=$1)`, aiRequestBudgetEvent).Scan(&v[0], &v[1], &v[2]); err != nil {
			t.Fatal(err)
		}
		return v
	}
	before := count()
	var group sync.WaitGroup
	for _, locale := range []string{"fr-FR", "de-DE", "ja-JP", "fr-FR", "zh-CN"} {
		group.Add(1)
		go func() {
			defer group.Done()
			r, err := http.NewRequestWithContext(f.ctx, http.MethodGet, f.origin.URL+"/api/v1/content/"+f.modCode+"?locale="+locale, nil)
			if err != nil {
				t.Error(err)
				return
			}
			resp, err := f.origin.Client().Do(r)
			if err != nil {
				t.Error(err)
				return
			}
			defer resp.Body.Close()
			var reply struct{ Data contentResolutionResponse }
			if err = json.NewDecoder(resp.Body).Decode(&reply); err != nil || resp.StatusCode != 200 || reply.Data.ResolvedLocale == "" || resp.Header.Get("Content-Language") != reply.Data.ResolvedLocale || reply.Data.Translation.Automatic {
				t.Errorf("GET %s: %d, language %q, state %+v, %v", locale, resp.StatusCode, resp.Header.Get("Content-Language"), reply.Data.Translation, err)
			}
		}()
	}
	group.Wait()
	if after := count(); after != before || calls.Load() != 0 {
		t.Fatalf("GET side effects %v -> %v; provider calls %d", before, after, calls.Load())
	}
}

func TestCatalogTranslationAdmissionAndReviewRevalidateOriginalTaskIntegration(t *testing.T) {
	f := newTEST013Fixture(t)
	ctx, actor := f.ctx, f.userIDs[f.editor]
	grantTEST044Permissions(t, ctx, f.db, actor, "content.translate", "user.ai.daily_token_limit.100000")
	if _, err := f.db.Exec(ctx, `update system_settings set value=jsonb_set(value,'{aiTranslation}','true') where key=$1`, reviewConfigSettingKey); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.Exec(ctx, `insert into content_localizations(subject_type,subject_id,locale,name,summary,content_markdown,provenance,review_status)
		values('mod',$1,'en-US','Source','Summary','Body','human','approved') on conflict(subject_type,subject_id,locale) do update set name=excluded.name,summary=excluded.summary,content_markdown=excluded.content_markdown`, f.modID); err != nil {
		t.Fatal(err)
	}
	worker := NewAIWorker(f.db, nil, "")
	for _, tc := range []struct {
		locale, change string
		want           int
	}{{"fr-FR", "", 200}, {"es-ES", "publish failure", 200}, {"pt-BR", "deleted target", 409}, {"de-DE", "human target", 409}, {"ja-JP", "source", 409}, {"ru-RU", "withdrawn", 409}} {
		t.Run(tc.locale, func(t *testing.T) {
			var revision int64
			if err := f.db.QueryRow(ctx, "select revision_no from content_localizations where subject_type='mod' and subject_id=$1 and locale='en-US'", f.modID).Scan(&revision); err != nil {
				t.Fatal(err)
			}
			input := map[string]any{"internalEntityId": f.modID, "publicId": f.modCode, "entityType": "mod", "sourceLocale": "en-US", "sourceRevisionNo": revision, "targetLocale": tc.locale,
				"items": []map[string]string{{"key": "name", "text": "Source"}, {"key": "summary", "text": "Summary"}, {"key": "contentMarkdown", "text": "Body"}}}
			if tc.change == "deleted target" {
				var published string
				if err := f.db.QueryRow(ctx, `with original as (select published_revision_id from content_localizations where subject_type='mod' and subject_id=$1 and locale='fr-FR')
					insert into content_localizations(subject_type,subject_id,locale,name,provenance,review_status,published_revision_id)
					select 'mod',$1,$2,'Previous AI','ai','approved',published_revision_id from original
					returning (select public_id from content_revisions where id=content_localizations.published_revision_id)`, f.modID, tc.locale).Scan(&published); err != nil {
					t.Fatal(err)
				}
				input["targetRevisionId"] = published
			}
			payload, err := json.Marshal(input)
			if err != nil {
				t.Fatal(err)
			}
			task := preparedAITask{taskType: aiTaskContentTranslation, rawPayload: payload}
			admit := func() error {
				return pgx.BeginFunc(ctx, f.db, func(tx pgx.Tx) error {
					return verifyClaimedTranslationSourceTx(ctx, tx, security.Claims{Subject: actor}, task)
				})
			}
			if err = admit(); err != nil {
				t.Fatalf("clean source rejected before supplier: %v", err)
			}
			var id int64
			uid := "catalog-review-" + tc.locale
			if err = f.db.QueryRow(ctx, `insert into ai_tasks(task_uid,task_type,created_by,status,payload,quota_reserved_tokens) values($1,$2,$3,'completed',$4,1) returning id`, uid, aiTaskContentTranslation, actor, payload).Scan(&id); err != nil {
				t.Fatal(err)
			}
			result := map[string]any{"items": []any{map[string]any{"key": "name", "text": "Result"}}}
			if err = worker.persistCatalogContentTranslation(ctx, id, actor, payload, result); err != nil {
				t.Fatal(err)
			}
			var revID string
			if err = f.db.QueryRow(ctx, `select r.public_id from change_requests cr join content_revisions r on r.id=cr.proposed_revision_id where cr.metadata->>'aiTaskId'=$1 and cr.status='pending'`, uid).Scan(&revID); err != nil {
				t.Fatal(err)
			}
			switch tc.change {
			case "deleted target":
				_, err = f.db.Exec(ctx, `delete from content_localizations where subject_type='mod' and subject_id=$1 and locale=$2`, f.modID, tc.locale)
			case "publish failure":
				if _, err = f.db.Exec(ctx, `create function pr4_publication_fault() returns trigger language plpgsql as $$ begin raise exception 'test publication rollback'; end $$;
					create trigger pr4_publication_fault before insert or update on content_localizations for each row execute function pr4_publication_fault()`); err != nil {
					t.Fatal(err)
				}
				f.require(t, f.reviewer, http.MethodPatch, "/api/v1/content-revisions/"+revID, map[string]string{"status": "approved"}, 500)
				var pending bool
				if err = f.db.QueryRow(ctx, "select status='pending' from change_requests where metadata->>'aiTaskId'=$1", uid).Scan(&pending); err != nil || !pending {
					t.Fatalf("review escaped rollback: %v %v", pending, err)
				}
				_, err = f.db.Exec(ctx, "drop trigger pr4_publication_fault on content_localizations")
			case "human target":
				_, err = f.db.Exec(ctx, `insert into content_localizations(subject_type,subject_id,locale,name,provenance,review_status) values('mod',$1,$2,'Human','human','approved')`, f.modID, tc.locale)
			case "source":
				_, err = f.db.Exec(ctx, `update content_localizations set revision_no=revision_no+1 where subject_type='mod' and subject_id=$1 and locale='en-US'`, f.modID)
			case "withdrawn":
				_, err = f.db.Exec(ctx, `update mods set review_status='pending' where id=$1`, f.modID)
			}
			if err != nil {
				t.Fatal(err)
			}
			if tc.want == 409 && !errors.Is(admit(), errAIExecutionPolicy) {
				t.Fatal("supplier admission accepted stale data")
			}
			f.require(t, f.reviewer, http.MethodPatch, "/api/v1/content-revisions/"+revID, map[string]string{"status": "approved"}, tc.want)
			var state string
			if err = f.db.QueryRow(ctx, "select status from change_requests where metadata->>'aiTaskId'=$1", uid).Scan(&state); err != nil {
				t.Fatal(err)
			}
			if tc.want == 200 && state != "approved" || tc.want == 409 && state != "conflicted" {
				t.Fatalf("review status %s", state)
			}
		})
	}
}

func TestPublicModAuthorWithSnapshotOnlyRoleIntegration(t *testing.T) {
	f := newTEST013Fixture(t)
	var creatorID int64
	if err := f.db.QueryRow(f.ctx, `insert into creators(kind,name,normalized_name,review_status) values('author','Role Snapshot','role snapshot','approved') returning id`).Scan(&creatorID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.Exec(f.ctx, `insert into content_creator_bindings(subject_type,subject_id,creator_id,role_id,role_snapshot,status) values('mod',$1,$2,null,'历史作者','approved')`, f.modID, creatorID); err != nil {
		t.Fatal(err)
	}
	reply := decodeTEST022Data[modResponse](t, f.require(t, "", "GET", "/api/v1/mods/test013-mod", nil, 200))
	for _, author := range reply.Authors {
		if author.Name == "Role Snapshot" && author.Role == "历史作者" && author.RoleID == nil {
			return
		}
	}
	t.Fatalf("missing nullable role in %+v", reply.Authors)
}

func TestProviderBaseURLAndLoopbackHostRestriction(t *testing.T) {
	for _, bad := range []string{"file:///tmp/fixture", "http:///missing", "https://name:pass@example.invalid", "https://example.invalid/?token=secret", "https://example.invalid/#fragment"} {
		if _, err := newProviderHTTPClient(time.Second, bad); err == nil {
			t.Errorf("accepted invalid base URL %s", bad)
		}
	}
	client, err := newProviderHTTPClient(time.Second, "http://127.0.0.1:1234")
	if err != nil {
		t.Fatal(err)
	}
	tr := client.Transport.(*http.Transport)
	_, err = tr.DialContext(context.Background(), "tcp", "localhost:1234")
	if err == nil || !strings.Contains(err.Error(), "private") {
		t.Fatalf("loopback exception leaked to another host: %v", err)
	}
}

func TestPluralProjectFileTypes(t *testing.T) {
	for alias, want := range map[string]string{"mods": "mod", "maps": "map", "modpacks": "modpack", "datapacks": "datapack", "plugins": "plugin", "addons": "addon", "resource-packs": "resource_pack", "shaders": "shader_pack"} {
		if got := normalizeProjectFileType(alias); got != want {
			t.Errorf("%s -> %s, want %s", alias, got, want)
		}
	}
}
