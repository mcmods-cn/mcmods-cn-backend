package httpapi

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"image/color"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func TestWave1LongLivedStreamIntegration(t *testing.T) {
	f := newTEST013Fixture(t)
	api := f.origin.Config.Handler.(*Server)
	origin := httptest.NewUnstartedServer(api)
	origin.Config.WriteTimeout = time.Second
	origin.Start()
	defer origin.Close()
	// Reproduce the live split: the web readiness route can lose its
	// listener while the API and its existing streams remain operational.
	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(200) }))
	defer web.Close()
	webURL, _ := url.Parse(web.URL)
	apiURL, _ := url.Parse(origin.URL)
	webProxy := httputil.NewSingleHostReverseProxy(webURL)
	webProxy.ErrorHandler = func(w http.ResponseWriter, _ *http.Request, _ error) { w.WriteHeader(502) }
	mux := http.NewServeMux()
	mux.Handle("/api/v1/", httputil.NewSingleHostReverseProxy(apiURL))
	mux.Handle("/", webProxy)
	edge := httptest.NewServer(mux)
	defer edge.Close()
	ctx, cancel := context.WithTimeout(f.ctx, 50*time.Second)
	defer cancel()
	check := func(path string, want int) {
		t.Helper()
		request, _ := http.NewRequestWithContext(ctx, "GET", edge.URL+path, nil)
		resp, e := edge.Client().Do(request)
		if e != nil {
			t.Fatal("proxy request failed")
		}
		resp.Body.Close()
		if resp.StatusCode != want {
			t.Fatalf("%s: %d", path, resp.StatusCode)
		}
	}
	check("/api/ready", 200)
	req, err := http.NewRequestWithContext(ctx, "GET", edge.URL+"/api/v1/realtime/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.AddCookie(&http.Cookie{Name: authSessionCookieName, Value: f.editor})
	resp, err := edge.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 || resp.Header.Get("X-Accel-Buffering") != "no" || resp.Header.Get("Content-Type") != "text/event-stream; charset=utf-8" || resp.Header.Get("Content-Encoding") != "" {
		t.Fatalf("stream admission %d", resp.StatusCode)
	}
	reader := bufio.NewReader(resp.Body)
	var firstHeartbeat time.Time
	for i, want := range []string{": connected\n\n", ": keepalive\n\n", ": keepalive\n\n"} {
		if i == 1 {
			web.Close()
			check("/api/ready", 502)
			check("/api/v1/site-affairs/about?locale=en-US", 200)
		}
		buf := make([]byte, len(want))
		if _, err = io.ReadFull(reader, buf); err != nil || string(buf) != want {
			t.Fatalf("frame %d not flushed: %v", i, err)
		}
		if i == 1 {
			firstHeartbeat = time.Now()
		}
		if i == 2 {
			gap := time.Since(firstHeartbeat)
			if gap < 16*time.Second || gap > 24*time.Second {
				t.Fatalf("unexpected heartbeat interval %v", gap)
			}
			t.Logf("proxied heartbeat interval %v during web upstream outage", gap)
		}
	}
	api.BeginDrain()
	if _, err = reader.ReadByte(); err != io.EOF {
		t.Fatalf("drain: %v", err)
	}
	if n, _ := api.realtime.connectionCount(); n != 0 {
		t.Fatal("stream leaked after drain")
	}
}

