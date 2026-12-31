package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"mcmods-cn-backend/internal/domain"
	"mcmods-cn-backend/internal/security"
)

func TestF04BindingAndProviderUsage(t *testing.T) {
	b := aiTaskModelConfig{ModelKey: "provider/a", Prompt: "A", TimeoutSeconds: 60}
	payload := map[string]any{}
	freezeAIBinding(payload, b)
	data := catalogJSON(payload)
	if !matchesQueuedBinding(data, b, b.ModelKey) {
		t.Fatal("unchanged binding rejected")
	}
	for _, changed := range []aiTaskModelConfig{{ModelKey: "provider/b", Prompt: "B", TimeoutSeconds: 90}, {ModelKey: b.ModelKey, Prompt: "B", TimeoutSeconds: 60}, {ModelKey: b.ModelKey, Prompt: "A", TimeoutSeconds: 90}} {
		if matchesQueuedBinding(data, changed, b.ModelKey) {
			t.Fatalf("mixed request %+v", changed)
		}
	}
	for _, spec := range []struct {
		in, out string
		settle  bool
	}{{"17", "", false}, {"", "3", false}, {"", "", false}, {"17", "0", true}, {"0", "0", true}, {"17", "3", true}, {"-1", "2", false}} {
		var a aiCompletionResponse
		var b anthropicCompletionResponse
		body := func(in, out string) []byte {
			u := map[string]json.Number{}
			if spec.in != "" {
				u[in] = json.Number(spec.in)
			}
			if spec.out != "" {
				u[out] = json.Number(spec.out)
			}
			return catalogJSON(map[string]any{"usage": u})
		}
		if json.Unmarshal(body("prompt_tokens", "completion_tokens"), &a) != nil || json.Unmarshal(body("input_tokens", "output_tokens"), &b) != nil {
			t.Fatal(spec)
		}
		for _, v := range []aiTaskUsage{reportedAIUsage(a.Usage.PromptTokens, a.Usage.CompletionTokens), reportedAIUsage(b.Usage.InputTokens, b.Usage.OutputTokens)} {
			if v.complete() != spec.settle {
				t.Fatalf("usage %+v: %+v", spec, v)
			}
		}
	}
}

func TestF04SlowAIRequestsRespectDeadline(t *testing.T) {
	now := time.Unix(100, 0)
	b := providerBreakers{now: func() time.Time { return now }, origins: map[string]*providerCircuit{}}
	for i := 0; i < 7; i++ {
		finish, err := b.beginAI("same")
		if err != nil {
			t.Fatalf("attempt %d: %v", i, err)
		}
		now = now.Add(16 * time.Second)
		finish(i >= 4, false)
	}
	if _, err := b.beginAI("same"); !errors.Is(err, errProviderCoolingDown) {
		t.Fatal("transport failures did not trip circuit")
	}
}

func TestF04ExactDefinitionAndReview(t *testing.T) {
	raw := `{"nested":[9007199254740993,1.2345678901234567890123,1.23e5]}`
	var edit catalogRecipeEdit
	if err := decodeJSON(httptest.NewRequest("PUT", "/", strings.NewReader(`{"definition":`+raw+"}")), &edit); err != nil {
		t.Fatal(err)
	}
	var stored map[string]any
	if err := decodeExactJSON([]byte(strings.Replace(raw, "1.23e5", "123000.0", 1)), &stored); err != nil {
		t.Fatal(err)
	}
	for _, echo := range []map[string]any{nil, edit.Definition} {
		kept, err := reconcileCatalogRecipeDefinition(echo, stored, true)
		if err != nil || !exactJSONEqual(kept, stored) {
			t.Fatal(err, kept)
		}
		var snap catalogEditorSnapshot
		if err = decodeExactJSON(catalogJSON(catalogEditorSnapshot{Recipe: &catalogRecipeEdit{Definition: kept}}), &snap); err != nil || !exactJSONEqual(snap.Recipe.Definition, edit.Definition) {
			t.Fatal(err, snap)
		}
	}
	var changed map[string]any
	if err := decodeExactJSON([]byte(strings.Replace(raw, "993", "992", 1)), &changed); err != nil {
		t.Fatal(err)
	}
	if _, err := reconcileCatalogRecipeDefinition(changed, stored, true); !errors.Is(err, errCatalogEditorConflict) {
		t.Fatal(err)
	}
	if len(boundedContentChanges(stored, changed)) != 1 || len(boundedContentChanges(stored, edit.Definition)) != 0 {
		t.Fatal("inexact review diff")
	}
}

