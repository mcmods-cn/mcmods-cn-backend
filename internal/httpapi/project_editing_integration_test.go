package httpapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

func (f test013Fixture) execProject(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := f.db.Exec(f.ctx, sql, args...); err != nil {
		t.Fatalf("execute %.70s: %v", sql, err)
	}
}

func TestW10CatalogCardsAndPairedFiltersIntegration(t *testing.T) {
	f := newTEST013Fixture(t)
	f.execProject(t, `update mods set body_markdown=repeat('expense-marker',10000),summary='w10summary' where id=$1`, f.modID)
	f.execProject(t, `insert into mod_loader_compatibilities(mod_id,loader,minecraft_version) values($1,'fabric','1.20.4')`, f.modID)
	f.execProject(t, `insert into content_subjects(subject_type,subject_id)values('mod',$1) on conflict do nothing`, f.modID)
	f.execProject(t, `insert into content_localizations(subject_type,subject_id,locale,name)values('mod',$1,'ja-JP','translatedneedle')`, f.modID)
	f.execProject(t, `insert into modpacks(slug,primary_name,review_status)values('w10-pack','w10 pack','approved');
 insert into modpack_loader_compatibilities(modpack_id,loader,minecraft_version)
 select id,loader,mc from modpacks cross join (values ('neoforge','1.21.1'),('fabric','1.20.4')) t(loader,mc) where slug='w10-pack'`)
	f.execProject(t, `insert into content_subjects(subject_type,subject_id)select 'modpack',id from modpacks where slug='w10-pack' on conflict do nothing;
	insert into content_localizations(subject_type,subject_id,locale,name)select 'modpack',id,'ja-JP','translatedneedle' from modpacks where slug='w10-pack'`)
	type page struct {
		Items []map[string]any
		Total int
	}
	get := func(path string) page {
		raw := f.require(t, "", "GET", "/api/v1/"+path, nil, 200)
		if bytes.Contains(raw, []byte("bodyMarkdown")) || bytes.Contains(raw, []byte("expense-marker")) || bytes.Contains(raw, []byte(`"links"`)) {
			t.Fatalf("detail in %s", path)
		}
		return decodeTEST022Data[page](t, raw)
	}
	for _, kind := range []string{"mods", "modpacks"} {
		for query, want := range map[string]int{"version=1.21.1&loader=fabric": 0, "version=1.21.1,1.20.4&loader=fabric&versionMode=all": 0, "version=1.21.1,1.20.4&loader=fabric&versionMode=any": 1, "version=1.20.4&loader=fabric": 1, "loader=fabric": 1, "loader=Fabric&version=1.20.4&q=translatedneedle": 1, "loader=Fabric&q=%25": 0} {
			if got := get(kind + "?" + query); got.Total != want || len(got.Items) != want {
				t.Errorf("%s %s: %+v", kind, query, got)
			}
		}
	}
	for _, q := range []string{"translatedneedle", "w10summary"} {
		if got := get("mods?loader=fabric&q=" + q); got.Total != 1 {
			t.Errorf("search %s: %+v", q, got)
		}
	}
	f.execProject(t, `insert into mods(project_code,slug,primary_name,review_status) select 'p'||lpad(i::text,8,'0'),'sample-'||i,'Example','approved' from generate_series(1,28)i`)
	if got := get("mods"); len(got.Items) != 24 || got.Total != 30 {
		t.Fatalf("default heat page: %d of %d", len(got.Items), got.Total)
	}
}

