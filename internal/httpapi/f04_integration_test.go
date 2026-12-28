package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func TestF04TagImportPublicationFenceIntegration(t *testing.T) {
	f, revision := newModExportPaginationFixture(t, "tag fence")
	grantTEST044Permissions(t, f.ctx, f.db, f.userIDs[f.editor], "content.write")
	var version int64
	if err := f.db.QueryRow(f.ctx, "select target_version_id from catalog_import_revisions where id=$1", revision).Scan(&version); err != nil {
		t.Fatal(err)
	}
	f.execProject(t, `insert into catalog_entities(id,identity_key,entity_type,status) select i,'item:'||i,'resource','active' from generate_series(9801,9803)i;
 insert into game_resources(entity_id,kind_code,canonical_id,namespace,resource_path,resolved)
 select i,'minecraft.item','test013:item'||i,'test013','item'||i,true from generate_series(9801,9803)i;
 insert into catalog_entities(id,identity_key,entity_type,status)values(9800,'tag:import','tag','active');
 insert into catalog_tags(entity_id,registry,canonical_id) values(9800,'minecraft.item','test013:all')`)
	f.execProject(t, `insert into tag_import_snapshots(id,tag_id,revision_id)values('f04',9800,$1)`, revision)
	var id string
	if err := f.db.QueryRow(f.ctx, "select public_id from catalog_entities where id=9800").Scan(&id); err != nil {
		t.Fatal(err)
	}
	fetch := func(n int) catalogTagEdit {
		raw := f.require(t, f.editor, "GET", "/api/v1/tags/"+id+"/edit", nil, 200)
		e := decodeTEST022Data[catalogTagEdit](t, raw)
		if len(e.MemberResourcePublicIDs) != n || e.MembersBaseline == "" {
			t.Fatal(string(raw))
		}
		e.Registry = "minecraft.item"
		e.CanonicalID = "test013:all"
		e.DefaultLocale = "en-US"
		e.Localizations = []catalogLocalizationEdit{{Locale: "en-US", Name: "F04"}}
		e.Reason = "edit first imported tag"
		return e
	}
	submit := func(e catalogTagEdit) catalogEditResult {
		return decodeTEST022Data[catalogEditResult](t, f.require(t, f.editor, "PUT", "/api/v1/tags/"+id, e, 202))
	}
	approve := func(e catalogEditResult, status int) {
		f.require(t, f.reviewer, "PATCH", "/api/v1/content-revisions/"+e.RevisionID, map[string]string{"status": "approved"}, status)
	}
	empty := fetch(0)
	if empty.MemberResourcePublicIDs == nil {
		t.Fatal("empty set was encoded as null")
	}
	emptyPending := submit(empty)
	f.execProject(t, `insert into tag_import_members(tag_snapshot_id,raw_member_id,ordinal,resource_id)select 'f04','test013:item'||i,i-9801,i from generate_series(9801,9802)i`)
	approve(emptyPending, 409)
	f.require(t, f.editor, "PUT", "/api/v1/tags/"+id, empty, 409)
	pending := submit(fetch(2))
	tx, err := f.db.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(f.ctx)
	if err = lockImportTagsTx(f.ctx, tx, version, nil); err != nil {
		t.Fatal(err)
	}
	second, err := f.db.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Rollback(f.ctx)
	if err = second.QueryRow(f.ctx, `select id from catalog_entities where id=9800 for update skip locked`).Scan(new(int64)); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("outgoing tag was not fenced: %v", err)
	}
	_ = second.Rollback(f.ctx)
	replacement := newExportID()
	if _, err = tx.Exec(f.ctx, `insert into catalog_import_revisions(id,mod_id,package_id,job_id,target_version_id,revision_no,status,minecraft_version,loader,exporter_version,source_namespace,previous_revision_id,baseline_captured)
 select $2,mod_id,package_id,job_id,target_version_id,2,'ready',minecraft_version,loader,exporter_version,source_namespace,id,true from catalog_import_revisions where id=$1`, revision, replacement); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(f.ctx, `insert into tag_import_snapshots(id,tag_id,revision_id)values('f04-next',9800,$1)`, replacement); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(f.ctx, `insert into tag_import_members(tag_snapshot_id,raw_member_id,ordinal,resource_id)select 'f04-next','test013:item'||i,i-9801,i from generate_series(9801,9803)i`); err != nil {
		t.Fatal(err)
	}
	if err = publishCatalogRevisionsTx(f.ctx, tx, []string{replacement}, version, false, f.userIDs[f.reviewer]); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(f.ctx); err != nil {
		t.Fatal(err)
	}
	approve(pending, 409)
	unchanged := fetch(3)
	approve(submit(unchanged), 200)
	fetch(3)
}

