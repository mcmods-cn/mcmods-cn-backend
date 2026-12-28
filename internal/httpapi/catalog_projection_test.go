package httpapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"mcmods-cn-backend/internal/activity"
	"mcmods-cn-backend/internal/config"
	"mcmods-cn-backend/internal/searchindex"
)

func TestCatalogRecipeCanonicalInputs(t *testing.T) {
	if catalogActivityObjectType("skin") != activity.ObjectSkin || catalogActivityObjectType("recipe_template") != catalogActivityObjectType("recipe") {
		t.Fatal("activity kind")
	}
	other := projectEditorApplicationPageScope("pending", 20)
	forged := encodeServerReviewPageCursor(serverReviewPageCursor{Version: serverReviewCursorVersion, Scope: other, CreatedAt: time.Now().UTC(), ID: 1})
	if _, err := decodeServerReviewPageCursor(forged, serverReviewPageScope("pending", 20)); err == nil {
		t.Fatal("cross-queue cursor")
	}
	for kind, family := range catalogRegistryFamilies {
		if resourceKindForRegistry(family) != kind {
			t.Fatal(kind, family)
		}
	}
	slot := catalogTemplateSlotEdit{SlotKey: "slot", Role: "output", Rect: catalogSlotRect{Width: 16, Height: 16}}
	template := catalogRecipeTemplateEdit{TemplateKey: "key", Slots: []catalogTemplateSlotEdit{slot, slot}}
	template.Canvas.Width, template.Canvas.Height = 16, 16
	template.Slots[1].SlotKey = " SLOT "
	template.Slots[1].Ordinal = 1000000
	if err := validateCatalogTemplate(&template); !errors.Is(err, errCatalogEditorInvalid) {
		t.Fatal(err)
	}
	edit := catalogRecipeEdit{TemplatePublicID: "template", Bindings: map[string]catalogRecipeBindingEdit{" SLOT ": {Candidates: []catalogRecipeCandidateEdit{{ResourcePublicID: "  abcdefghj ", Amount: 1}, {RawResourceID: " a:b ", KindCode: " minecraft.item ", Amount: 2}}}}}
	if err := validateCatalogRecipeBindings(&edit, map[string]string{"slot": "output"}); err != nil {
		t.Fatal(err)
	}
	c := edit.Bindings["slot"].Candidates
	if c[0].ResourcePublicID != "abcdefghj" || c[1].RawResourceID != "a:b" || c[1].KindCode != "minecraft.item" {
		t.Fatal(c)
	}
	hash := recipeSemanticFingerprint(&edit)
	edit.Reason = "different"
	edit.DefaultLocale = "zh-CN"
	edit.SourceVersionPublicID = "other"
	if recipeSemanticFingerprint(&edit) != hash {
		t.Fatal("submission metadata changed semantic identity")
	}
	c[1].Amount++
	if recipeSemanticFingerprint(&edit) == hash {
		t.Fatal("amount did not change semantic identity")
	}
	for _, kind := range []string{"mod", "modpack"} {
		w := httptest.NewRecorder()
		if got := parseProjectCatalogPage(w, httptest.NewRequest("GET", "/?q=wave&sort=relevance&order=asc&version=1.21", nil), kind); got != nil || w.Code != 400 {
			t.Fatal(kind, got, w.Code)
		}
	}
	w := httptest.NewRecorder()
	(&Server{}).catalogResources(w, httptest.NewRequest("GET", "/?status=pending", nil))
	if w.Code != 400 {
		t.Fatal(w.Code)
	}
	if values, ok := parseCatalogList("a,b,a", 2); !ok || len(values) != 2 {
		t.Fatal(values, ok)
	}
}