func TestF04BlueprintStructuresAndLegacy(t *testing.T) {
	root := map[string]any{"size": []int32{2, 1, 1}, "palette": []any{map[string]any{"Name": "minecraft:stone"}}}
	for _, bad := range []any{nil, "bad", []any{1}, []any{map[string]any{}}} {
		if _, err := decodeVanillaStructure(root); err == nil {
			t.Fatal("accepted bad blocks")
		}
		root["blocks"] = bad
	}
	root["blocks"] = []any{}
	root["entities"] = []any{}
	if _, err := decodeVanillaStructure(root); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []any{"bad", nil, []any{1}, []any{map[string]any{}}, []any{map[string]any{"pos": []any{1}, "nbt": map[string]any{"id": "x"}}}} {
		root["entities"] = bad
		if _, err := decodeVanillaStructure(root); err == nil {
			t.Fatal("malformed entity disappeared")
		}
	}
	root["entities"] = []any{map[string]any{"pos": []any{0.5, 0.0, 0.0}, "blockPos": []int32{0, 0, 0}, "nbt": map[string]any{"id": "minecraft:pig"}}}
	if doc, err := decodeVanillaStructure(root); err != nil || len(doc.Entities) != 1 {
		t.Fatal(err)
	}
	doc := blueprintDocument{Size: [3]int{2, 1, 1}}
	for i := range 2 {
		doc.Blocks = append(doc.Blocks, blueprintBlock{Position: [3]int{i, 0, 0}, State: blueprintBlockState{ID: "legacy:1", Properties: map[string]string{"data": fmt.Sprint(i)}}})
	}
	for _, format := range []string{"nbt", "schem", "litematic"} {
		if _, _, err := encodeBlueprint(doc, format); !errors.Is(err, errBlueprintEntityDataWouldBeLost) {
			t.Fatal(format, err)
		}
	}
	if b, _, err := encodeBlueprint(doc, "json"); err != nil || !strings.Contains(string(b), "legacy:1") {
		t.Fatal(err)
	}
}

func TestF04FiltersAndPageBudgets(t *testing.T) {
	for _, kind := range []string{"mod", "modpack"} {
		for _, feature := range []string{"gallery", "downloads", "reviewed", "tutorials", "items", "claimed", "serverSupport", "modpackAllowed", "severeIssues", "unknown"} {
			valid := feature == "gallery" || feature == "downloads" || feature == "reviewed"
			w := httptest.NewRecorder()
			page := parseProjectCatalogPage(w, httptest.NewRequest("GET", "/?feature="+feature, nil), kind)
			if (page != nil) != valid || valid != strings.Contains(projectFeatureSQL(kind), "'"+feature+"'") || !valid && w.Code != 400 {
				t.Fatal(kind, feature, w.Code)
			}
		}
	}
	var terms []string
	for i := range 32 {
		terms = append(terms, fmt.Sprintf("m%d", i))
	}
	value := strings.Join(terms, ",")
	if ids, ok := parseCatalogModFilters(value + ", M1 "); !ok || len(ids) != 32 {
		t.Fatal(ids)
	}
	for _, raw := range []string{value + ",missing", value + ",   ", value + ",x:y"} {
		w := httptest.NewRecorder()
		if parseProjectCatalogPage(w, httptest.NewRequest("GET", "/?mods="+url.QueryEscape(raw), nil), "modpack") != nil || w.Code != 400 {
			t.Fatal(raw)
		}
	}
	if len(strings.Repeat(`"abcdefghi",`, maxEditableTagMembers)) >= int(maxJSONRequestBodyBytes) {
		t.Fatal("tag envelope exceeds request limit")
	}
	if err := normalizeCatalogTagEdit(&catalogTagEdit{Registry: "minecraft:item", CanonicalID: "x:y", MemberResourcePublicIDs: make([]string, maxEditableTagMembers+1)}); err == nil {
		t.Fatal("accepted uneditable tag")
	}
	w := httptest.NewRecorder()
	if writeLimitedPage(w, strings.Repeat("x", 512), 256) || w.Code != 422 || w.Body.Len() > 256 {
		t.Fatal(w.Body)
	}
	recipe := map[string]any{"entityId": "one", "layout": map[string]any{"slots": []any{1}}}
	out, in := []any{recipe}, []any{recipe}
	dedupeExportLayouts(out, in)
	if in[0].(map[string]any)["layoutRef"] != "one" || in[0].(map[string]any)["layout"] != nil || recipe["layout"] == nil {
		t.Fatal(in, out)
	}
}