func TestF04SettingsCASAndPermissionCatalogIntegration(t *testing.T) {
	f := newTEST013Fixture(t)
	grantTEST044Permissions(t, f.ctx, f.db, f.userIDs[f.editor], "admin.config.read", "admin.config.write", "permission.write", "permission.read")
	f.execProject(t, "delete from system_settings where key=any($1)", []string{profileConfigSettingKey, permissionDefaultsSettingKey, reviewConfigSettingKey})
	for _, path := range []string{"config/profile", "permission-defaults", "config/reviews"} {
		t.Run(path, func(t *testing.T) {
			endpoint := "/api/v1/admin/" + path
			load := func() map[string]any {
				return decodeTEST022Data[map[string]any](t, f.require(t, f.editor, "GET", endpoint, nil, 200))
			}
			data := load()
			if data["revision"] != float64(0) {
				t.Fatal(data)
			}
			delete(data, "revision")
			data["expectedRevision"] = 0
			if path == "config/profile" {
				data["signatureMaxBytes"] = 200
			}
			if path == "config/reviews" {
				data["modEdit"] = false
			}
			f.require(t, f.editor, "PUT", endpoint, data, 200)
			first := load()
			if first["revision"] != float64(1) {
				t.Fatal(first)
			}
			if path == "config/reviews" {
				data["modEdit"] = true
			}
			if path == "config/profile" {
				data["signatureMaxBytes"] = 201
			}
			raw := f.require(t, f.editor, "PUT", endpoint, data, 409)
			if !strings.Contains(string(raw), "SETTINGS_CHANGED") || string(catalogJSON(load())) != string(catalogJSON(first)) {
				t.Fatal(string(raw))
			}
			data["expectedRevision"] = 1
			f.require(t, f.editor, "PUT", endpoint, data, 200)
			f.require(t, f.editor, "PUT", endpoint, data, 409)
			if load()["revision"] != float64(2) {
				t.Fatal("stale update advanced revision")
			}
		})
	}
	var logs int
	if err := f.db.QueryRow(f.ctx, `select count(*) from app_logs where action='settings.update' and actor_id=$1`, f.userIDs[f.editor]).Scan(&logs); err != nil || logs != 6 {
		t.Fatal("admin receipts", logs, err)
	}
	f.execProject(t, `alter table app_logs add constraint f04_reject_log check(action<>'settings.update') not valid`)
	f.require(t, f.editor, "PUT", "/api/v1/admin/config/profile", map[string]any{"expectedRevision": 2, "signatureMaxBytes": 222}, 503)
	var rev int
	if err := f.db.QueryRow(f.ctx, "select revision from system_settings where key=$1", profileConfigSettingKey).Scan(&rev); err != nil || rev != 2 {
		t.Fatal("log failure committed setting", rev, err)
	}
	overview := decodeTEST022Data[map[string]any](t, f.require(t, f.editor, "GET", "/api/v1/admin/config", nil, 200))
	if p, ok := overview["profile"].(map[string]any); !ok || p["revision"] != float64(2) {
		t.Fatal("profile overview missing revision", p)
	}
	path := "/api/v1/admin/permissions?limit=1"
	first := decodeTEST022Data[map[string]any](t, f.require(t, f.editor, "GET", path, nil, 200))
	if first["permissions"] == nil || first["hasMore"] != true {
		t.Fatal("missing first dictionary or cursor")
	}
	second := decodeTEST022Data[map[string]any](t, f.require(t, f.editor, "GET", path+"&cursor="+first["nextCursor"].(string)+"&permissionVersion="+first["permissionVersion"].(string), nil, 200))
	if second["permissions"] != nil || string(catalogJSON(first["roles"])) == string(catalogJSON(second["roles"])) {
		t.Fatal("duplicate role page or dictionary")
	}
}

