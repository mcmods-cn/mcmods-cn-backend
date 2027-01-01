package httpapi

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func wave1Zip(t *testing.T, entries map[string][]byte) []byte {
	t.Helper()
	var data bytes.Buffer
	w := zip.NewWriter(&data)
	for name, raw := range entries {
		f, err := w.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = f.Write(raw); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return data.Bytes()
}
func TestWave1IconExporterArchive(t *testing.T) {
	img := auditGeometryPNG(t, 16, 16, color.NRGBA{R: 125, A: 255})
	read := func(entries map[string][]byte) (int, error) {
		data := wave1Zip(t, entries)
		icons, err := readIconExporterZIP(t.Context(), bytes.NewReader(data), int64(len(data)))
		return len(icons), err
	}
	if n, err := read(map[string][]byte{"icon-exports-x64/example__test__0.png": img, "example__other.png": img, "example__other__1__nbt.png": img, "manifest.json": []byte("{}")}); err != nil || n != 2 {
		t.Fatalf("%d %v", n, err)
	}
	for _, bad := range []map[string][]byte{
		{"../example__test.png": img}, {"invalid.png": img}, {"example__a.png": img, "example__a__0.png": img},
		{"example__test.png": []byte("not a PNG")}, {"example__test.png": append(bytes.Clone(img), 1)}, {"example__test.png": img[:len(img)-5]},
		{"example__test.png": img, "extra.exe": img}, {"foo__bar__3.png": img}, {"example__a.png": img, "manifest.json": []byte("{")},
	} {
		if _, err := read(bad); err == nil {
			t.Error("accepted unsafe or ambiguous ZIP")
		}
	}
}

func TestWave1IconExporterJob(t *testing.T) {
	f := newAuditFixGRFixture(t)
	grantTEST044Permissions(t, f.ctx, f.db, f.userIDs[f.editor], "security.anti-abuse.rate_multiplier.1000")
	grantTEST044Permissions(t, f.ctx, f.db, f.userIDs[f.otherEditor], "project.edit."+f.modCode)
	_, initial := f.imported(t, auditFixGRZip(t, map[string]string{"registries/blocks.json": `{"registry":"blocks","entries":[{"id":"example:audit_block","namespace":"example","path":"audit_block","names":{"en-US":"Block"}}]}`}))
	f.reviewGR(t, initial, "approved")
	base := "/api/v1/mods/audit-gr-" + f.modCode + "/catalog-imports"
	job := func(img []byte) string {
		raw := wave1Zip(t, map[string][]byte{"example__audit_item__0.png": img, "example__absent.png": img, "example__audit_block.png": img})
		ticket := decodeTEST022Data[test037Ticket](t, f.require(t, f.editor, "POST", base+"/uploads/presign", map[string]any{"originalName": "icons.zip", "uploadTransport": "relay", "contentType": "application/zip", "source": "iconexporter", "sizeBytes": len(raw), "sha256": sha256Hex(raw)}, 200))
		if ticket.URL != base+"/uploads/content" {
			t.Fatal("expected same-origin ZIP ticket")
		}
		req, err := http.NewRequestWithContext(f.ctx, "PUT", f.origin.URL+ticket.URL, bytes.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		for k, v := range ticket.Headers {
			req.Header.Set(k, v)
		}
		req.Header.Set("Authorization", "Bearer "+f.editor)
		resp, err := f.origin.Client().Do(req)
		if err != nil {
			t.Fatal("provider write failed")
		}
		resp.Body.Close()
		if resp.StatusCode != 204 {
			t.Fatal(resp.StatusCode)
		}
		file := decodeTEST022Data[map[string]any](t, f.require(t, f.editor, "POST", base+"/uploads/complete", ticket.completion(), 201))
		args := map[string]any{"ossFileId": file["id"], "targetVersionPublicId": f.versionPublic, "source": "iconexporter"}
		f.require(t, f.otherEditor, "POST", base, args, 400)
		return decodeTEST022Data[modExportJobResponse](t, f.require(t, f.editor, "POST", base, args, 202)).ID
	}
	bad := job([]byte("corrupt"))
	if err := f.server.importModExportJob(f.ctx, bad); err == nil || f.number(t, "select count(*) from catalog_import_jobs where id=$1 and status='failed'", bad) != 1 {
		t.Fatal("invalid PNG job did not fail")
	}
	if f.number(t, `select count(*) from catalog_import_revisions where job_id=$1 and is_active`, bad) != 0 {
		t.Fatal("bad icon published")
	}
	id := job(auditGeometryPNG(t, 64, 64, color.NRGBA{R: 200, A: 255}))
	if err := f.server.importModExportJob(f.ctx, id); err != nil {
		t.Fatal(err)
	}
	var rev string
	if err := f.db.QueryRow(f.ctx, `select r.id from catalog_import_revisions r join catalog_import_jobs j on j.id=r.job_id where j.id=$1 and j.current_stage='review' and j.progress=100 and not r.is_active`, id).Scan(&rev); err != nil {
		t.Fatal(err)
	}
	const check = `select count(*) from mod_resource_version_details d join game_resources g on g.entity_id=d.resource_id
 join catalog_import_media m on m.oss_file_id=d.icon_file_id and m.revision_id=$1
 join oss_files o on o.id=m.oss_file_id and o.status='active' and o.raster_digest=m.sha256 and o.scan_status in ('clean','trusted_generated')
 where g.canonical_id in ('example:audit_item','example:audit_block') and d.import_revision_id=$2 and d.render_file_id is not null`
	if f.number(t, check, rev, initial) != 0 {
		t.Fatal("icon changed before review")
	}
	f.reviewGR(t, rev, "approved")
	if f.number(t, check, rev, initial) != 2 || f.number(t, "select count(*) from catalog_import_media where revision_id=$1", rev) != 6 || f.number(t, "select count(*) from game_resources where canonical_id='example:absent'") != 0 {
		t.Fatal("incorrect icon publication")
	}
	var publicID string
	if err := f.db.QueryRow(f.ctx, `select e.public_id from game_resources g join catalog_entities e on e.id=g.entity_id where g.kind_code='minecraft.item' and g.canonical_id='example:audit_item'`).Scan(&publicID); err != nil {
		t.Fatal(err)
	}
	verify := func(red uint8) {
		for asset, edge := range map[string]int{"icon-small": 32, "icon": 128, "render": 256} {
			raw := f.require(t, "", "GET", catalogResourceAssetURL(publicID, asset, f.versionPublic), nil, 200)
			im, err := png.Decode(bytes.NewReader(raw))
			if err != nil || im.Bounds().Dx() != edge || color.NRGBAModel.Convert(im.At(0, 0)).(color.NRGBA).R != red {
				t.Fatalf("incorrect %s image %v", asset, err)
			}
		}
	}
	verify(200)
	grantTEST044Permissions(t, f.ctx, f.db, f.userIDs[f.editor], "project.no-review."+f.modCode)
	next := job(auditGeometryPNG(t, 64, 64, color.NRGBA{R: 155, A: 255}))
	if err := f.server.importModExportJob(f.ctx, next); err != nil {
		t.Fatal(err)
	}
	if f.number(t, `select count(*) from catalog_import_revisions where job_id=$1 and is_active`, next) != 1 {
		t.Fatal("auto publication did not occur")
	}
	verify(155)
}

func TestWave1FavoriteBindings(t *testing.T) {
	store := newTEST037Fixture(t)
	f := test016FileFixture{test013Fixture: store.test013Fixture, server: store.server}
	grantTEST044Permissions(t, f.ctx, f.db, f.userIDs[f.editor], "favorite.modpack_export", "favorite.modpack_export.view_own")
	grantTEST044Permissions(t, f.ctx, f.db, f.userIDs[f.otherEditor], "favorite.modpack_export.view_own")
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		parts := strings.Split(r.URL.Path, "/")
		if len(parts) != 4 || parts[1] != "project" || parts[3] != "version" {
			http.NotFound(w, r)
			return
		}
		id := parts[2]
		v := test016ProviderVersion("v1", id, strings.Repeat("a", 40))
		file := v["files"].([]map[string]any)[0]
		file["filename"] = id + ".jar"
		file["url"] = "https://cdn.modrinth.com/data/" + id + "/versions/v1/" + id + ".jar"
		_ = json.NewEncoder(w).Encode([]any{v})
	}))
	defer provider.Close()
	f.modrinthConfig(t, provider.URL, "mekanism")
	f.execProject(t, `update mods set modrinth_project_id='farmers' where id=$1`, f.otherModID)
	cfg := minecraftVersionConfig{Versions: []minecraftVersionOption{{Code: "1.21.1", Type: "release"}}, CommonVersions: []string{"1.21.1"}, Loaders: []minecraftLoaderOption{{Code: "NeoForge", Name: "NeoForge", Versions: []string{"1.21.1"}}}}
	if err := saveSynchronizedMinecraftVersionConfig(f.ctx, f.db, cfg, []minecraftLoaderArtifactSnapshot{{MinecraftVersion: "1.21.1", Loader: "neoforge", LoaderVersion: "21.1.1", SourceURL: neoForgeMavenMetadataURL, ObservedAt: time.Now().UTC()}}); err != nil {
		t.Fatal(err)
	}
	collection := randomCatalogPublicID()
	f.execProject(t, `with c as (insert into favorite_collections(public_id,user_id,name)values($1,$2,'Wave one') returning id)
 insert into favorite_collection_items(collection_id,entity_type,entity_id) select c.id,'mod',m.id from c cross join mods m where m.id in ($3,$4)`, collection, f.userIDs[f.editor], f.modID, f.otherModID)
	base := "/api/v1/users/me/favorite-collections/" + collection + "/modpack-exports"
	request := favoriteModpackExportRequest{MinecraftVersion: "1.21.1", Loader: "NeoForge"}
	preview := decodeTEST022Data[favoriteModpackExportPreview](t, f.require(t, f.editor, "POST", base+"/preflight", request, 200))
	if preview.ExportedModCount != 2 || preview.FailedItemCount != 0 || preview.SkippedItemCount != 0 {
		t.Fatalf("exported %d, failed %d, skipped %d", preview.ExportedModCount, preview.FailedItemCount, preview.SkippedItemCount)
	}
	request.PreviewID, request.PreviewHash = preview.PreviewID, preview.PreviewHash
	task := decodeTEST022Data[favoriteModpackExportMessage](t, f.require(t, f.editor, "POST", base, request, 202))
	worker := NewFavoriteModpackExportWorker(f.server.cfg, f.db, nil)
	if err := worker.process(f.ctx, task.TaskID); err != nil {
		t.Fatal(err)
	}
	var key string
	if err := f.db.QueryRow(f.ctx, `select file.object_key from favorite_modpack_export_tasks t join oss_files file on file.id=t.result_file_id and file.status='active'
    where t.public_id=$1 and t.status='ready' and t.final_file_count=2`, task.TaskID).Scan(&key); err != nil {
		t.Fatal(err)
	}
	store.store.mu.Lock()
	data := store.store.objects[key].data
	store.store.mu.Unlock()
	z, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil || len(z.File) != 1 || z.File[0].Name != modrinthIndexName {
		t.Fatal("missing index")
	}
	r, err := z.File[0].Open()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	var index mrpackIndex
	if err = json.NewDecoder(r).Decode(&index); err != nil || len(index.Files) != 2 || index.Dependencies["minecraft"] != "1.21.1" || index.Dependencies["neoforge"] != "21.1.1" {
		t.Fatalf("wrong modpack index, err=%v", err)
	}
	download := func(token string, want int) {
		t.Helper()
		req, err := http.NewRequestWithContext(f.ctx, http.MethodGet, f.origin.URL+"/api/v1/users/me/modpack-exports/"+task.TaskID+"/download", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Accept", "application/x-modrinth-modpack+zip")
		req.Header.Set("Authorization", "Bearer "+token)
		client := *f.origin.Client()
		client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != want || resp.Header.Get("Location") != "" || resp.Header.Get("Cache-Control") != "private, no-store" {
			t.Fatalf("private download status=%d want=%d err=%v", resp.StatusCode, want, err)
		}
		if want == http.StatusOK && (!bytes.Equal(raw, data) || resp.Header.Get("Content-Type") != mrpackContentType ||
			!strings.Contains(resp.Header.Get("Content-Disposition"), ".mrpack")) {
			t.Fatal("API did not deliver the worker's archive")
		}
	}
	download(f.editor, http.StatusOK)
	download(f.otherEditor, http.StatusGone)
	store.store.mu.Lock()
	original := store.store.objects[key]
	corrupt := original
	corrupt.data = bytes.Repeat([]byte{0}, len(data))
	store.store.objects[key] = corrupt
	store.store.mu.Unlock()
	download(f.editor, http.StatusBadGateway)
	store.store.mu.Lock()
	store.store.objects[key] = original
	store.store.mu.Unlock()
	f.execProject(t, "update favorite_modpack_export_tasks set expires_at=now() where public_id=$1", task.TaskID)
	download(f.editor, http.StatusGone)
}
func TestWave1ExactRelease(t *testing.T) {
	for _, loader := range []string{"NeoForge", "Forge", "Fabric"} {
		files := []providerProjectFile{{GameVersions: []string{"1.21.1"}, Loaders: []string{loader}}}
		if len(compatibleExportFiles(files, "1.21", loader)) != 0 || len(compatibleExportFiles(files, "1.21.1", strings.ToLower(loader))) != 1 {
			t.Fatal(loader)
		}
	}
}