func TestF04StorageFailureMapping(t *testing.T) {
	for _, spec := range []struct {
		err    error
		base   bool
		status int
	}{{pgx.ErrNoRows, true, 409}, {context.DeadlineExceeded, true, 503}, {errors.New("private connection string"), false, 503}, {&pgconn.PgError{Code: "23505", ConstraintName: "modpacks_slug_key"}, false, 409}, {&pgconn.PgError{Code: "23505", ConstraintName: "unrelated"}, false, 503}} {
		w := httptest.NewRecorder()
		writeModpackStorageFailure(w, spec.err, spec.base)
		if w.Code != spec.status || strings.Contains(w.Body.String(), "private") {
			t.Fatal(spec, w.Body)
		}
	}
	if !uniqueConstraint(fmt.Errorf("wrapped: %w", &pgconn.PgError{Code: "23505", ConstraintName: "simple_projects_project_type_slug_key"}), "simple_projects_project_type_slug_key") {
		t.Fatal("missed slug conflict")
	}
	for _, err := range []error{pgx.ErrNoRows, context.DeadlineExceeded, errors.New("private scan error")} {
		w := httptest.NewRecorder()
		writeResourceReadFailure(w, err)
		if (w.Code == 404) != (err == pgx.ErrNoRows) || strings.Contains(w.Body.String(), "private") {
			t.Fatal(err, w.Code)
		}
	}
	for err, want := range map[error]int{errMinecraftVersionSyncInProgress: 409, errMinecraftDiscovery: 502, errMinecraftVersionConfigUnavailable: 503, errors.New("private database address"): 503} {
		if got, code, message := minecraftSyncFailure(err); got != want || code == "" || strings.Contains(message, "private") {
			t.Fatal(got, code, message)
		}
	}
	if metadataTerminalResult(1, nil) != nil || !errors.Is(metadataTerminalResult(0, nil), errMetadataAttemptLost) || !errors.Is(metadataTerminalResult(0, context.Canceled), context.Canceled) {
		t.Fatal("terminal transition classification")
	}
}

func TestF04IndexedRulesMatchOriginal(t *testing.T) {
	codes := []string{"admin.*", "*", "user.*", "user.ai.*", "user.ai.limit", "user.ai.limit.5", "user.ai.limit.100", "user.ai.limit.*", "user.ai.limit.-1", "guest.visit"}
	var rules []security.PermissionRule
	for i := 0; i < 60; i++ {
		r := security.PermissionRule{Code: codes[i%len(codes)], Allow: i%3 != 0, Source: fmt.Sprint(i)}
		if i%4 == 0 {
			r.Priority = 3
		}
		rules = append(rules, r)
		idx := indexComparisonRules(rules)
		for _, code := range codes {
			if got, want := idx.match(code), selectedPermissionRule(rules, code); !reflect.DeepEqual(got, want) {
				t.Fatal(code, got, want)
			}
		}
		if idx.numeric("user.ai.limit") != permissionRulesNumericValue(rules, "user.ai.limit") {
			t.Fatal("numeric drift")
		}
	}
	templates := []domain.Permission{{Code: "user.<num>.<num>", Name: "broad"}, {Code: "user.x.<num>", Name: "specific"}, {Code: "user.<num>.1", Name: "tie"}}
	rows := []permissionComparisonRow{{Code: "user.x.1"}, {Code: "user.z.2"}}
	decoratePermissionComparisonRows(rows, templates)
	for _, row := range rows {
		if row.Name != matchPermissionTemplate(row.Code, templates).Name {
			t.Fatal(row)
		}
	}
}
func BenchmarkF04ComparisonIndex(b *testing.B) {
	for _, n := range []int{100, 1000, 10000} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			rules := make([]security.PermissionRule, n)
			for i := range rules {
				rules[i].Code = fmt.Sprintf("user.test.%d", i)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				idx := indexComparisonRules(rules)
				for _, rule := range rules {
					if idx.match(rule.Code) == nil {
						b.Fatal(rule)
					}
				}
			}
		})
	}
}

