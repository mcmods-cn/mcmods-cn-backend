package httpapi

import (
	"errors"
	"fmt"
	"image/color"
	"net/url"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

func TestW11StagingAndApprovalIntegration(t *testing.T) {
	f := newAuditFixGRFixture(t)
	job, rev := f.imported(t, recipeObservationPackage(t, false))
	if f.number(t, `select count(*) from game_resources where resolved or owner_mod_id is not null`) != 0 || f.number(t, `select count(*) from game_resource_aliases`) != 0 || f.number(t, `select count(*) from recipes where semantic_fingerprint<>''`) != 0 || f.number(t, `select count(*) from recipe_import_snapshots where revision_id=$1 and semantic_fingerprint<>''`, rev) != 1 {
		t.Fatal("unapproved observations mutated global facts")
	}
	patch := "/api/v1/admin/export-revisions/" + rev + "/activate"
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := f.db.Exec(f.ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`update mod_content_versions set minecraft_versions=array['1.21'] where id=$1`, f.versionID)
	f.require(t, f.reviewer, "PATCH", patch, map[string]string{"status": "approved"}, 409)
	exec(`update mod_content_versions set minecraft_versions=array['1.20.1'] where id=$1`, f.versionID)
	exec(`insert into mods(project_code,slug,primary_name,review_status) values('w11other1','w11-other','other','approved')`)
	exec(`insert into mod_resource_bindings(resource_id,mod_id) select s.resource_id,m.id from resource_import_snapshots s cross join mods m where s.revision_id=$1 and m.slug='w11-other'`, rev)
	f.require(t, f.reviewer, "PATCH", patch, map[string]string{"status": "approved"}, 409)
	if f.number(t, `select count(*) from mod_resource_version_details where version_id=$1`, f.versionID) != 0 {
		t.Fatal("foreign binding projected")
	}
	exec(`delete from mod_resource_bindings where mod_id=(select id from mods where slug='w11-other')`)
	f.reviewGR(t, rev, "approved")
	if f.number(t, `select count(*) from game_resources where resolved and owner_mod_id=$1`, f.modID) != 1 {
		t.Fatal("resource was not promoted")
	}
	var before, after string
	if err := f.db.QueryRow(f.ctx, `select import_generation from mod_resource_version_details where version_id=$1`, f.versionID).Scan(&before); err != nil || before == "" {
		t.Fatal("missing import baseline", err)
	}
	exec(`update mod_resource_version_details set definition=definition||'{"changed":true}' where version_id=$1`, f.versionID)
	if err := f.db.QueryRow(f.ctx, `select import_generation from mod_resource_version_details where version_id=$1`, f.versionID).Scan(&after); err != nil || before == after {
		t.Fatal("baseline failed to advance", err)
	}
	var resource string
	if err := f.db.QueryRow(f.ctx, `select entity.public_id from catalog_entities entity join mod_resource_version_details d on d.resource_id=entity.id where d.version_id=$1`, f.versionID).Scan(&resource); err != nil {
		t.Fatal(err)
	}
	check := func(generation string) error {
		return pgx.BeginFunc(f.ctx, f.db, func(tx pgx.Tx) error {
			_, err := publishedModContentRevisionTx(f.ctx, tx, modContentSnapshot{Kind: "resource", ModID: f.modID, PublicID: resource, Resource: &modContentResourceEdit{VersionPublicID: f.versionPublic, BaseImportGeneration: generation}})
			return err
		})
	}
	if !errors.Is(check(before), errCatalogEditorConflict) || check(after) != nil {
		t.Fatal("stale edit accepted or current edit rejected")
	}
	state, err := f.server.modExportJobByID(f.ctx, job, f.modID)
	if err != nil || state.ReviewStatus != "published" || state.ReviewRequired {
		t.Fatal("review state", err)
	}
	f.reviewGR(t, rev, "approved")
	if f.number(t, `select count(*) from nats_outbox where payload->>'templateKey'='mod_import_review' and payload->'data'->>'jobId'=$1`, job) != 1 {
		t.Fatal("review receipt duplicated or lost")
	}
}

func TestW11SharedSourceAndMediaIntegration(t *testing.T) {
	f := newAuditFixGRFixture(t)
	const path = "assets/example/textures/block/x.png"
	file := f.upload(t, auditFixGRZip(t, map[string]string{path: string(auditGeometryPNG(t, 8, 8, color.NRGBA{A: 255})), "translations/en_us.json": `{"item.example.test":"Name"}`}))
	a := f.job(t, file)
	b := decodeTEST022Data[modExportJobResponse](t, f.require(t, f.editor, "POST", "/api/v1/mods/audit-gr-"+f.modCode+"/export-imports", map[string]any{"ossFileId": file, "targetVersionPublicId": f.versionPublic, "overwriteExistingImportData": true}, 202))
	if a.ID == b.ID || a.PackageID != b.PackageID {
		t.Fatal("expected two consumers")
	}
	for i, j := range []modExportJobResponse{a, b} {
		if err := f.server.importMCModsExportJob(f.ctx, j.ID); err != nil {
			t.Fatal(err)
		}
		var stage, status string
		if err := f.db.QueryRow(f.ctx, `select j.status,f.status from catalog_import_jobs j join catalog_import_packages p on p.id=j.package_id join oss_files f on f.id=p.archive_file_id where j.id=$1`, j.ID).Scan(&stage, &status); err != nil || stage != "ready" || (i == 0) != (status == "active") {
			t.Fatalf("consumer %d: %s %s %v", i, stage, status, err)
		}
	}
	if f.number(t, `select count(*) from catalog_import_job_artifacts where job_id=any($1) and status='active'`, []string{a.ID, b.ID}) != 2 {
		t.Fatal("batch registration or media reuse failed")
	}
	var rev string
	if err := f.db.QueryRow(f.ctx, `select id from catalog_import_revisions where job_id=$1`, b.ID).Scan(&rev); err != nil {
		t.Fatal(err)
	}
	base := "/api/v1/export-revisions/" + rev + "/assets/content?path=" + url.QueryEscape(path)
	f.require(t, f.reviewer, "GET", base+"&proxy=renderer", nil, 200)
	dict, err := f.server.loadExportLocaleBundle(f.ctx, rev, "en-US")
	if err != nil || dict["item.example.test"] != "Name" {
		t.Fatal("cold dictionary", err)
	}
	if _, err = f.db.Exec(f.ctx, `update oss_files set scan_status='pending' where id in (select oss_file_id from catalog_import_media where revision_id=$1)`, rev); err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{"", "&proxy=renderer"} {
		f.require(t, f.reviewer, "GET", base+suffix, nil, 404)
	}
	if got, err := f.server.loadExportLocaleBundle(f.ctx, rev, "en-US"); err != nil || len(got) > 0 {
		t.Fatal("revoked dictionary cache")
	}
	var cursor string
	total := 0
	for range 20 {
		report, err := DiagnoseImportPrivacy(f.ctx, f.db, rev, 1, cursor)
		if err != nil || report.Scanned > 1 {
			t.Fatal(err)
		}
		total += report.Scanned
		if !report.Truncated {
			break
		}
		if report.NextCursor == "" || report.NextCursor == cursor {
			t.Fatal("diagnostic made no progress")
		}
		cursor = report.NextCursor
	}
	all, err := DiagnoseImportPrivacy(f.ctx, f.db, rev, 1000)
	if err != nil || total != all.Scanned || total < 2 {
		t.Fatalf("diagnostic %d/%d: %v", total, all.Scanned, err)
	}
	if _, err = DiagnoseImportPrivacy(f.ctx, f.db, "another", 1, cursor); err == nil {
		t.Fatal("cursor reused in another scope")
	}
	var first string
	if err := f.db.QueryRow(f.ctx, `select id from catalog_import_revisions where job_id=$1`, a.ID).Scan(&first); err != nil {
		t.Fatal(err)
	}
	// The retirement trigger preserves the first timestamp. Seed the
	// historical dates before review makes retirement final.
	if _, err = f.db.Exec(f.ctx, `update catalog_import_revisions set retired_at=now()-interval '31 days' where id in ($1,$2)`, first, rev); err != nil {
		t.Fatal(err)
	}
	f.reviewGR(t, first, "rejected")
	f.reviewGR(t, rev, "rejected")
	if _, err = f.db.Exec(f.ctx, `update catalog_import_revisions set retain_media=(id=$1)`, rev); err != nil {
		t.Fatal(err)
	}
	retire := func() {
		conn, err := f.db.Acquire(f.ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Release()
		if err := f.server.retireCatalogMedia(f.ctx, conn); err != nil {
			t.Fatal(err)
		}
	}
	retire()
	if f.number(t, `select count(*) from catalog_import_media where revision_id=$1`, first) != 0 || f.number(t, `select count(*) from catalog_import_media where revision_id=$1`, rev) != 2 {
		t.Fatal("retention hold violated")
	}
	if _, err = f.db.Exec(f.ctx, `update catalog_import_revisions set retain_media=false`); err != nil {
		t.Fatal(err)
	}
	retire()
	if f.number(t, `select count(*) from catalog_import_job_artifacts a join oss_files f on f.id=a.oss_file_id where a.status='abandoned' and f.status='deleted'`) != 2 {
		t.Fatal("retired object leak")
	}
}

func TestW11ConcurrentRevisionsTagsAndMetadataIntegration(t *testing.T) {
	f := newAuditFixGRFixture(t)
	pool := auditImportReviewPool(t, f, nil)
	job := f.job(t, f.upload(t, auditFixGRZip(t, nil)))
	result := make(chan error, 2)
	start := make(chan struct{})
	for i := range 2 {
		go func() {
			<-start
			result <- pgx.BeginFunc(f.ctx, pool, func(tx pgx.Tx) error {
				ns := []string{"other", "example"}
				if i == 1 {
					ns = []string{"example", "other"}
				}
				ids := map[string]string{}
				if err := allocateImportRevisions(f.ctx, tx, f.modID, f.versionID, job.PackageID, job.ID, fmt.Sprintf("token%d", i), "mcmods_exporter", catalogImportMetadata{MinecraftVersion: fmt.Sprintf("1.20.%d", i+1), Loader: "forge", Namespaces: ns}, nil, ids); err != nil {
					return err
				}
				rows, count, err := decodeExportTags(ids, []byte(`{"registries":[{"registry":"minecraft:item","tags":[{"id":"c:shared","values":["example:a","other:b"]}]}]}`))
				if err != nil {
					return err
				}
				return persistExportTags(f.ctx, tx, nil, rows, count)
			})
		}()
	}
	close(start)
	for range 2 {
		if err := <-result; err != nil {
			t.Fatal(err)
		}
	}
	if f.number(t, `select count(*) from tag_import_snapshots`) != 4 || f.number(t, `select count(*) from catalog_tags`) != 1 || f.number(t, `select count(*) from catalog_import_revisions where revision_no=2`) != 2 {
		t.Fatal("incorrect namespace allocation or tag identity")
	}
	ids := make(chan string, 2)
	for range 2 {
		go func() {
			var id string
			err := pgx.BeginFunc(f.ctx, pool, func(tx pgx.Tx) error {
				item, _, err := reserveMetadataImport(f.ctx, tx, f.userIDs[f.editor], "mod", "modrinth", "https://modrinth.com/mod/example")
				id = item.ID
				return err
			})
			result <- err
			ids <- id
		}()
	}
	for range 2 {
		if err := <-result; err != nil {
			t.Fatal(err)
		}
	}
	first := <-ids
	if first == "" || first != <-ids {
		t.Fatal("duplicate metadata jobs")
	}
	if _, err := f.db.Exec(f.ctx, `update mod_metadata_import_jobs set status='completed',finished_at=now()-interval '31 days',result='{}' where public_id=$1`, first); err != nil {
		t.Fatal(err)
	}
	if err := pgx.BeginFunc(f.ctx, pool, func(tx pgx.Tx) error { return expireMetadataJobs(f.ctx, tx) }); err != nil {
		t.Fatal(err)
	}
	if f.number(t, `select count(*) from mod_metadata_import_jobs where public_id=$1 and result is null`, first) != 1 {
		t.Fatal("result retention")
	}
}

func TestW11ConfirmationReusesSourceIntegration(t *testing.T) {
	f := newAuditFixGRFixture(t)
	if _, err := f.db.Exec(f.ctx, `update mod_identifiers set identifier='other' where mod_id=$1`, f.modID); err != nil {
		t.Fatal(err)
	}
	raw := auditFixGRZip(t, nil)
	job := f.job(t, f.upload(t, raw))
	t.Cleanup(func() {
		if a := takeCatalogSource(job.ID); a != nil {
			a.close()
		}
	})
	if err := f.server.importMCModsExportJob(f.ctx, job.ID); err != nil {
		t.Fatal(err)
	}
	paused, err := f.server.modExportJobByID(f.ctx, job.ID, f.modID)
	if err != nil || paused.Status != "confirmation_required" || paused.ConfirmationExpiresAt == nil {
		t.Fatalf("confirmation: %v %v", paused, err)
	}
	// A second provider read cannot succeed after this point.
	f.objectMu.Lock()
	clear(f.objects)
	f.objectMu.Unlock()
	base := "/api/v1/mods/audit-gr-" + f.modCode + "/export-imports/" + job.ID + "/confirm-modid"
	f.require(t, f.editor, "POST", base, map[string]any{"confirmModidMismatch": true, "analysisHash": strings.Repeat("b", 64)}, 409)
	f.require(t, f.editor, "POST", base, map[string]any{"confirmModidMismatch": true, "analysisHash": paused.MODIDAnalysisHash}, 202)
	if err = f.server.importMCModsExportJob(f.ctx, job.ID); err != nil {
		t.Fatal(err)
	}
	ready, err := f.server.modExportJobByID(f.ctx, job.ID, f.modID)
	if err != nil || ready.Status != "ready" || !ready.ReviewRequired {
		t.Fatalf("verified source was not reused: %+v %v", ready, err)
	}
	if a := takeCatalogSource(job.ID); a != nil {
		a.close()
		t.Fatal("verified source leaked")
	}
}