func TestF04ReferencesAndSeedLeasesIntegration(t *testing.T) {
	f := newTEST013Fixture(t)
	f.execProject(t, `update mods set modrinth_project_id='f04provider' where id=$1`, f.modID)
	tx, err := f.db.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(f.ctx)
	a := modpackModPayload{Provider: "modrinth", ProviderProjectID: "f04provider", ProviderVersionID: "one", FileName: "only.jar"}
	b := a
	b.ModPublicID = f.modCode
	b.ModName = "conflict"
	for _, fn := range []func() error{func() error { return validateMemberTargets(f.ctx, tx, []modpackModPayload{a, b}) }, func() error { return syncModpackMembers(f.ctx, tx, 1, []modpackModPayload{a, b}) }} {
		var d duplicateMembers
		if err = fn(); !errors.As(err, &d) || len(d) != 2 || d[0] != 0 || d[1] != 1 {
			t.Fatal(d, err)
		}
	}
	b.FileName = "different.jar"
	if err = validateMemberTargets(f.ctx, tx, []modpackModPayload{a, b}); err != nil {
		t.Fatal(err)
	}
	for _, games := range [][]string{{"1.20", "1.21"}, {"1.21"}} {
		var mismatch bool
		if err = tx.QueryRow(f.ctx, `select `+importEnvironmentMismatchSQL("$1::text[]", "$2::text[]")+` from (values ('icons','1.20, 1.21','fabric, forge'))r(source_kind,minecraft_version,loader)`, games, []string{"fabric", "forge"}).Scan(&mismatch); err != nil || mismatch != (len(games) == 1) {
			t.Fatal(mismatch, err)
		}
	}
	if _, err = lookupRecipeParent(f.ctx, tx, 9999999, ""); !errors.Is(err, errCatalogEditorNotFound) {
		t.Fatal(err)
	}
	if err = validatePublicationVersions(f.ctx, tx, []string{"no-such-version"}, 500); !errors.Is(err, errUnknownMinecraftVersionCodes) {
		t.Fatal(err)
	}
	_ = tx.Rollback(f.ctx)
	if _, err = lookupRecipeParent(f.ctx, tx, 9999999, ""); catalogEditorHTTPStatus(err) != 503 {
		t.Fatal(err)
	}
	worker := SeedCrawlerWorker{server: &Server{db: f.db}}
	var run int64
	if err = f.db.QueryRow(f.ctx, `insert into seed_crawler_runs(status,attempts,lease_owner,lease_expires_at,type_results)
 values('running',5,'f04',now()+interval '1 minute',jsonb_build_object('mod',jsonb_build_object('nextRetryAt',now()+interval '1 hour'))) returning id`).Scan(&run); err != nil {
		t.Fatal(err)
	}
	if err = worker.failRunWithStats(f.ctx, run, "f04", errors.New("local cooldown"), []byte(`{"providerFailed":1,"providerDeferred":1}`)); err != nil {
		t.Fatal(err)
	}
	var valid bool
	if err = f.db.QueryRow(f.ctx, `select attempts=4 and status='pending' and next_attempt_at>=now()+interval '59 minutes' from seed_crawler_runs where id=$1`, run).Scan(&valid); err != nil || !valid {
		t.Fatal("charged local deferral", err)
	}
	f.execProject(t, `insert into seed_crawler_candidates(first_seen_run_id,last_seen_run_id,external_project_id,project_type,translation_source,translation_retry_at,status) values($1,$1,'f04pending','mod','{}','infinity','failed')`, run)
	grantTEST044Permissions(t, f.ctx, f.db, f.userIDs[f.editor], "seed_crawler.configure")
	prior, err := loadSeedConfig(f.ctx, f.db, "")
	if err != nil {
		t.Fatal(err)
	}
	cfg := prior.Config
	cfg.TargetLocales = []string{"en-US"}
	cfg.ProjectTypes = []string{"mod"}
	f.require(t, f.editor, "PUT", "/api/v1/admin/seed-crawler", cfg, 200)
	if err = f.db.QueryRow(f.ctx, "select translation_retry_at<=now() from seed_crawler_candidates where external_project_id='f04pending'").Scan(&valid); err != nil || !valid {
		t.Fatal("pinned candidate remained asleep", err)
	}
}