func TestW13CatalogPagesAndLiveIndex(t *testing.T) {
	ctx := t.Context()
	db := newTEST018IsolatedDatabase(t, ctx)
	s := &Server{db: db}
	exec := func(sql string) {
		t.Helper()
		if _, err := db.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	exec(`insert into catalog_entities(id,identity_key,entity_type,status) select n,'w13:'||n,'resource','active' from generate_series(1000,1399)n;
 insert into game_resources(entity_id,kind_code,canonical_id,namespace,resource_path,resolved)
 select n,'minecraft.item','wave:item'||n,'wave','item'||n,true from generate_series(1000,1399)n;
 insert into game_resource_aliases(kind_code,alias_id,resource_id)values('minecraft.item','wave:rare',1003);
 insert into content_localizations(subject_type,subject_id,catalog_entity_id,locale,name,review_status)values('resource',1003,1003,'zh-CN','稀有rare','approved');
 insert into catalog_entities(id,identity_key,entity_type,status)values(900,'w13:tag','tag','active');
 insert into catalog_tags(entity_id,registry,canonical_id)values(900,'minecraft:item','wave:all');
 insert into catalog_tag_members(tag_id,resource_id,ordinal)select 900,n,n-1000 from generate_series(1000,1011)n;
 insert into mods(id,project_code,slug,primary_name,review_status)values(51,'wavecheck','wave-check','Actual name','approved');
 insert into mod_content_versions(id,mod_id,label)select n,51,'v'||n from generate_series(100,160)n;
 insert into mod_resource_bindings(resource_id,mod_id)values(1002,51);
 update catalog_entities set status='archived',archived_at=now() where id=1000;
 update catalog_entities set status='placeholder' where id=1001`)
	preview, err := s.catalogTagPreviewRows(ctx, []int64{900}, nil, "zh-CN", "en-US")
	if err != nil || len(preview[900]) != 8 || !bytes.Contains(catalogJSON(preview), []byte("item1009")) || bytes.Contains(catalogJSON(preview), []byte("item1000")) {
		t.Fatal(preview, err)
	}
	first, err := s.tagMembersPage(ctx, 900, "en-US", "zh-CN", true, catalogKeyCursor{Scope: "unused"}, 3)
	if err != nil || len(first.items) != 3 || first.count != 10 || first.next == "" {
		t.Fatal(first, err)
	}
	if first.items[0]["versionCount"] != 61 || len(first.items[0]["versions"].([]map[string]any)) != 1 {
		t.Fatal(first.items[0])
	}
	var tid string
	if err = db.QueryRow(ctx, "select public_id from catalog_entities where id=900").Scan(&tid); err != nil {
		t.Fatal(err)
	}
	get := func(path string, fn http.HandlerFunc) []byte {
		t.Helper()
		r := httptest.NewRequest("GET", path, nil)
		r.SetPathValue("publicId", tid)
		w := httptest.NewRecorder()
		fn(w, r)
		if w.Code != 200 {
			t.Fatal(path, w.Code, w.Body.String())
		}
		return w.Body.Bytes()
	}
	var edit struct{ Data catalogTagEdit }
	if err = json.Unmarshal(get("/tags/"+tid+"/edit", s.catalogTagEditMembers), &edit); err != nil || len(edit.Data.MemberResourcePublicIDs) != 10 || edit.Data.MembersBaseline != tagMembersBaseline(tid, edit.Data.MemberResourcePublicIDs) {
		t.Fatal(edit, err)
	}
	edit.Data.MemberResourcePublicIDs = edit.Data.MemberResourcePublicIDs[:3]
	for _, baseline := range []string{"", tagMembersBaseline(tid, edit.Data.MemberResourcePublicIDs)} {
		edit.Data.MembersBaseline = baseline
		_, err = s.submitCatalogEditorMutation(httptest.NewRequest("PUT", "/", nil), catalogEditorSnapshot{Operation: "edit", Kind: "tag", EntityID: 900, Tag: &edit.Data}, nil)
		if !errors.Is(err, errCatalogEditorConflict) {
			t.Fatal(err)
		}
	}
	exec(`insert into mod_identifiers(mod_id,identifier,is_primary)values(51,'wave',true),(51,'wavealias',false);
 insert into mods(id,project_code,slug,primary_name,review_status)values(52,'wavechec2','second-wave','wave','approved'),(53,'wavechec3','other-wave','More wave','approved')`)
	resolver, err := loadCatalogResourceIdentityResolver(ctx, db, " WaveAlias ")
	if err != nil || len(resolver) != 1 || resolver.resolve("minecraft.item", "wavealias:item").CanonicalID != "wave:item" {
		t.Fatal(resolver, err)
	}
	var order []int
	if err = db.QueryRow(ctx, "select array(select id from mods m where id in(51,52,53) order by "+catalogRelevanceOrder("m", "project_code", "$1")+")", "wave").Scan(&order); err != nil || fmt.Sprint(order) != "[52 53 51]" {
		t.Fatal(order, err)
	}
	body := get("/tags/"+tid+"?limit=3", s.catalogTagDetail)
	var response struct {
		Data struct {
			Next string `json:"nextCursor"`
		}
	}
	if err = json.Unmarshal(body, &response); err != nil || response.Data.Next == "" {
		t.Fatal(string(body), err)
	}
	next := get("/tags/"+tid+"?limit=3&cursor="+url.QueryEscape(response.Data.Next), s.catalogTagDetail)
	if bytes.Contains(next, []byte("item1002")) || !bytes.Contains(next, []byte("item1005")) {
		t.Fatal(string(next))
	}
	for _, q := range []string{"rare", "稀有", "wave:item1003", "%", "notfound"} {
		page, err := s.catalogSearchPage(ctx, catalogSearchFilter{q: q, status: "active"}, 1, 0, true)
		want := 1
		if q == "%" || q == "notfound" {
			want = 0
		}
		if err != nil || page.Total != want || len(page.IDs) != want || want == 1 && page.IDs[0] != 1003 {
			t.Fatal(q, page, err)
		}
	}
	if b := get("/catalog/resources?q=rare&includeTotal=1", s.catalogResources); !bytes.Contains(b, []byte(`"total":1`)) {
		t.Fatal(string(b))
	}
	if b := get("/tags?q=wa&match=prefix&limit=1", s.catalogTags); !bytes.Contains(b, []byte("wave:all")) {
		t.Fatal(string(b))
	}
	var versions struct {
		Data struct {
			Items      []struct{ PublicID string }
			NextCursor string
			HasMore    bool
		}
	}
	if err := json.Unmarshal(get("/catalog/recipe-source-versions", s.catalogRecipeSourceVersions), &versions); err != nil || len(versions.Data.Items) != 50 || !versions.Data.HasMore {
		t.Fatal(versions, err)
	}
	if err := json.Unmarshal(get("/catalog/recipe-source-versions?cursor="+url.QueryEscape(versions.Data.NextCursor), s.catalogRecipeSourceVersions), &versions); err != nil || len(versions.Data.Items) != 11 || versions.Data.HasMore {
		t.Fatal(versions, err)
	}
	target := versions.Data.Items[0].PublicID
	if err := json.Unmarshal(get("/catalog/recipe-source-versions?q="+target, s.catalogRecipeSourceVersions), &versions); err != nil || len(versions.Data.Items) != 1 || versions.Data.Items[0].PublicID != target {
		t.Fatal(versions, err)
	}
	var calls atomic.Int64
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		if page < 1 {
			t.Errorf("page %d", page)
			return
		}
		var hits []any
		for i := (page - 1) * 250; i < min(page*250, 400); i++ {
			hits = append(hits, map[string]any{"document": map[string]any{"internal_id": 1000 + i}})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"found": 400, "hits": hits})
	}))
	defer backend.Close()
	s.search = searchindex.New(config.TypesenseConfig{Enabled: true, URL: backend.URL, APIKey: "private-test", Timeout: time.Second, CollectionPrefix: "w13"})
	s.search.SetReady(true)
	search := func(offset int, exact bool) indexedSearchPage {
		return s.searchResourcePage(ctx, "wave", "minecraft.item", "wave", 2, offset, exact)
	}
	if p := search(0, false); !p.Used || !p.HasMore || fmt.Sprint(p.IDs) != "[1002 1003]" || calls.Load() != 1 {
		t.Fatal(p, calls.Load())
	}
	exec(`update game_resources set namespace='stale' where entity_id=1003;update catalog_entities set status='archived',archived_at=now() where id=1002`)
	if p := search(0, false); fmt.Sprint(p.IDs) != "[1004 1005]" || calls.Load() != 1 {
		t.Fatal(p, calls.Load())
	}
	if p := search(2, true); p.Total != 396 || fmt.Sprint(p.IDs) != "[1006 1007]" || calls.Load() != 2 {
		t.Fatal(p, calls.Load())
	}
	if p := search(4, true); p.Total != 396 || calls.Load() != 2 {
		t.Fatal(p, calls.Load())
	}
	exec(`insert into search_index_state(collection_kind,schema_version,collection_name)values('resources',7,'rebuilt') on conflict(collection_kind) do update set collection_name='rebuilt'`)
	if p := search(0, false); !p.Used || calls.Load() != 3 {
		t.Fatal(p, calls.Load())
	}
}