func TestF04GitHubPaginationAndReceipts(t *testing.T) {
	p := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page") == "2" {
			fmt.Fprint(w, `[{"id":101,"draft":false,"tag_name":"v2","published_at":"2026-01-01T00:00:00Z","assets":[{"id":10,"name":"only.jar"}]}]`)
			return
		}
		page := make([]map[string]any, 100)
		for i := range page {
			page[i] = map[string]any{"draft": true, "id": i + 1}
		}
		_ = json.NewEncoder(w).Encode(page)
	}))
	defer p.Close()
	cfg := defaultModImportConfig()
	cfg.GitHub.BaseURL = p.URL
	worker := &ProjectAutomationWorker{}
	for _, kind := range []string{"changelog", "site_downloads"} {
		job := projectAutomationJob{Kind: kind, ExternalID: "owner/repo", SourceType: "github", Next: &automationCheckpoint{}}
		for i := 0; i < 2; i++ {
			var n int
			var err error
			if kind == "changelog" {
				var r []projectAutomationRelease
				r, err = worker.loadReleases(t.Context(), job, cfg)
				n = len(r)
			} else {
				var files []providerProjectFile
				files, err = worker.loadProviderFiles(t.Context(), job, cfg)
				n = len(files)
			}
			if err != nil || n != i || job.Next.more() != (i == 0) {
				t.Fatalf("%s page=%d: %v %d %+v", kind, i, err, n, job.Next)
			}
			if err = json.Unmarshal(catalogJSON(job.Next), &job.Checkpoint); err != nil {
				t.Fatal(err)
			}
			job.Next = &automationCheckpoint{}
		}
	}
	a := automationCheckpoint{Receipts: map[string]string{"one": "created", "two": "updated"}}
	var b automationCheckpoint
	if err := json.Unmarshal(catalogJSON(a), &b); err != nil || releaseReceiptCounts(b.Receipts)["created"] != 1 {
		t.Fatal(b, err)
	}
}

func TestF04SharedClassesSurviveLeaderCancellation(t *testing.T) {
	ready, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			close(ready)
			<-release
		}
		fmt.Fprint(w, `{"data":[{"id":42,"slug":"mods"}]}`)
	}))
	defer provider.Close()
	cfg := defaultModImportConfig()
	cfg.CurseForge.BaseURL = provider.URL
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	first := make(chan error, 1)
	go func() { _, e := curseForgeClassID(ctx, provider.Client(), cfg, nil, "mods"); first <- e }()
	select {
	case <-ready:
	case <-time.After(3 * time.Second):
		close(release)
		t.Fatal("no lookup")
	}
	cancel()
	err := <-first
	close(release)
	if !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	id, e := curseForgeClassID(t.Context(), provider.Client(), cfg, nil, "mods")
	if e != nil || id != 42 || calls.Load() != 1 {
		t.Fatal(e, id, calls.Load())
	}
}

func TestF04WaitingSourcesRespectPressureAndUnlink(t *testing.T) {
	root := t.TempDir()
	t.Setenv("TMPDIR", root)
	t.Setenv("TMP_MAX_BYTES", "256")
	t.Setenv("TMP_MIN_FREE_BYTES", "1")
	_, release, err := reserveTemp(200)
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.CreateTemp(root, "held")
	if err != nil {
		release()
		t.Fatal(err)
	}
	a := &catalogSource{file: f, size: 199, release: release}
	a.hold("f04")
	defer a.close()
	_, release2, err := reserveTemp(200)
	if err != nil {
		t.Fatal(err)
	}
	defer release2()
	if _, err = os.Stat(f.Name()); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("did not evict")
	}
	done := make(chan struct{})
	nonempty := filepath.Join(root, "nonempty")
	if err = os.Mkdir(nonempty, 0700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(nonempty, "held")
	if err = os.WriteFile(file, nil, 0600); err != nil {
		t.Fatal(err)
	}
	removeCatalogTemp(nonempty, func() { close(done) }, 10*time.Millisecond)
	select {
	case <-done:
		t.Fatal("released before unlink")
	default:
	}
	if err = os.Remove(file); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("unlink was not retried")
	}
}