func TestF04LateProbeCannotFinishNewClaimIntegration(t *testing.T) {
	f := newTEST013Fixture(t)
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprint(fail), func(t *testing.T) {
			entered, release := make(chan struct{}), make(chan struct{})
			p := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				close(entered)
				<-release
				if fail {
					w.WriteHeader(500)
				} else {
					fmt.Fprint(w, `{"total_hits":10}`)
				}
			}))
			defer p.Close()
			cfg := defaultModImportConfig()
			cfg.Modrinth.BaseURL = p.URL
			key := projectFileProviderCacheKey("modrinth", "seed-count", "mod", cfg)
			done := make(chan error, 1)
			go func() { _, err := seedSearchProbe(f.ctx, f.db, p.Client(), cfg, "mod", nil); done <- err }()
			select {
			case <-entered:
			case err := <-done:
				t.Fatal(err)
			case <-time.After(5 * time.Second):
				close(release)
				t.Fatal("no provider call")
			}
			_, err := f.db.Exec(f.ctx, `update seed_probe_cache set valid_until=now()+interval '1 hour' where cache_key=$1`, key)
			close(release)
			if err != nil {
				t.Fatal(err)
			}
			if e := <-done; (e != nil) != fail {
				t.Fatal(e)
			}
			var valid bool
			if err = f.db.QueryRow(f.ctx, `select total=-1 and valid_until>now()+interval '50 minutes' from seed_probe_cache where cache_key=$1`, key).Scan(&valid); err != nil || !valid {
				t.Fatal("late probe affected successor", err)
			}
		})
	}
}

func TestF04PagedResourcesAndBlueprintIntegration(t *testing.T) {
	f := newTEST013Fixture(t)
	version := f.version(t, f.editor, "test013-mod", "first")
	section := f.section(t, version.PublicID, f.builtin(t, "advancement"))
	res := f.resource(t, version.PublicID, section.PublicID, "test013:reference", "minecraft.advancement", "advancement", map[string]any{})
	f.review(t, res, f.editor, "approved")
	f.version(t, f.editor, "test013-mod", "second")
	path := "/api/v1/mods/test013-mod/content-resources/" + res.PublicID + "?limit=1&version=" + version.PublicID
	var page struct {
		NextCursor        string
		Versions, Details []map[string]any
	}
	raw := f.require(t, "", "GET", path, nil, 200)
	var wrap struct{ Data json.RawMessage }
	if json.Unmarshal(raw, &wrap) != nil || json.Unmarshal(wrap.Data, &page) != nil || page.NextCursor == "" || len(page.Versions) != 1 || len(page.Details) != 1 || page.Details[0]["versionPublicId"] != version.PublicID {
		t.Fatal(string(raw))
	}
	f.require(t, "", "GET", path+"&cursor="+url.QueryEscape(page.NextCursor), nil, 200)
	f.require(t, "", "GET", strings.Replace(path, version.PublicID, "missing00", 1), nil, 404)
	var bp string
	if err := f.db.QueryRow(f.ctx, `insert into blueprints(owner_id,title,source_format,status,review_status) values($1,'before','nbt','ready','approved') returning public_id`, f.userIDs[f.editor]).Scan(&bp); err != nil {
		t.Fatal(err)
	}
	f.execProject(t, `insert into blueprint_materials(blueprint_id,block_state,block_id,block_count) select b.id,'state'||i,'minecraft:stone',i from blueprints b cross join generate_series(1,8192)i where b.public_id=$1`, bp)
	path = "/api/v1/blueprints/" + bp
	for _, offset := range []int{0, 8189} {
		raw = f.require(t, "", "GET", fmt.Sprintf("%s?materialLimit=3&materialOffset=%d", path, offset), nil, 200)
		v := decodeTEST022Data[map[string]any](t, raw)
		if len(v["materials"].([]any)) != 3 || v["materialCount"] != float64(8192) || v["materialsHasMore"] != (offset == 0) || len(raw) > maxCatalogResponseBytes {
			t.Fatal(string(raw))
		}
		t.Logf("8192 states, offset %d, encoded bytes %d", offset, len(raw))
	}
	f.require(t, f.editor, "PUT", path, map[string]string{"title": "stale", "baseRevisionId": "notmybase"}, 409)
	f.require(t, f.editor, "PUT", path, map[string]string{"title": "missing"}, 409)
	f.execProject(t, `update blueprints set source_format='schematic' where public_id=$1`, bp)
	f.require(t, f.editor, "POST", path+"/convert", map[string]string{"format": "schem"}, 422)
}