func TestW10MemberEvidenceAndAssociationDeltasIntegration(t *testing.T) {
	f := newTEST013Fixture(t)
	ctx := f.ctx
	tx, err := f.db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	var pack int64
	if err = tx.QueryRow(ctx, `insert into modpacks(slug,primary_name)values('reference-pack','References') returning id`).Scan(&pack); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `update mods set modrinth_project_id='pRemote' where id=$1`, f.modID); err != nil {
		t.Fatal(err)
	}
	// Replaying metadata must retain the physical rows. A later subtraction
	// must not affect another project with the same tag.
	if _, err = tx.Exec(ctx, `insert into mod_tags(mod_id,tag) values($1,'automation')`, f.otherModID); err != nil {
		t.Fatal(err)
	}
	var physical string
	for i, tags := range [][]string{{"automation", "logistics"}, {"automation", "logistics"}, {"logistics"}} {
		if err = syncProjectMetadata(ctx, tx, "mod", f.modID, []modLinkPayload{{Type: "wiki", URL: "https://example.org"}}, tags, []modLoaderCompatibilityPayload{{Loader: "Forge", Versions: []string{"1.21.1"}}}); err != nil {
			t.Fatal(err)
		}
		var current string
		var count int
		if err = tx.QueryRow(ctx, `select l.ctid::text||c.ctid::text||t.ctid::text,(select count(*) from mod_tags where mod_id in ($1,$2) and tag='automation')
		 from mod_links l join mod_loader_compatibilities c using(mod_id) join mod_tags t using(mod_id) where l.mod_id=$1 and c.loader='Forge' and t.tag='logistics'`, f.modID, f.otherModID).Scan(&current, &count); err != nil || i > 0 && physical != current || count != 2-i/2 {
			t.Fatalf("metadata iteration %d: %q %q count=%d %v", i, physical, current, count, err)
		}
		physical = current
	}
	groups := []modRelationshipGroupPayload{{Label: "relations", Relationships: []modRelationshipPayload{{Type: "dependency", RelatedModIdentifier: "pending_id"}}}}
	for i := 0; i < 2; i++ {
		if err = insertModRelationshipGroups(ctx, tx, f.modID, groups); err != nil {
			t.Fatal(err)
		}
	}
	members := make([]modpackModPayload, 2000)
	for i := range members {
		members[i] = modpackModPayload{Provider: "modrinth", ProviderProjectID: fmt.Sprintf("unlisted%d", i)}
	}
	members[0] = modpackModPayload{Provider: "manual", Identifier: "pending_id"}
	members[1] = modpackModPayload{Provider: "modrinth", ProviderProjectID: "pRemote"}
	var original int64
	for i := 0; i < 2; i++ {
		if err = syncModpackMembers(ctx, tx, pack, members); err != nil {
			t.Fatal(err)
		}
		var count int
		var sum int64
		if err = tx.QueryRow(ctx, `select count(*),sum(id) from modpack_mods where modpack_id=$1`, pack).Scan(&count, &sum); err != nil || count != 2000 || i > 0 && sum != original {
			t.Fatalf("delta %d %d %v", count, sum, err)
		}
		original = sum
	}
	if err = replaceModIdentifiersTx(ctx, tx, f.otherModID, []modIdentifierPayload{{Identifier: "pending_id", Primary: true}}); err != nil {
		t.Fatal(err)
	}
	if err = resolvePendingModReferencesTx(ctx, tx, f.otherModID); err != nil {
		t.Fatal(err)
	}
	var resolved int
	if err = tx.QueryRow(ctx, `select count(*) from unresolved_references where source_type in ('mod_relationship','modpack_mod') and status='resolved' and resolved_id=$1 and normalized_identifier='pending_id'`, f.otherModID).Scan(&resolved); err != nil || resolved != 2 {
		t.Fatalf("attached=%d: %v", resolved, err)
	}
	for _, c := range []modpackModPayload{{Provider: "modrinth", ProviderProjectID: "pRemote", Identifier: "pending_id"}, {Provider: "manual", ModPublicID: f.modCode, Identifier: "pending_id"}, {Provider: "manual", ModPublicID: "missing00"}} {
		if err = syncModpackMembers(ctx, tx, pack, []modpackModPayload{c}); !errors.Is(err, errProjectBindingChanged) {
			t.Fatalf("conflict %+v: %v", c, err)
		}
	}
	rows, err := tx.Query(ctx, modpackMemberDetails, []int64{pack})
	if err != nil {
		t.Fatal(err)
	}
	var n int
	for rows.Next() {
		values, err := rows.Values()
		if err != nil {
			t.Fatal(err)
		}
		if n == 0 && values[1] != f.otherModCode || n == 1 && values[1] != f.modCode || n == 2 && values[3] != "modrinth:unlisted2" {
			t.Fatal(values)
		}
		n++
	}
	if err = finishRows(rows); err != nil || n != 2000 {
		t.Fatal(err, n)
	}
	var plan []byte
	if err = tx.QueryRow(ctx, "explain (analyze,buffers,format json) "+modpackMemberDetails, []int64{pack}).Scan(&plan); err != nil {
		t.Fatal(err)
	}
	var p []map[string]any
	if err = json.Unmarshal(plan, &p); err != nil || bytes.Contains(plan, []byte(`"Parent Relationship": "SubPlan"`)) {
		t.Fatalf("correlated member lookup: %v", err)
	}
	t.Logf("2000 members execution_ms=%v shared_hits=%v", p[0]["Execution Time"], p[0]["Plan"].(map[string]any)["Shared Hit Blocks"])
	if _, err = tx.Exec(ctx, `update modpacks set slug='  ' where id=$1`, pack); err == nil {
		t.Fatal("empty pack slug accepted")
	}
}