func TestF04SeedOrderingCooldownAndActivity(t *testing.T) {
	request, err := parseSeedCrawlerCandidatePageRequest(url.Values{"order": {"id"}})
	if err != nil {
		t.Fatal(err)
	}
	cursor := encodeSeedCrawlerCandidatePageCursor(seedCrawlerCandidatePageCursor{Version: seedCrawlerCursorVersion, Scope: request.Scope, ID: 51, Downloads: 7})
	if _, err = parseSeedCrawlerCandidatePageRequest(url.Values{"cursor": {cursor}}); err == nil {
		t.Fatal("ranking accepted stable cursor")
	}
	request, err = parseSeedCrawlerCandidatePageRequest(url.Values{"order": {"id"}, "cursor": {cursor}})
	sql, _ := seedCrawlerCandidatePageSQL(request)
	if err != nil || !strings.Contains(sql, "candidate.id<$") || strings.Contains(sql, "order by candidate.downloads") {
		t.Fatal(sql, err)
	}
	now := time.Now()
	def := seedFailureResult(&providerHTTPStatusError{statusCode: 429, message: "upstream cooldown", retryAfter: time.Hour})
	if def.Failure != "local_cooldown" || def.NextRetryAt.Before(now.Add(time.Hour)) {
		t.Fatal(def)
	}
	start, old := now.Add(-7*24*time.Hour), now.Add(-8*24*time.Hour)
	if activityTimeInRange(&now, &start, now) == nil || activityTimeInRange(&start, &start, now) == nil || activityTimeInRange(&old, &start, now) != nil || activityTimeInRange(&old, nil, now) == nil {
		t.Fatal("boundary")
	}
	anchor := userPageCursor{At: now, ID: 3}.encode("blocks:3:2")
	if _, err := parseUserCursor(anchor, "blocks:5:2"); err == nil {
		t.Fatal("cross-user block cursor")
	}
}
func TestF04StreamHEADNoAdmission(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /events", (&Server{}).realtimeEvents)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest("HEAD", "/events", nil))
	if w.Code != 200 || w.Header().Get("Content-Type") != "text/event-stream; charset=utf-8" || w.Body.Len() != 0 {
		t.Fatal(w)
	}
}

func TestF04SettingsRaceCannotDefaultStoredValue(t *testing.T) {
	for _, directErr := range []error{nil, pgx.ErrNoRows, context.DeadlineExceeded} {
		var fills int
		raw, err := readVersionedSetting(func() ([]byte, error) { fills++; return nil, pgx.ErrNoRows }, func() ([]byte, error) { return []byte(`{"signatureMaxBytes":1024}`), directErr })
		c := defaultProfileConfig()
		err = decodeOptionalSetting(raw, err, profileConfigSettingKey, &c)
		if fills != 2 || directErr == nil && c.SignatureMaxBytes != 1024 || errors.Is(directErr, pgx.ErrNoRows) && c != defaultProfileConfig() || errors.Is(directErr, context.DeadlineExceeded) && !errors.Is(err, directErr) {
			t.Fatal(fills, c, err)
		}
	}
}

func TestF04CookieMutationOriginAndHeadActivity(t *testing.T) {
	header := http.Header{}
	SetCORSHeaders(header, "https://owned.example", "https://owned.example")
	if !strings.Contains(header.Get("Access-Control-Expose-Headers"), "X-Recipe-Layout-Version") || !strings.Contains(header.Get("Access-Control-Allow-Methods"), "HEAD") {
		t.Fatal(header)
	}
	s := &Server{}
	h := s.cookieRequestOrigin(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) }))
	for _, origins := range [][]string{nil, {"null"}, {"https://owned.example", "https://owned.example"}, {"https://different.example"}, {"https://owned.example"}} {
		if origins != nil {
			s.cfg.FrontendOrigin = "https://owned.example"
		}
		r := httptest.NewRequest("PATCH", "/settings", nil)
		r.AddCookie(&http.Cookie{Name: authSessionCookieName, Value: "fixture"})
		for _, o := range origins {
			r.Header.Add("Origin", o)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		allowed := len(origins) == 1 && origins[0] == "https://owned.example"
		if (w.Code == 204) != allowed {
			t.Fatal(origins, w.Code)
		}
	}
	r := httptest.NewRequest("HEAD", "/api/v1/tags/abcdefghi", nil)
	if !isHTTPRead(r) {
		t.Fatal("HEAD is not a read")
	}
	if _, ok := requestActivityEvent(r, &requestActivity{userID: 3, actionID: 1, objectTypeID: 1}); ok {
		t.Fatal("HEAD charged activity")
	}
}