func TestF04TranslationLockedCacheAndSourceIntegration(t *testing.T) {
	fixture := newAuditCatalogTranslationFixture(t)
	f := fixture.f
	e, err := fixture.api.loadCatalogLocalizationDescriptors(f.ctx, f.modCode)
	if err != nil {
		t.Fatal(err)
	}
	source := e.Localizations["en-US"]
	if source.ContentMarkdown != "" {
		t.Fatal("descriptors included source body")
	}
	source.ContentMarkdown = "Source body"
	f.execProject(t, `insert into content_localizations(subject_type,subject_id,locale,name,summary,content_markdown,provenance,review_status) values('mod',$1,'zh-CN','ready','summary','selected','human','approved')`, f.modID)
	got, err := fixture.api.enqueueCatalogContentTranslation(f.ctx, e, source, "zh-CN", f.userIDs[f.editor], 100000)
	if err != nil || got.CachedLocalization == nil || got.CachedLocalization.ContentMarkdown != "selected" {
		t.Fatal(got, err)
	}
	source.RevisionNo++
	if _, err = fixture.api.enqueueCatalogContentTranslation(f.ctx, e, source, "fr-FR", f.userIDs[f.editor], 100000); !errors.Is(err, errTranslationSourceChanged) {
		t.Fatal(err)
	}
	var n int
	if err = f.db.QueryRow(f.ctx, "select count(*) from ai_tasks where created_by=$1", f.userIDs[f.editor]).Scan(&n); err != nil || n != 0 {
		t.Fatal(n, err)
	}
}