func TestWave1LegalPagesIntegration(t *testing.T) {
	f := newTEST013Fixture(t)
	grantTEST044Permissions(t, f.ctx, f.db, f.userIDs[f.editor], "site_affairs.about.manage")
	type page struct {
		Code, Title, BodyMarkdown, Locale string
		Revision, PublishedRevision       int
	}
	for _, code := range []string{"terms", "privacy"} {
		base := "/api/v1/site-affairs/" + code
		for _, locale := range []string{"en-US", "zh-CN", "zh-TW", "fr-FR", "ja-JP", "es-ES", "de-DE", "ru-RU"} {
			p := decodeTEST022Data[page](t, f.require(t, "", "GET", base+"?locale="+locale, nil, 200))
			if p.Code != code || p.Locale != locale || p.Title == "" || strings.Count(p.BodyMarkdown, "\n## ") != 9 || strings.Contains(p.BodyMarkdown, "{site}") {
				t.Fatalf("incomplete %s %s", code, locale)
			}
		}
		admin := "/api/v1/admin/site-affairs/" + code + "/en-US"
		f.require(t, f.denied, "GET", admin, nil, 403)
		f.require(t, f.denied, "PUT", admin, nil, 403)
		p := decodeTEST022Data[page](t, f.require(t, f.editor, "GET", admin, nil, 200))
		if p.Revision != 1 || p.PublishedRevision != 1 {
			t.Fatal("missing publication snapshot")
		}
		edit := map[string]any{"baseRevision": 1, "title": "Edited " + code, "bodyMarkdown": "# Admin copy"}
		f.require(t, f.editor, "PUT", admin, edit, 200)
		f.require(t, f.editor, "PUT", admin, edit, 409)
		get := func() page {
			return decodeTEST022Data[page](t, f.require(t, "", "GET", base+"?locale=en-US", nil, 200))
		}
		if get().Title != p.Title {
			t.Fatal("draft leaked")
		}
		edit["publish"], edit["baseRevision"] = true, 2
		f.require(t, f.editor, "PUT", admin, edit, 200)
		if get().Title != "Edited "+code {
			t.Fatal("publication missing")
		}
		f.require(t, f.editor, "PUT", admin, map[string]any{"baseRevision": 3, "withdraw": true}, 200)
		if get().Locale != "zh-CN" {
			t.Fatal("withdrawal ignored")
		}
	}
}

func TestSiteAffairsLegalEditorRoundTripAllLocalesIntegration(t *testing.T) {
	f := newTEST013Fixture(t)
	grantTEST044Permissions(t, f.ctx, f.db, f.userIDs[f.editor], "site_affairs.about.manage")
	type page struct {
		Locale, Title, BodyMarkdown string
		Revision, PublishedRevision int
	}
	type document struct{ code, locale string }
	edits := make(map[document]page)
	for _, code := range []string{"terms", "privacy"} {
		for _, locale := range []string{"zh-CN", "zh-TW", "en-US", "ja-JP", "fr-FR", "de-DE", "es-ES", "ru-RU"} {
			admin := "/api/v1/admin/site-affairs/" + code + "/" + locale
			published := "/api/v1/site-affairs/" + code + "?locale=" + locale
			read := func() page {
				return decodeTEST022Data[page](t, f.require(t, f.editor, "GET", admin, nil, 200))
			}
			seed := read()
			title := seed.Title + " · " + locale
			body := "## " + title + "\n\n" + code + " / " + locale
			edit := map[string]any{"title": title, "bodyMarkdown": body, "baseRevision": seed.Revision, "publish": false}
			f.require(t, f.editor, "PUT", admin, edit, 200)
			draft := read()
			if draft.Locale != locale || draft.Title != title || draft.BodyMarkdown != body ||
				draft.Revision != seed.Revision+1 || draft.PublishedRevision != seed.PublishedRevision {
				t.Fatalf("draft did not round trip for %s/%s", code, locale)
			}
			current := decodeTEST022Data[page](t, f.require(t, "", "GET", published, nil, 200))
			if current.Locale != locale || current.Title != seed.Title || current.BodyMarkdown != seed.BodyMarkdown {
				t.Fatalf("draft changed public content for %s/%s", code, locale)
			}
			edit["baseRevision"], edit["publish"] = draft.Revision, true
			f.require(t, f.editor, "PUT", admin, edit, 200)
			edits[document{code, locale}] = page{locale, title, body, draft.Revision + 1, draft.Revision + 1}
		}
	}
	// Reopen every translation after all writes to catch cross-document or cross-locale overwrites.
	for key, want := range edits {
		admin := "/api/v1/admin/site-affairs/" + key.code + "/" + key.locale
		public := "/api/v1/site-affairs/" + key.code + "?locale=" + key.locale
		if got := decodeTEST022Data[page](t, f.require(t, f.editor, "GET", admin, nil, 200)); got != want {
			t.Fatalf("wrong stored translation for %s/%s", key.code, key.locale)
		}
		got := decodeTEST022Data[page](t, f.require(t, "", "GET", public, nil, 200))
		if got.Locale != want.Locale || got.Title != want.Title || got.BodyMarkdown != want.BodyMarkdown {
			t.Fatalf("wrong published translation for %s/%s", key.code, key.locale)
		}
	}
}