func TestW13RecipeBatchReadback(t *testing.T) {
	ctx := t.Context()
	db := newTEST018IsolatedDatabase(t, ctx)
	s := &Server{db: db}
	tx, err := db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	_, err = tx.Exec(ctx, `insert into catalog_entities(id,identity_key,entity_type,status)values(901,'type','recipe_type','active'),(902,'template','recipe_template','active'),(903,'recipe','recipe','active');
 insert into recipe_types(entity_id,canonical_id)values(901,'wave:type');
 insert into oss_files(id,object_key,status,scan_status)values(901,'wave/background.png','active','clean');
 insert into recipe_layout_templates(entity_id,recipe_type_id,template_key,canvas_width,canvas_height,background_file_id)values(902,901,'wave',64,64,901);
 insert into recipes(entity_id,recipe_type_id,identity_source,semantic_fingerprint)values(903,901,'manual',repeat('f',64));
 insert into recipe_definitions(recipe_id,template_id)values(903,902)`)
	if err != nil {
		t.Fatal(err)
	}
	slots := []catalogTemplateSlotEdit{{SlotKey: "in", Role: "input", Ordinal: 1000000, Rect: catalogSlotRect{Width: 16, Height: 16}}, {SlotKey: "out", Role: "output", Rect: catalogSlotRect{Width: 16, Height: 16}}}
	if err = replaceTemplateSlots(ctx, tx, 902, slots); err != nil {
		t.Fatal(err)
	}
	slots[0].Ordinal, slots[1].Ordinal = 0, 1000000
	if err = replaceTemplateSlots(ctx, tx, 902, slots); err != nil {
		t.Fatal(err)
	}
	ids := map[string]int64{}
	bindings := map[string]catalogRecipeBindingEdit{}
	for _, slot := range slots {
		var id int64
		if err = tx.QueryRow(ctx, `select id from recipe_template_slots where template_id=902 and slot_key=$1`, slot.SlotKey).Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids[slot.SlotKey] = id
		var candidates []catalogRecipeCandidateEdit
		for i := range 128 {
			candidates = append(candidates, catalogRecipeCandidateEdit{KindCode: "minecraft.item", RawResourceID: fmt.Sprintf("w13:unknown_%d", i), Amount: float64(i + 1)})
		}
		bindings[slot.SlotKey] = catalogRecipeBindingEdit{Candidates: candidates}
	}
	if err = insertRecipeBindings(ctx, tx, 903, 1, bindings, []string{"in", "out"}, ids, nil); err != nil {
		t.Fatal(err)
	}
	if err = replaceTemplateSlots(ctx, tx, 902, slots[:1]); !errors.Is(err, errCatalogEditorConflict) {
		t.Fatal(err)
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	read := func() []map[string]any {
		t.Helper()
		result, err := s.catalogRecipeBindingRows(ctx, 903)
		if err != nil {
			t.Fatal(err)
		}
		return result["in"].(map[string]any)["candidates"].([]map[string]any)
	}
	got := read()
	if len(got) != 128 || got[1]["rawResourceId"] != "w13:unknown_1" || got[1]["amount"] != float64(2) || got[1]["resourcePublicId"] != "" || got[1]["unresolved"] != true {
		t.Fatal(len(got))
	}
	if _, err = db.Exec(ctx, `delete from unresolved_resource_references where field_path='bindings.in.candidates.1'`); err != nil {
		t.Fatal(err)
	}
	if got = read(); len(got) != 127 || got[1]["rawResourceId"] != "w13:unknown_2" {
		t.Fatal(len(got))
	}
	if _, err = db.Exec(ctx, `update game_resources set resolved=true where canonical_id='w13:unknown_0';
 update catalog_entities set status='active' where id in(select entity_id from game_resources where canonical_id='w13:unknown_0');
 update unresolved_resource_references set status='resolved',resolved_at=now() where raw_resource_id='w13:unknown_0';
 insert into recipe_type_catalysts(recipe_type_id,resource_id,ordinal)select 901,entity_id,0 from game_resources where canonical_id='w13:unknown_0'`); err != nil {
		t.Fatal(err)
	}
	if got = read(); len(got) != 127 || got[0]["resourcePublicId"] == "" || got[0]["unresolved"] != false {
		t.Fatal(got[0])
	}
	if catalysts, err := s.catalogRecipeTypeCatalysts(ctx, 901, "en-US", "zh-CN", true); err != nil || len(catalysts) != 1 {
		t.Fatal(catalysts, err)
	}
	if _, err = db.Exec(ctx, `update catalog_entities set status='archived',archived_at=now() where id in(select entity_id from game_resources where canonical_id='w13:unknown_0')`); err != nil {
		t.Fatal(err)
	}
	if catalysts, err := s.catalogRecipeTypeCatalysts(ctx, 901, "en-US", "zh-CN", true); err != nil || len(catalysts) != 0 {
		t.Fatal(catalysts, err)
	}
	if _, err = db.Exec(ctx, `update catalog_entities set default_locale='ja-JP' where id=903;
 insert into content_localizations(subject_type,subject_id,catalog_entity_id,locale,name,review_status)
 values('recipe',903,903,'en-US','English','approved'),('recipe',903,903,'ja-JP','既定','approved')`); err != nil {
		t.Fatal(err)
	}
	var parent string
	if err = db.QueryRow(ctx, "select public_id from catalog_entities where id=901").Scan(&parent); err != nil {
		t.Fatal(err)
	}
	for _, expand := range []string{"0", "1"} {
		r := httptest.NewRequest("GET", "/?locale=fr-FR&secondaryLocale=de-DE&expand="+expand, nil)
		r.SetPathValue("typePublicId", parent)
		w := httptest.NewRecorder()
		s.catalogRecipes(w, r)
		if w.Code != 200 || !bytes.Contains(w.Body.Bytes(), []byte("既定")) || bytes.Contains(w.Body.Bytes(), []byte(`"definition"`)) != (expand == "1") || bytes.Contains(w.Body.Bytes(), []byte(`"observedVersions"`)) != (expand == "1") {
			t.Fatal(w.Code, w.Body.String())
		}
	}
	card := map[string]any{"_authoritative": true, "_recipeEntityId": int64(903)}
	render := func() map[string]any {
		t.Helper()
		if err = s.hydrateAuthoritativeRecipeRenderLayouts(ctx, []map[string]any{card}); err != nil {
			t.Fatal(err)
		}
		return card["layout"].(map[string]any)
	}
	if l := render(); l["background_source"] != "upload" || l["background"] == "" || len(l["slots"].([]any)) != 2 {
		t.Fatal(l)
	}
	if _, err = db.Exec(ctx, "update oss_files set scan_status='rejected' where id=901"); err != nil {
		t.Fatal(err)
	}
	if l := render(); l["background_source"] != "none" || l["background"] != "" {
		t.Fatal(l)
	}
}

func TestW13ResourceAssetFallback(t *testing.T) {
	f := newTEST015ServerFixture(t)
	exec := func(query string) {
		t.Helper()
		if _, err := f.db.Exec(f.ctx, query); err != nil {
			t.Fatal(err)
		}
	}
	exec(`insert into catalog_entities(id,identity_key,entity_type,status) values(71000,'wave:art','resource','active');
 insert into game_resources(entity_id,kind_code,canonical_id,namespace,resource_path,resolved) values(71000,'minecraft.item','wave:art','wave','art',true);
 insert into mods(id,project_code,slug,primary_name,review_status)values(71001,'waveasset','wave-art','Art','approved');
 insert into mod_content_versions(id,mod_id,label)values(71010,71001,'a'),(71011,71001,'b');
 insert into mod_resource_bindings(resource_id,mod_id) values(71000,71001);
 insert into oss_files(bucket,endpoint,api_endpoint,region,use_cname,stored_sha256,raster_digest,id,object_key,content_type,status,scan_status) values
 ('test015-owned-proof','https://proof.example.invalid','https://proof.example.invalid','cn-test',true,repeat('a',64),repeat('a',64),71020,'wave/small.png','image/png','active','clean'),('test015-owned-proof','https://proof.example.invalid','https://proof.example.invalid','cn-test',true,repeat('a',64),repeat('a',64),71021,'wave/full.png','image/png','active','clean'),
 ('test015-owned-proof','https://proof.example.invalid','https://proof.example.invalid','cn-test',true,repeat('a',64),repeat('a',64),71022,'wave/base.png','image/png','active','trusted_generated');
 insert into catalog_resource_definitions(resource_id,icon_file_id) values(71000,71022);
 insert into mod_resource_version_details(resource_id,version_id,icon_small_file_id,icon_file_id) values(71000,71010,71020,71021)`)
	var resource, other string
	if err := f.db.QueryRow(f.ctx, `select e.public_id,v.public_id from catalog_entities e cross join mod_content_versions v where e.id=71000 and v.id=71011`).Scan(&resource, &other); err != nil {
		t.Fatal(err)
	}
	check := func(version, want string) {
		t.Helper()
		w := httptest.NewRecorder()
		r := httptest.NewRequest("GET", "/?version="+version, nil)
		r.SetPathValue("assetKind", "icon-small")
		r.SetPathValue("publicId", resource)
		f.server.catalogResourceAsset(w, r)
		if want == "" && w.Code != 404 || want != "" && (w.Code != 307 || !strings.Contains(w.Header().Get("Location"), want)) {
			t.Fatalf("unexpected asset response %d, expected %q", w.Code, want)
		}
	}
	check("", "small.png")
	check(other, "base.png")
	exec("update oss_files set scan_status='rejected' where id=71020")
	check("", "full.png")
	exec("update oss_files set scan_status='rejected' where id=71021")
	check("", "base.png")
	exec("update catalog_entities set status='archived',archived_at=now() where id=71000")
	check("", "")
}

func TestW24RecipeOptionSeekIntegration(t *testing.T) {
	db := newTEST018IsolatedDatabase(t, t.Context())
	_, err := db.Exec(t.Context(), `insert into catalog_entities(id,identity_key,entity_type,status)
        select 901+i,'w24-'||i,'recipe_type','active' from generate_series(0,2)i;
        insert into recipe_types(entity_id,canonical_id) select 901+i,'wave:type'||i from generate_series(0,2)i`)
	if err != nil {
		t.Fatal(err)
	}
	server := &Server{db: db}
	type page struct {
		Items      []struct{ PublicID, CanonicalID string }
		NextCursor string
	}
	read := func(query string, code int) page {
		w := httptest.NewRecorder()
		server.globalRecipeTypes(w, httptest.NewRequest("GET", "/api/v1/recipe-types?view=options&limit=1&"+query, nil))
		if w.Code != code || strings.Contains(w.Body.String(), "templateCount") || strings.Contains(w.Body.String(), "total") {
			t.Fatalf("picker result %d %s", w.Code, w.Body)
		}
		if code != 200 {
			return page{}
		}
		return decodeTEST022Data[page](t, w.Body.Bytes())
	}
	first := read("q=wave", 200)
	if len(first.Items) != 1 || first.NextCursor == "" {
		t.Fatalf("first page %+v", first)
	}
	next := read("q=wave&cursor="+first.NextCursor, 200)
	if len(next.Items) != 1 || next.Items[0].CanonicalID != "wave:type1" {
		t.Fatal(next)
	}
	read("q=other&cursor="+first.NextCursor, 400)
	if exact := read("publicId="+next.Items[0].PublicID, 200); len(exact.Items) != 1 || exact.Items[0] != next.Items[0] || exact.NextCursor != "" {
		t.Fatal(exact)
	}
}