func TestF04ChangelogCheckpointReplayIntegration(t *testing.T) {
	f := newTEST017Fixture(t)
	_, worker, job, item := f.managed(t, false)
	job.Next = &automationCheckpoint{}
	job.ExternalID = "synthetic"
	job.Kind = "changelog"
	job.LeaseOwner = "f04-owner"
	f.execProject(t, `insert into project_external_sources(project_route_id,source_type,external_project_id,external_project_url,verified_at) values($1,'modrinth','synthetic','https://modrinth.com/mod/synthetic',now())`, job.RouteID)
	if err := f.db.QueryRow(f.ctx, `insert into project_auto_update_settings(project_route_id,update_kind,source_type,interval_code,enabled)values($1,'changelog','modrinth','week',true) returning id`, job.RouteID).Scan(&job.SettingID); err != nil {
		t.Fatal(err)
	}
	if err := f.db.QueryRow(f.ctx, `insert into project_auto_update_runs(setting_id,status,lease_owner,lease_expires_at,attempts)values($1,'running',$2,now()+interval '10 minutes',1) returning id`, job.SettingID, job.LeaseOwner).Scan(&job.RunID); err != nil {
		t.Fatal(err)
	}
	item.ID = "new-1"
	failed := item
	failed.ID = "fetch-later"
	failed.Issue = "changelog fetch failed"
	invalid := item
	invalid.ID = "bad-date"
	invalid.PublishedAt = time.Time{}
	counts, err := worker.syncChangelogs(f.ctx, job, []projectAutomationRelease{item, failed, invalid})
	if err != nil || counts["created"] != 1 || counts["partial"] != true || len(counts["failedReleaseIds"].([]string)) != 1 || len(counts["releaseIssues"].(map[string]string)) != 2 {
		t.Fatal(counts, err)
	}
	if err = f.db.QueryRow(f.ctx, `select checkpoint from project_auto_update_runs where id=$1`, job.RunID).Scan(&job.Checkpoint); err != nil {
		t.Fatal(err)
	}
	failed.Issue = ""
	counts, err = worker.syncChangelogs(f.ctx, job, []projectAutomationRelease{item, failed})
	if err != nil || counts["created"] != 2 || counts["unchanged"] != 0 || counts["partial"] != false {
		t.Fatal(counts, err)
	}
}

func TestF04BlocksAndHeadIntegration(t *testing.T) {
	f := newTEST013Fixture(t)
	path := "/api/v1/users/me/blocks?pageSize=1"
	f.execProject(t, `insert into user_blocks(blocker_id,blocked_id,created_at)select $1,i,now() from unnest($2::bigint[])i`, f.userIDs[f.editor], []int64{f.userIDs[f.denied], f.userIDs[f.otherEditor]})
	first := decodeTEST022Data[map[string]any](t, f.require(t, f.editor, "GET", path, nil, 200))
	f.execProject(t, `insert into user_blocks(blocker_id,blocked_id)values($1,$2)`, f.userIDs[f.editor], f.userIDs[f.reviewer])
	next := decodeTEST022Data[map[string]any](t, f.require(t, f.editor, "GET", path+"&cursor="+url.QueryEscape(first["nextCursor"].(string)), nil, 200))
	if string(catalogJSON(first["items"])) == string(catalogJSON(next["items"])) || next["hasMore"] != false {
		t.Fatal(first, next)
	}
	for _, path := range []string{"/api/v1/users/me/content-languages", "/api/v1/comments/999999999/watch", "/api/v1/realtime/events"} {
		ctx, cancel := context.WithTimeout(f.ctx, 3*time.Second)
		req, _ := http.NewRequestWithContext(ctx, "HEAD", f.origin.URL+path, nil)
		req.Header.Set("Authorization", "Bearer "+f.editor)
		res, err := f.origin.Client().Do(req)
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		res.Body.Close()
		cancel()
		want := 200
		if !strings.Contains(path, "events") {
			get, _ := http.NewRequestWithContext(f.ctx, "GET", f.origin.URL+path, nil)
			get.Header = req.Header.Clone()
			response, err := f.origin.Client().Do(get)
			if err != nil {
				t.Fatal(err)
			}
			response.Body.Close()
			want = response.StatusCode
			if response.Header.Get("Content-Type") != res.Header.Get("Content-Type") {
				t.Fatal("inconsistent content type", path)
			}
		}
		if res.StatusCode != want {
			t.Fatal(path, res.StatusCode)
		}
	}
}