func TestWave1FileManagerIntegration(t *testing.T) {
	f := newTEST016FileFixture(t)
	base := "/api/v1/projects/mod/" + f.modCode + "/files"
	list := base + "?source=internal&manage=1"
	picker := "/api/v1/my/manageable-file-projects"
	f.require(t, "", "GET", picker, nil, 401)
	f.require(t, f.denied, "GET", picker, nil, 403)
	f.require(t, f.denied, "GET", list, nil, 403)
	f.require(t, f.otherEditor, "GET", list, nil, 403)
	f.require(t, f.denied, "POST", base+"/uploads/presign", nil, 403)
	f.require(t, f.denied, "POST", base+"/uploads/complete", nil, 403)
	assertPicker := func(user string, one bool) {
		result := decodeTEST022Data[struct {
			Items []struct{ ProjectID, ProjectType string }
		}](t, f.require(t, user, "GET", picker, nil, 200))
		found := false
		for _, item := range result.Items {
			if item.ProjectID == f.modCode && item.ProjectType == "mod" {
				found = true
			}
		}
		if !found || (one && len(result.Items) != 1) {
			t.Fatal("picker returned wrong project scope")
		}
	}
	assertPicker(f.editor, true)
	exec := func(sql string, args ...any) {
		if _, err := f.db.Exec(f.ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`insert into creators(kind,name,normalized_name,review_status) values('author','Wave One','wave one','approved')`)
	exec(`insert into creator_claims(user_id,creator_id,status) select $1,id,'approved' from creators where normalized_name='wave one'`, f.userIDs[f.denied])
	exec(`insert into content_creator_bindings(subject_type,subject_id,creator_id,status,permission_granting) select 'mod',$1,id,'approved',true from creators where normalized_name='wave one'`, f.modID)
	grantTEST044Permissions(t, f.ctx, f.db, f.userIDs[f.denied], "user.file.single_limit.64", "user.file.daily_limit.256", "user.file.total_limit.256")
	assertPicker(f.denied, true)
	grantTEST044Permissions(t, f.ctx, f.db, f.userIDs[f.reviewer], "admin.*")
	assertPicker(f.reviewer, false)
	ossID, _ := f.register(t, f.denied, base, "release.jar")
	id := f.attach(t, f.denied, base, ossID)
	check := func(status, version, changelog string) {
		res := decodeTEST022Data[struct{ Items []projectFileItem }](t, f.require(t, f.reviewer, "GET", list, nil, 200))
		if len(res.Items) != 1 || res.Items[0].ID != id || res.Items[0].Status != status || res.Items[0].VersionName != version || res.Items[0].Changelog != changelog || (status != "active" && res.Items[0].DownloadPath != "") {
			t.Fatalf("unexpected file metadata for %s", status)
		}
	}
	check("processing", "1.0", "")
	f.assertList(t, "", base)
	patch := base + "/" + id + "/metadata"
	edit := map[string]any{"versionName": "2.0", "displayName": "Release", "loaders": []string{"fabric"}, "gameVersions": []string{"1.21.1"}, "releaseChannel": "beta", "changelog": "## Release notes"}
	f.require(t, f.otherEditor, "PATCH", patch, edit, 403)
	f.require(t, f.otherEditor, "DELETE", base+"/"+id, nil, 403)
	f.require(t, f.editor, "PATCH", patch, map[string]string{"releaseChannel": "custom"}, 400)
	f.require(t, f.editor, "PATCH", patch, map[string]string{"status": "active"}, 400)
	f.require(t, f.editor, "PATCH", patch, map[string]string{"changelog": strings.Repeat("测", 21846)}, 400)
	f.require(t, f.denied, "PATCH", patch, edit, 200)
	check("processing", "2.0", "## Release notes")
	f.scan(t, ossID, "clean", 200)
	check("active", "2.0", "## Release notes")
	f.require(t, f.editor, "DELETE", base+"/"+id, nil, 200)
	check("deleted", "2.0", "## Release notes")
	f.require(t, f.editor, "PATCH", patch, edit, 409)
	f.assertList(t, "", base)
	f.require(t, f.reviewer, "PATCH", base+"/"+id, nil, 200)
	exec(`update content_creator_bindings set permission_granting=false where subject_id=$1 and subject_type='mod'`, f.modID)
	f.require(t, f.denied, "GET", list, nil, 403)
	f.require(t, f.denied, "PATCH", patch, edit, 403)
	f.require(t, f.denied, "DELETE", base+"/"+id, nil, 403)
	f.require(t, f.reviewer, "PATCH", patch, map[string]string{"changelog": ""}, 200)
	check("active", "2.0", "")
	adminFile, _ := f.register(t, f.reviewer, base, "admin-release.jar")
	metadata := test016Metadata(adminFile)
	metadata.Changelog = "## New release"
	receipt := decodeTEST022Data[projectFileItem](t, f.require(t, f.reviewer, "POST", base, metadata, 201))
	if receipt.ID == "" || receipt.ID == id || receipt.Status != "processing" || receipt.Changelog != metadata.Changelog {
		t.Fatal("administrator upload did not preserve metadata and pending scan")
	}
	f.assertList(t, "", base, id)
}

func TestWave1ExportHTTPIntegration(t *testing.T) {
	f := newAuditFixGRFixture(t)
	files := auditRecipeGeometryAssetFiles(t)
	const recipes = "recipes/jei/recipes/example/pressing.json"
	var doc map[string]any
	if err := json.Unmarshal([]byte(files[recipes]), &doc); err != nil {
		t.Fatal(err)
	}
	input := doc["recipes"].([]any)[1].(map[string]any)["bindings"].([]any)[0].(map[string]any)
	delete(input, "placeholder_item")
	input["ingredient_present"], input["clickable"] = true, true
	input["alternatives"] = []any{map[string]any{"type": "minecraft:item_stack", "item": "example:geometry_item", "count": 1}}
	updated, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	files[recipes] = string(updated)
	files["registries/blocks.json"] = `{"registry":"blocks","entries":[{"id":"example:machine","namespace":"example","path":"machine","item":"example:geometry_item","names":{"en-US":"Machine"}}]}`
	const state = "assets/example/blockstates/machine.json"
	const model = "assets/example/models/block/machine.json"
	const texture = "assets/example/textures/block/machine.png"
	files[state] = `{"variants":{"":{"model":"example:block/machine"}}}`
	files[model] = `{"parent":"minecraft:block/cube_all","textures":{"all":"example:block/machine"}}`
	files[texture] = string(auditGeometryPNG(t, 16, 16, color.NRGBA{R: 22, A: 255}))
	_, rev := f.imported(t, auditFixGRZip(t, files))
	const icon = "icons/items/32/example/geometry_item.png"
	asset := "/api/v1/export-revisions/" + rev + "/assets/content?path=" + url.QueryEscape(icon)
	f.require(t, "", "GET", asset, nil, 403)
	client := *f.origin.Client()
	client.CheckRedirect = func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }
	read := func(method, path, etag string, want int, review bool) (http.Header, []byte) {
		t.Helper()
		r, err := http.NewRequestWithContext(f.ctx, method, f.origin.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		if review {
			r.AddCookie(&http.Cookie{Name: authSessionCookieName, Value: f.reviewer})
		}
		if etag != "" {
			r.Header.Set("If-None-Match", etag)
		}
		resp, err := client.Do(r)
		if err != nil {
			t.Fatal("export HTTP request failed")
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != want || resp.Header.Get("Location") != "" {
			t.Fatalf("export status %d, want %d", resp.StatusCode, want)
		}
		return resp.Header, body
	}
	headers, _ := read("GET", asset, "", 200, true)
	if !strings.Contains(headers.Get("Cache-Control"), "no-store") {
		t.Fatal("pending asset cacheable")
	}
	f.reviewGR(t, rev, "approved")
	headers, _ = read("GET", asset, "", 200, true)
	if !strings.Contains(headers.Get("Cache-Control"), "no-store") {
		t.Fatal("authenticated asset response was cacheable")
	}
	headers, body := read("GET", asset, "", 200, false)
	etag := headers.Get("ETag")
	if headers.Get("Content-Type") != "image/png" || headers.Get("Cache-Control") != exportImmutableCache || etag != `"`+sha256Hex(body)+`"` || headers.Get("Cross-Origin-Resource-Policy") != "same-site" {
		t.Fatal("export cache headers missing")
	}
	if _, b := read("GET", asset, "W/"+etag, 304, false); len(b) > 0 {
		t.Fatal("304 with a body")
	}
	if _, b := read("HEAD", asset, "", 200, false); len(b) > 0 {
		t.Fatal("HEAD with a body")
	}
	var id string
	if err := f.db.QueryRow(f.ctx, `select e.public_id from catalog_entities e join game_resources g on g.entity_id=e.id where g.canonical_id='example:geometry_item' and kind_code='minecraft.item'`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	mod := "/api/v1/mods/audit-gr-" + f.modCode
	detail := mod + "/content-resources/" + id + "?version=" + f.versionPublic
	type version struct{ PublicID, RevisionID, Registry, ObjectID, IconPath string }
	for _, path := range []string{detail, "/api/v1/catalog/resources/" + id + "/versions"} {
		data := decodeTEST022Data[struct{ Versions []version }](t, f.require(t, "", "GET", path, nil, 200))
		if len(data.Versions) != 1 || data.Versions[0] != (version{f.versionPublic, rev, "items", "example:geometry_item", icon}) {
			t.Fatal("missing active export version metadata")
		}
	}
	entry := decodeTEST022Data[modExportEntryDetailResponse](t, f.require(t, "", "GET", "/api/v1/export-revisions/"+rev+"/entry-detail?registry=items&publicId="+id+"&includeLayouts=1", nil, 200))
	if entry.IconPath != icon || len(entry.Recipes) == 0 || len(entry.Uses) == 0 {
		t.Fatal("recipe or preview metadata missing")
	}
	if f.number(t, `select count(*) from game_resource_asset_bindings where $1=any(texture_paths)`, texture) != 1 {
		t.Fatal("model shadowed a same-name texture during import")
	}
	// Recreate a legacy import before projecting it through the public API.
	if _, err := f.db.Exec(f.ctx, `update game_resource_asset_bindings set texture_paths='{}' where $1=any(texture_paths)`, texture); err != nil {
		t.Fatal(err)
	}
	block := decodeTEST022Data[modExportEntryDetailResponse](t, f.require(t, "", "GET", "/api/v1/export-revisions/"+rev+"/entry-detail?registry=blocks&objectId=example:machine&includeLayouts=1", nil, 200))
	if !block.ModelAvailable || block.BlockstatePath != state || len(block.TexturePaths) != 1 || block.TexturePaths[0] != texture || len(block.Recipes) == 0 || len(block.Uses) == 0 {
		t.Fatalf("block available=%t state=%s textures=%v models=%v recipes=%d uses=%d", block.ModelAvailable, block.BlockstatePath, block.TexturePaths, block.ModelAssetPaths, len(block.Recipes), len(block.Uses))
	}
	for _, path := range []string{state, model, texture} {
		if !slices.Contains(block.ModelAssetPaths, path) {
			t.Fatalf("missing model dependency %s", path)
		}
		h, data := read("GET", "/api/v1/export-revisions/"+rev+"/assets/content?path="+url.QueryEscape(path), "", 200, false)
		if len(data) == 0 || h.Get("Cache-Control") != exportImmutableCache || h.Get("ETag") == "" {
			t.Fatal("uncacheable model dependency")
		}
	}
	_, b := read("GET", catalogResourceAssetURL(id, "icon-small", f.versionPublic), "", 200, false)
	if !bytes.Equal(b, body) {
		t.Fatal("catalog alias does not serve verified raster")
	}
	if _, err := f.db.Exec(f.ctx, `delete from mod_content_template_localizations where template_id in (select id from mod_content_templates where code='item_block')`); err != nil {
		t.Fatal(err)
	}
	for locale, expected := range map[string]string{
		"zh-CN": "物品与方块", "zh-TW": "物品與方塊", "fr-FR": "Objets et blocs", "ru-RU": "Предметы и блоки",
		"en-US": "Items and blocks", "de-DE": "Gegenstände und Blöcke", "ja-JP": "アイテムとブロック", "es-ES": "Objetos y bloques",
	} {
		data := decodeTEST022Data[struct {
			Items []struct {
				Code, DisplayName, ParentPublicID string
				Localizations                     []json.RawMessage
			}
		}](t, f.require(t, "", "GET", mod+"/content-sections?locale="+locale, nil, 200))
		found := false
		for _, section := range data.Items {
			if section.Code == "item_block" && section.ParentPublicID == "" {
				found = len(section.Localizations) == 8 && section.DisplayName == expected
			}
		}
		if !found {
			t.Fatalf("legacy section localization missing for %s", locale)
		}
	}
	if _, err := f.db.Exec(f.ctx, `update resource_import_snapshots set icon_path='icons/items/32/minecraft/air.png' where revision_id=$1`, rev); err != nil {
		t.Fatal(err)
	}
	if decodeTEST022Data[struct{ Versions []version }](t, f.require(t, "", "GET", detail, nil, 200)).Versions[0].IconPath != "" {
		t.Fatal("missing technical icon was advertised")
	}
}

func TestWave1Worker1211Integration(t *testing.T) {
	f := newAuditFixGRFixture(t)
	if _, err := f.db.Exec(f.ctx, `update mod_content_versions set minecraft_versions=array['1.21.1'] where id=$1`, f.versionID); err != nil {
		t.Fatal(err)
	}
	const manifest = `{"schema_version":"mcmods-export/v1","exporter_version":"audit-1211","status":"complete","minecraft_version":"1.21.1","loader":"forge","package_format":"zip","configuration":{"namespaces":["example"],"languages":["en-US"],"profile":"all"},"stages":[],"errors":[],"error_count":0}`
	const capabilities = `{"schema_version":"mcmods-capabilities/v1","minecraft_version":"1.21.1","loader":"forge","format_contract":"mcmods-export/v1","capabilities":[{"id":"registry","status":"available","source":"runtime"}]}`
	body := auditFixGRZip(t, map[string]string{
		"manifest.json":                         manifest,
		"compatibility/capabilities.json":       capabilities,
		"worldgen/loot_tables.json":             `{"schema_version":"mcmods-loot-tables/v2","loot_tables":[{"id":"example:chests/enchanted","namespace":"example","type":"minecraft:chest","pools":[{"rolls":1,"entries":[{"type":"minecraft:item","name":"example:audit_item","functions":[{"function":"minecraft:enchant_randomly","options":["minecraft:fortune"]}]}]}]}]}`,
		"advancements/advancements.json":        `{"schema_version":"mcmods-advancements/v2","advancements":[{"id":"example:stack","namespace":"example","normalization_status":"complete","display":{"title_names":{"en-US":"Stack"},"icon":{"item":"example:audit_item","count":1,"components":"{discard:1}"}},"criteria":["done"],"requirements":[["done"]]}]}`,
		"worldgen/natural_generation.json":      `{"schema_version":"mcmods-natural-generation/v2","export_mode":"normalized_catalog","entries":[{"id":"example:trees","generation_id":"example:trees","namespace":"example","entry_kind":"placed_feature","normalization_status":"complete","generation_step":"vegetal_decoration","placement":{"modifiers":[{"type":"minecraft:count","positions":[[1,2,3]],"count":{"min_inclusive":1,"max_inclusive":3}}]}}]}`,
		"icons/items/32/example/audit_item.png": string(auditGeometryPNG(t, 32, 32, color.NRGBA{R: 42, A: 255})),
	})
	completedJob, rev := f.imported(t, body)
	var completedAttempt string
	if err := f.db.QueryRow(f.ctx, "select import_run_token from catalog_import_revisions where id=$1", rev).Scan(&completedAttempt); err != nil {
		t.Fatal(err)
	}
	if !f.server.importAttemptCommitted(completedJob, completedAttempt) || f.server.importAttemptCommitted(completedJob, completedAttempt+"-superseded") {
		t.Fatal("commit acknowledgement did not fence the exact attempt")
	}
	if f.number(t, `select count(*) from resource_import_snapshots where revision_id=$1 and data::text like '%discard%'`, rev) != 0 || f.number(t, `select count(*) from catalog_import_media where revision_id=$1 and media_kind='png'`, rev) != 1 {
		t.Fatal("stack privacy or upload receipt regression")
	}
	if f.number(t, `select count(*) from resource_import_snapshots where revision_id=$1 and registry in ('advancements','natural_generation','loot_tables')`, rev) != 3 {
		t.Fatal("1.21.1 fields were dropped")
	}
	j := f.job(t, f.upload(t, auditFixGRZip(t, map[string]string{"manifest.json": manifest, "compatibility/capabilities.json": capabilities})))
	attempt, err := f.server.claimModExportJob(f.ctx, j.ID)
	if err != nil {
		t.Fatal(err)
	}
	var before, after string
	if err = f.db.QueryRow(f.ctx, "show lock_timeout").Scan(&before); err != nil {
		t.Fatal(err)
	}
	err = f.server.runStagingWithLockWait(f.ctx, j.ID, attempt, modExportHeartbeatLockWait, func(tx pgx.Tx) error {
		var within bool
		if e := tx.QueryRow(f.ctx, `select setting::int=230000 from pg_settings where name='lock_timeout'`).Scan(&within); e != nil {
			return e
		}
		if !within {
			t.Error("incorrect lease lock timeout")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err = f.db.QueryRow(f.ctx, "show lock_timeout").Scan(&after); err != nil || before != after {
		t.Fatal("lock timeout escaped transaction")
	}
	if err = f.server.renewCatalogImportLease(f.ctx, j.ID, attempt); err != nil {
		t.Fatal(err)
	}
}