func TestW10RevisionSummaryImageRecheckAndRejectionIntegration(t *testing.T) {
	f := newTEST013Fixture(t)
	grantTEST044Permissions(t, f.ctx, f.db, f.userIDs[f.reviewer], "project.review")
	f.execProject(t, `update mods set review_status='pending' where id=$1`, f.modID)
	f.execProject(t, `insert into mod_identifiers(mod_id,identifier,is_primary)values($1,'outcome',true)`, f.modID)
	var file string
	if err := f.db.QueryRow(f.ctx, `insert into oss_files(stored_sha256,raster_digest,bucket,endpoint,object_key,uploader_id,status,scan_status,content_type,source)
 values(repeat('a',64),repeat('a',64),'w10','https://oss.test','photo.png',$1,'active','clean','image/png','user')returning public_id`, f.userIDs[f.editor]).Scan(&file); err != nil {
		t.Fatal(err)
	}
	snapshot := revisionOutcomeInput()
	snapshot.GalleryImages = []modGalleryImagePayload{{FileID: file}}
	path := "/api/v1/mods/test013-mod/revisions"
	r := decodeTEST022Data[modRevisionResponse](t, f.require(t, f.editor, "POST", path, submitModRevisionRequest{Snapshot: snapshot, ChangeReason: "photo review"}, 201))
	history := f.require(t, f.editor, "GET", path, nil, 200)
	if !bytes.Contains(history, []byte(r.ID)) || bytes.Contains(history, []byte("bodyMarkdown")) || bytes.Contains(history, []byte(file)) {
		t.Fatalf("history leaked snapshot: %.400s", history)
	}
	f.execProject(t, `update oss_files set scan_status='pending' where public_id=$1`, file)
	f.require(t, f.reviewer, "PATCH", path+"/"+r.ID, reviewModRevisionRequest{Status: "approved"}, 409)
	f.require(t, f.reviewer, "PATCH", path+"/"+r.ID, reviewModRevisionRequest{Status: "rejected"}, 200)
	var rejected bool
	if err := f.db.QueryRow(f.ctx, `select review_status='rejected' and not exists(select from mod_identifiers where mod_id=$1)
 and not exists(select from mod_gallery_images where mod_id=$1) and exists(select from content_revisions where public_id=$2 and snapshot->'galleryImages'->0->>'fileId'=$3) from mods where id=$1`, f.modID, r.ID, file).Scan(&rejected); err != nil || !rejected {
		t.Fatal(rejected, err)
	}
	f.execProject(t, `update oss_files set scan_status='clean' where public_id=$1`, file)
	r = decodeTEST022Data[modRevisionResponse](t, f.require(t, f.editor, "POST", path, submitModRevisionRequest{Snapshot: snapshot, ChangeReason: "new review"}, 201))
	f.require(t, f.reviewer, "PATCH", path+"/"+r.ID, reviewModRevisionRequest{Status: "approved"}, 200)
	snapshot.GalleryImages = nil
	r2 := decodeTEST022Data[modRevisionResponse](t, f.require(t, f.editor, "POST", path, submitModRevisionRequest{Snapshot: snapshot, BaseRevisionID: &r.ID, ChangeReason: "later edit"}, 201))
	f.require(t, f.reviewer, "PATCH", path+"/"+r2.ID, reviewModRevisionRequest{Status: "rejected"}, 200)
	var preserved bool
	if err := f.db.QueryRow(f.ctx, `select review_status='approved' and exists(select from mod_identifiers where mod_id=$1) and exists(select from mod_gallery_images where mod_id=$1) from mods where id=$1`, f.modID).Scan(&preserved); err != nil || !preserved {
		t.Fatal(preserved, err)
	}
}