func TestF04CapturedImportComparisonIntegration(t *testing.T) {
	f, base := newModExportPaginationFixture(t, "captured")
	pending, live := newExportID(), newExportID()
	f.execProject(t, `update catalog_import_revisions set is_active=false,status='superseded',activated_at=now()-interval '1 day',retired_at=now() where id=$1`, base)
	f.execProject(t, `insert into catalog_import_revisions(id,mod_id,package_id,job_id,target_version_id,revision_no,status,minecraft_version,loader,exporter_version,source_namespace,is_active,previous_revision_id,baseline_captured,activated_at)
 select v.id,r.mod_id,r.package_id,r.job_id,r.target_version_id,v.n,'ready',r.minecraft_version,r.loader,r.exporter_version,r.source_namespace,v.n=3,r.id,true,case when v.n=3 then now() end
 from catalog_import_revisions r cross join (values($2::text,2),($3::text,3)) v(id,n) where r.id=$1`, base, pending, live)
	raw := f.require(t, f.reviewer, "GET", "/api/v1/export-revisions/"+pending, nil, 200)
	v := decodeTEST022Data[map[string]any](t, raw)
	if v["previousRevisionId"] != base || v["capturedRevisionId"] != base || v["currentRevisionId"] != live || v["stale"] != true || v["canApprove"] != false || v["canReject"] != true {
		t.Fatal(string(raw))
	}
}

func TestF04VersionFenceAndTemplatesIntegration(t *testing.T) {
	f := newTEST013Fixture(t)
	grantTEST044Permissions(t, f.ctx, f.db, f.userIDs[f.reviewer], "server.review")
	var id string
	var version int64
	if err := f.db.QueryRow(f.ctx, `insert into minecraft_servers(slug,address,normalized_address,handshake_host,connect_host,connect_port,name,minecraft_versions,primary_tag,submitted_by)
 values('f04-server','test.invalid','test.invalid','test.invalid','test.invalid',25565,'fixture',array['removed-code'],'survival',$1) returning public_id,profile_version`, f.userIDs[f.editor]).Scan(&id, &version); err != nil {
		t.Fatal(err)
	}
	f.require(t, f.reviewer, "PATCH", "/api/v1/admin/server-reviews/"+id, map[string]any{"status": "approved", "profileVersion": version}, 409)
	var pending bool
	if err := f.db.QueryRow(f.ctx, "select review_status='pending' from minecraft_servers where public_id=$1", id).Scan(&pending); err != nil || !pending {
		t.Fatal(err)
	}
	f.execProject(t, `insert into catalog_entities(id,identity_key,entity_type,status)values(9000,'f04-type','recipe_type','active'),(9004,'f04-recipe','recipe','active');
 insert into recipe_types(entity_id,canonical_id)values(9000,'f04:craft');
 insert into catalog_entities(id,identity_key,entity_type,status)select i,'f04-key'||i,'recipe_template','active' from generate_series(9001,9003)i;
 insert into recipe_layout_templates(entity_id,recipe_type_id,template_key,canvas_width,canvas_height)select i,9000,'k'||i,32,32 from generate_series(9001,9003)i;
 insert into recipe_template_slots(identity_key,template_id,slot_key,role,ordinal,x,y,width,height)select 'f04-slot'||i,i,'out','output',1,0,0,4,4 from generate_series(9001,9003)i`)
	var parent, recipe string
	if err := f.db.QueryRow(f.ctx, "select a.public_id,b.public_id from catalog_entities a,catalog_entities b where a.id=9000 and b.id=9004").Scan(&parent, &recipe); err != nil {
		t.Fatal(err)
	}
	path := "/api/v1/recipe-types/" + parent + "/templates?limit=2"
	first := decodeTEST022Data[map[string]any](t, f.require(t, "", "GET", path, nil, 200))
	if first["hasMore"] != true || len(first["items"].([]any)) != 2 {
		t.Fatal(first)
	}
	next := decodeTEST022Data[map[string]any](t, f.require(t, "", "GET", path+"&cursor="+url.QueryEscape(first["nextCursor"].(string)), nil, 200))
	last := next["items"].([]any)[0].(map[string]any)
	if last["templateKey"] != "k9003" || last["slotCount"] != float64(1) || last["importMetadata"] != nil {
		t.Fatal(last)
	}
	tx, err := f.db.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(f.ctx)
	snap := catalogEditorSnapshot{Kind: "recipe", Operation: "edit", PublicID: recipe, ParentPublicID: parent, Recipe: &catalogRecipeEdit{ApplicableVersionIDs: &[]string{"removed-code"}}}
	if err = publishCatalogEditorSnapshotTx(f.ctx, tx, 12345, catalogJSON(snap), f.userIDs[f.reviewer]); !errors.Is(err, errCatalogEditorConflict) || !errors.Is(err, errUnknownMinecraftVersionCodes) {
		t.Fatal(err)
	}
}