func TestW10MirrorParentRollbackAndRetryIntegration(t *testing.T) {
	f := newTEST016FileFixture(t)
	original := http.DefaultTransport
	transport := original.(*http.Transport).Clone()
	transport.RegisterProtocol("https", localCreatorImage(test039PNG(t, 4, 4, 1)))
	http.DefaultTransport = transport
	t.Cleanup(func() { http.DefaultTransport = original; transport.CloseIdleConnections() })
	user := f.userIDs[f.editor]
	icon := func(id string) string {
		value, err := f.server.mirrorExternalProjectIcon(f.ctx, "https://cdn.modrinth.com/owned-avatar.png", "mod", id, user)
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	first := icon("first0001")
	_, cfg, err := f.server.ossClient(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if got := icon("second001"); got != first || len(f.objects()) != 1 {
			t.Fatalf("retry changed key: %q %q", first, got)
		}
		tx, err := f.db.Begin(f.ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(f.ctx)
		if _, err = tx.Exec(f.ctx, `insert into mods(project_code,slug,primary_name,icon_url)values('rollback1','rollback','parent',$1)`, first); err != nil {
			t.Fatal(err)
		}
		if err = adoptExternalImages(f.ctx, tx, cfg, first, nil, user); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			err = tx.Rollback(f.ctx)
		} else {
			err = tx.Commit(f.ctx)
		}
		if err != nil {
			t.Fatal(err)
		}
		var due int
		if err = f.db.QueryRow(f.ctx, `select count(*) from oss_object_deletion_outbox o join oss_files f on f.id=o.oss_file_id
 where o.reason=$1 and f.uploader_id=$2 and f.source='mod_metadata_import' and f.mirror_lease is null`, externalAdoptionExpiry, user).Scan(&due); err != nil || due != 1-i {
			t.Fatalf("compensation jobs after attempt %d: %d %v", i, due, err)
		}
	}
	// A second uploader cannot acquire the first uploader's receipt. If a
	// proposal still references the new image, expiry must defer to review.
	other := f.userIDs[f.reviewer]
	icon2, err := f.server.mirrorExternalProjectIcon(f.ctx, "https://cdn.modrinth.com/owned-avatar.png", "mod", "unused001", other)
	if err != nil || icon2 == first {
		t.Fatalf("upload ownership: %q %v", icon2, err)
	}
	var review int64
	if err = f.db.QueryRow(f.ctx, `with r as (insert into content_revisions(entity_type,entity_id,aggregate_type,aggregate_key,revision_no,snapshot,snapshot_hash,created_by)
	values('mod',$1,'mod',$2,99,jsonb_build_object('iconUrl',$3::text),'unused',$4) returning id)
	insert into change_requests(entity_type,entity_id,aggregate_type,aggregate_key,proposed_revision_id,submitted_by)
	select 'mod',$1,'mod',$2,id,$4 from r returning id`, f.modID, f.modCode, icon2, other).Scan(&review); err != nil {
		t.Fatal(err)
	}
	f.execProject(t, `update oss_object_deletion_outbox set next_attempt_at=now()-interval '1 hour' where reason=$1 and status='pending'`, externalAdoptionExpiry)
	worker := &OSSDeletionWorker{server: f.server, workerID: "expiry"}
	job, err := worker.claim(f.ctx)
	if err != nil || job.Reason != externalAdoptionExpiry {
		t.Fatal(job, err)
	}
	if remove, err := worker.retireExternalImage(f.ctx, job); remove || !errors.Is(err, errOSSDeleteReferenced) {
		t.Fatal("pending image was not protected", remove, err)
	}
	f.execProject(t, `update change_requests set status='rejected',resolved_at=now() where id=$1`, review)
	if err = worker.deleteObject(f.ctx, job); err != nil {
		t.Fatal(err)
	}
	if err = worker.complete(f.ctx, job); err != nil || len(f.objects()) != 1 {
		t.Fatal("unclaimed image not cleaned", err)
	}
}

func TestW10ScopedReviewPageIntegration(t *testing.T) {
	f := newTEST013Fixture(t)
	f.require(t, f.editor, "POST", "/api/v1/mods/test013-mod/revisions", submitModRevisionRequest{Snapshot: revisionOutcomeInput(), ChangeReason: "project review"}, 201)
	f.execProject(t, `with c as (insert into creators(kind,name,normalized_name) values ('author','Queue A','queue a') returning *),
	r as (insert into content_revisions(entity_type,entity_id,aggregate_type,aggregate_key,revision_no,snapshot,snapshot_hash,created_by,created_at)
	select null,null,'creator',public_id,1,'{}','queue'||id,$1,now()+interval '1 minute' from c returning *),
	cr as (insert into change_requests(entity_type,entity_id,aggregate_type,aggregate_key,proposed_revision_id,submitted_by)
	select null,null,'creator',aggregate_key,id,$1 from r)
	insert into content_change_items(revision_id,path,operation,after_value)
	select id,'/name'||i,'replace',to_jsonb(repeat('x',256)) from r cross join generate_series(1,80) i`, f.userIDs[f.editor])
	page := func(global, denied bool, viewer int64, offset, want int, expected string) {
		t.Helper()
		var data, facets []byte
		var total int
		allowed, excluded := []string{f.modCode}, []string{}
		if denied {
			allowed, excluded = excluded, allowed
		}
		if err := f.db.QueryRow(f.ctx, contentReviewQueueQuery, allowed, global, false, viewer, "", "", "", "", 1, offset, denied, excluded).Scan(&data, &total, &facets); err != nil {
			t.Fatal(err)
		}
		var items []modContentReviewItem
		if err := json.Unmarshal(data, &items); err != nil || total != want || (!global && bytes.Contains(facets, []byte("creator"))) {
			t.Fatal(total, string(facets), err)
		}
		if expected == "" {
			if len(items) > 0 {
				t.Fatal("unexpected item")
			}
			return
		}
		if len(items) != 1 || items[0].Source != expected {
			t.Fatalf("%s %.240s", expected, data)
		}
		if expected == "creator" && (!strings.HasPrefix(items[0].Summary, "/name1:") || len(items[0].Summary) != 8192) {
			t.Fatal("missing or excessive differences", len(items[0].Summary))
		}
	}
	tx, err := f.db.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(f.ctx)
	if err = lockModContentParent(f.ctx, tx, f.modID, true); !errors.Is(err, errReviewInProgress) {
		t.Fatalf("pending parent admitted content: %v", err)
	}
	if err = lockModContentParent(f.ctx, tx, f.otherModID, true); err != nil {
		t.Fatal("unrelated project blocked", err)
	}
	if err = tx.Rollback(f.ctx); err != nil {
		t.Fatal(err)
	}
	page(false, false, f.userIDs[f.editor], 0, 0, "")
	page(false, true, f.userIDs[f.reviewer], 0, 0, "")
	page(false, false, f.userIDs[f.reviewer], 0, 1, "revision")
	page(true, false, f.userIDs[f.reviewer], 0, 2, "revision")
	page(true, false, f.userIDs[f.reviewer], 1, 2, "creator")
	page(true, false, f.userIDs[f.reviewer], 2, 2, "")
}