func TestF04PartialMeteringKeepsFullReservationIntegration(t *testing.T) {
	db := oct02AITestPool(t)
	worker := NewAIWorker(db, nil, "")
	ctx := t.Context()
	prepared := preparedAITask{provider: aiProviderConfig{Code: "fixture"}, model: aiModelConfig{Model: "fixture", InputPricePerMillion: 2}, reservationTokens: 100}
	id, b, err := worker.reserveProviderRequestBudget(ctx, prepared)
	if err != nil {
		t.Fatal(err)
	}
	if err = worker.settleProviderRequestBudget(ctx, id, b, reportedAIUsage(new(int64(7)), nil)); err != nil {
		t.Fatal(err)
	}
	var stored aiRequestBudget
	if err = db.QueryRow(ctx, "select payload from ai_task_logs where id=$1", id).Scan(&stored); err != nil || stored.ReservedTokens != 100 || stored.Anomaly != "missing_output_tokens" || stored.State != "usage_unknown" {
		t.Fatal(err, stored)
	}
	var n int
	if err = db.QueryRow(ctx, "select count(*) from ai_quota_periods where tokens=100").Scan(&n); err != nil || n != 9 {
		t.Fatal(n, err)
	}
	id, b, err = worker.reserveProviderRequestBudget(ctx, prepared)
	if err != nil {
		t.Fatal(err)
	}
	if err = worker.settleProviderRequestBudget(ctx, id, b, reportedAIUsage(new(int64(7)), new(int64(0)))); err != nil {
		t.Fatal(err)
	}
	if err = db.QueryRow(ctx, "select count(*) from ai_quota_periods where tokens=107").Scan(&n); err != nil || n != 9 {
		t.Fatal(n, err)
	}
}

func TestF04RenameConflictLeavesProposalReviewableIntegration(t *testing.T) {
	f := newTEST013Fixture(t)
	grantTEST044Permissions(t, f.ctx, f.db, f.userIDs[f.editor], "project.create.*")
	snap := test014Snapshot(f, "map", "f04-old", "First name", "1.20.1")
	created := test014Create(t, f, snap)
	test014Approve(t, f, created.SubmissionRevisionID, f.editor)
	grantTEST044Permissions(t, f.ctx, f.db, f.userIDs[f.editor], "project.edit."+created.PublicID)
	path := "/api/v1/content-projects/map/f04-old"
	original := decodeTEST022Data[simpleProjectResponse](t, f.require(t, "", "GET", path, nil, 200))
	edit := original.simpleProjectSnapshot
	edit.SiteID = "f04-new"
	raw := f.require(t, f.editor, "PUT", path, map[string]any{"snapshot": edit, "baseRevisionId": original.PublishedRevisionID, "changeReason": "Rename"}, 201)
	proposed := decodeTEST022Data[struct{ ID string }](t, raw)
	f.execProject(t, `insert into simple_projects(project_type,slug,primary_name)values('map','f04-new','Other project')`)
	review := "/api/v1/content-revisions/" + proposed.ID
	raw = f.require(t, f.reviewer, "PATCH", review, map[string]string{"status": "approved"}, 409)
	if !strings.Contains(string(raw), "PROJECT_SLUG_TAKEN") {
		t.Fatal(string(raw))
	}
	f.require(t, "", "GET", path, nil, 200)
	f.require(t, f.reviewer, "PATCH", review, map[string]string{"status": "rejected", "note": "choose another slug"}, 200)
}
