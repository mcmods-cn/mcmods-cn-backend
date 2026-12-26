package httpapi

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestW10LayoutReadAndReviewConflictIntegration(t *testing.T) {
	f := newTEST013Fixture(t)
	v := f.version(t, f.editor, "test013-mod", "layout")
	sec := f.section(t, v.PublicID, f.builtin(t, "item_block"))
	var root, version int64
	if err := f.db.QueryRow(f.ctx, `select id,version_id from mod_content_sections where public_id=$1`, sec.PublicID).Scan(&root, &version); err != nil {
		t.Fatal(err)
	}
	f.execProject(t, `with children as (insert into mod_content_sections(mod_id,version_id,template_id,parent_id,default_locale,display_mode,ordinal)
 select mod_id,version_id,template_id,id,'en-US','compact',i from mod_content_sections cross join generate_series(10,309) i where id=$1 returning id)
 insert into mod_content_section_localizations(section_id,locale,name,description) select id,'en-US','Category',repeat('x',3600) from children`, root)
	f.execProject(t, `delete from mod_content_section_localizations where section_id=$1`, root)
	path := "/api/v1/mods/test013-mod/content-sections/" + sec.PublicID + "/layout"
	type page struct {
		Section struct {
			LayoutGeneration int64
			Localizations    []catalogLocalizationEdit
		}
		CategoryHasMore    bool
		NextCategoryCursor string
		Categories         []struct {
			PublicID             string
			Localizations        []catalogLocalizationEdit
			TranslationsComplete bool
		}
	}
	read := func(q string) page {
		raw := f.require(t, f.editor, "GET", path+q, nil, 200)
		if len(raw) > 1<<20 {
			t.Fatal("budget exceeded")
		}
		return decodeTEST022Data[page](t, raw)
	}
	first := read("?categoryLimit=45")
	if len(first.Section.Localizations) == 0 || len(first.Categories) != 45 || !first.CategoryHasMore || first.NextCategoryCursor == "" {
		t.Fatalf("first category page: %d, labels=%v", len(first.Categories), first.Section.Localizations)
	}
	seen := map[string]bool{}
	for p := first; ; p = read("?categoryLimit=45&categoryCursor=" + url.QueryEscape(p.NextCategoryCursor)) {
		for _, c := range p.Categories {
			if seen[c.PublicID] || c.TranslationsComplete || len(c.Localizations) != 1 || c.Localizations[0].Summary != "" {
				t.Fatalf("bad category summary: %v", c.PublicID)
			}
			seen[c.PublicID] = true
		}
		if !p.CategoryHasMore {
			break
		}
	}
	if len(seen) < 300 {
		t.Fatal(len(seen))
	}
	target := first.Categories[44].PublicID
	full := read("?categoryId=" + target)
	if len(full.Categories) != 1 || full.Categories[0].PublicID != target || !full.Categories[0].TranslationsComplete {
		t.Fatalf("expected complete translations for category %s", target)
	}
	// The detail response merges the category's en-US override with template labels in locale order.
	labels := full.Categories[0].Localizations
	if len(labels) != len(systemLocales) {
		t.Fatalf("category %s has %d translations, want %d", target, len(labels), len(systemLocales))
	}
	byLocale := make(map[string]catalogLocalizationEdit, len(labels))
	for _, label := range labels {
		byLocale[label.Locale] = label
	}
	for _, locale := range systemLocales {
		if strings.TrimSpace(byLocale[locale].Name) == "" {
			t.Fatalf("category %s missing %s label", target, locale)
		}
	}
	if en := byLocale["en-US"]; en.Name != "Category" || en.Summary != strings.Repeat("x", 3600) {
		t.Fatalf("category %s en-US override: name=%q summary length=%d", target, en.Name, len(en.Summary))
	}
	patch := modContentLayoutPatch{VersionPublicID: v.PublicID, RootSectionPublicID: sec.PublicID, BaseRevisionID: &sec.RevisionID, Generation: &first.Section.LayoutGeneration, DisplayMode: "large", Reason: "display"}
	// A single localized edit must leave the other 299 large categories
	// completely out of the proposal, including gaps in their ordinals.
	var ordinal int
	if err := f.db.QueryRow(f.ctx, "select ordinal from mod_content_sections where public_id=$1", target).Scan(&ordinal); err != nil {
		t.Fatal(err)
	}
	patch.CategoryChanges = []modContentLayoutCategoryEdit{{PublicID: target, ParentPublicID: sec.PublicID, Ordinal: ordinal, DefaultLocale: "en-US", Localizations: []catalogLocalizationEdit{{Locale: "en-US", Name: "edited"}}}}
	proposal := f.submit(t, f.editor, "PATCH", path, patch, 200)
	var narrow bool
	if err := f.db.QueryRow(f.ctx, `select octet_length(snapshot::text)<1024 and snapshot->'layout'?'baseLayoutGeneration' and jsonb_array_length(snapshot->'layout'->'categories')=1 from content_revisions where public_id=$1`, proposal.RevisionID).Scan(&narrow); err != nil || !narrow {
		t.Fatalf("broad snapshot: %v", err)
	}
	// A new import changes only placement state and no published revision pointer.
	f.execProject(t, `insert into catalog_entities(identity_key,entity_type,status)values('w10-new','resource','active')`)
	f.execProject(t, `insert into game_resources(entity_id,kind_code,canonical_id,namespace,resource_path,owner_mod_id,resolved)
 select id,'minecraft.item','test013:new','test013','new',$1,true from catalog_entities where identity_key='w10-new'`, f.modID)
	f.execProject(t, `insert into mod_resource_bindings(resource_id,mod_id) select id,$1 from catalog_entities where identity_key='w10-new'`, f.modID)
	f.execProject(t, `insert into mod_resource_version_details(resource_id,version_id,status) select id,$1,'active' from catalog_entities where identity_key='w10-new'`, version)
	f.execProject(t, `insert into mod_content_section_resources(section_id,version_id,resource_id,ordinal,placement_source) select $1,$2,id,0,'import' from catalog_entities where identity_key='w10-new'`, root, version)
	f.require(t, f.reviewer, "PATCH", "/api/v1/content-revisions/"+proposal.RevisionID, map[string]string{"status": "approved"}, 409)
	f.require(t, f.editor, "PATCH", path, patch, 409)
	f.require(t, f.editor, "GET", path+"?categoryLimit=45&categoryCursor="+first.NextCategoryCursor, nil, 400)
	var kept bool
	if err := f.db.QueryRow(f.ctx, `select exists(select from mod_content_section_resources where section_id=$1 and placement_source='import')`, root).Scan(&kept); err != nil || !kept {
		t.Fatalf("import lost: %v", err)
	}
}

func TestW10ContentScopeReservationAndArchiveIntegration(t *testing.T) {
	f := newTEST013Fixture(t)
	ctx := f.ctx
	v := f.version(t, f.editor, "test013-mod", "items")
	root := f.section(t, v.PublicID, f.builtin(t, "item_block"))
	f.execProject(t, `insert into mod_identifiers(mod_id,identifier,is_primary)values($1,'test013',true),($2,'foreign',true)`, f.modID, f.otherModID)
	const base = "/api/v1/mods/test013-mod/content-resources"
	bad := modContentResourceEdit{VersionPublicID: v.PublicID, SectionPublicID: &root.PublicID, KindCode: "minecraft.item", CanonicalID: "foreign:tool", EntryTypeCode: "default", DefaultLocale: "en-US", Definition: map[string]any{}, Localizations: []catalogLocalizationEdit{{Locale: "en-US", Name: "Tool"}}}
	f.require(t, f.editor, "POST", base, bad, 409)
	f.execProject(t, `with e as (insert into catalog_entities(identity_key,entity_type,status,public_id) values('w10:external','resource','active','vanilla01') returning id)
	insert into game_resources(entity_id,kind_code,canonical_id,namespace,resource_path,resolved) select id,'minecraft.item','minecraft:w10','minecraft','w10',true from e`)
	external := bad
	external.ResourcePublicID, external.CanonicalID = "vanilla01", ""
	f.require(t, f.editor, "POST", base, external, 409)
	create := func(name string) modContentMutationResult {
		return f.resource(t, v.PublicID, root.PublicID, "test013:"+name, "minecraft.item", "default", map[string]any{})
	}
	draft := create("tool")
	f.review(t, draft, f.editor, "rejected")
	var released bool
	if err := f.db.QueryRow(ctx, `select g.owner_mod_id is null and not exists(select from mod_resource_bindings where resource_id=e.id)
 from game_resources g join catalog_entities e on e.id=g.entity_id where e.public_id=$1`, draft.PublicID).Scan(&released); err != nil || !released {
		t.Fatalf("reservation retained: %v", err)
	}
	one := create("tool")
	f.review(t, one, f.editor, "approved")
	two := create("iron")
	f.review(t, two, f.editor, "approved")
	var version, entity, rev int64
	if err := f.db.QueryRow(ctx, `select d.version_id,d.resource_id,d.published_revision_id from mod_resource_version_details d join catalog_entities e on e.id=d.resource_id
 join game_resources g on g.entity_id=e.id where e.public_id=$1 and g.owner_mod_id=$2 and g.resolved`, one.PublicID, f.modID).Scan(&version, &entity, &rev); err != nil {
		t.Fatal(err)
	}
	similar := base + "/" + one.PublicID + "/similar?version=" + v.PublicID
	if data := decodeTEST022Data[struct{ Items []any }](t, f.require(t, "", "GET", similar, nil, 200)); len(data.Items) != 0 {
		t.Fatal("ungrouped item")
	}
	f.execProject(t, `update mod_content_section_resources set similar_group_id='sim000001' where version_id=$1`, version)
	f.execProject(t, `update mod_resource_version_detail_localizations set name='铁锭' where resource_id=$1`, entity)
	cards := "/api/v1/mods/test013-mod/content-sections/" + root.PublicID + "/resources?q="
	for _, q := range []string{"铁锭", "铜"} {
		p := decodeTEST022Data[struct{ Total int }](t, f.require(t, "", "GET", cards+url.QueryEscape(q), nil, 200))
		if (q == "铁锭" && p.Total != 1) || (q == "铜" && p.Total != 0) {
			t.Fatalf("short exact search %s: %d", q, p.Total)
		}
	}
	type page struct {
		Items      []map[string]any
		NextCursor string
		HasMore    bool
	}
	raw := f.require(t, "", "GET", base+"?limit=1", nil, 200)
	p := decodeTEST022Data[page](t, raw)
	if !p.HasMore || p.NextCursor == "" || strings.Contains(string(raw), `"definition"`) || strings.Contains(string(raw), "localizations") {
		t.Fatalf("unbounded list: %.500s", raw)
	}
	p2 := decodeTEST022Data[page](t, f.require(t, "", "GET", base+"?limit=1&cursor="+p.NextCursor, nil, 200))
	if len(p2.Items) != 1 || p2.HasMore || p2.Items[0]["publicId"] == p.Items[0]["publicId"] {
		t.Fatal("unstable resource cursor")
	}
	f.require(t, "", "GET", base+"?limit=2&cursor="+p.NextCursor, nil, 400)
	if data := decodeTEST022Data[page](t, f.require(t, "", "GET", similar, nil, 200)); len(data.Items) != 2 {
		t.Fatal("manual group lookup failed")
	}
	// Hold the resource lock path and enter from the layout path on a second connection.
	first, err := f.db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Rollback(ctx)
	snap := modContentSnapshot{Kind: "resource", PublicID: one.PublicID, ModID: f.modID, Resource: &bad}
	if _, err = publishedModContentRevisionTx(ctx, first, snap); err != nil {
		t.Fatal(err)
	}
	if err = moveModContentResourceToSectionTx(ctx, first, rev, f.modID, version, entity, root.PublicID, f.userIDs[f.editor]); err != nil {
		t.Fatal(err)
	}
	var unchanged bool
	if err = first.QueryRow(ctx, `select ordinal=0 and similar_group_id='sim000001' from mod_content_section_resources where resource_id=$1`, entity).Scan(&unchanged); err != nil || !unchanged {
		t.Fatal("no-op moved first item", err)
	}
	second, err := f.db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Rollback(ctx)
	done := make(chan error, 1)
	pid := second.Conn().PgConn().PID()
	go func() {
		done <- lockModContentScope(ctx, second, modContentSnapshot{ModID: f.modID, Kind: "layout", PublicID: root.PublicID})
	}()
	wait, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for {
		var blocked bool
		if err = first.QueryRow(wait, `select exists(select from pg_locks where pid=$1 and locktype='advisory' and not granted)`, pid).Scan(&blocked); err != nil {
			t.Fatal(err)
		}
		if blocked {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if err = first.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err = <-done; err != nil {
		t.Fatal(err)
	}
	if err = second.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	f.seedProjectImport(t, version, entity)
	if data := decodeTEST022Data[page](t, f.require(t, "", "GET", similar, nil, 200)); len(data.Items) != 2 || data.Items[0]["revisionId"] == "" {
		t.Fatalf("imported group lookup: %v", data)
	}
	f.execProject(t, `insert into mod_loader_compatibilities(mod_id,loader,minecraft_version)values($1,'fabric','1.21.1')`, f.modID)
	tx, err := f.db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	var otherRoot string
	if err = tx.QueryRow(ctx, `insert into mod_content_sections(mod_id,version_id,template_id,display_mode,ordinal)
	select mod_id,version_id,template_id,display_mode,ordinal+50 from mod_content_sections where public_id=$1 returning public_id`, root.PublicID).Scan(&otherRoot); err != nil {
		t.Fatal(err)
	}
	if err = moveModContentResourceToSectionTx(ctx, tx, rev, f.modID, version, entity, otherRoot, f.userIDs[f.editor]); err != nil {
		t.Fatal(err)
	}
	var roots, groups int
	if err = tx.QueryRow(ctx, `select count(*),(select count(*) from mod_content_section_resources where version_id=$4 and similar_group_id<>'')
	from mod_content_sections where public_id in ($1,$2) and published_revision_id=$3`, root.PublicID, otherRoot, rev, version).Scan(&roots, &groups); err != nil || roots != 2 || groups != 0 {
		t.Fatalf("roots=%d orphan groups=%d %v", roots, groups, err)
	}
	edit := modContentSnapshot{Kind: "version", PublicID: v.PublicID, ModID: f.modID, Version: &modContentVersionEdit{MinecraftVersions: []string{"1.21.1"}, Loaders: []string{"neoforge"}}}
	if err = validatePublishedVersion(ctx, tx, edit); err != nil {
		t.Fatal(err)
	}
	edit.Version.Loaders = []string{"fabric"}
	if err = validatePublishedVersion(ctx, tx, edit); !errors.Is(err, errVersionImportConflict) {
		t.Fatalf("active import relabeled: %v", err)
	}
	if err = tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	del := f.submit(t, f.editor, "DELETE", base+"/"+one.PublicID+"?version="+v.PublicID, nil, 200)
	f.review(t, del, f.editor, "approved")
	if err = f.db.QueryRow(ctx, `select count(*)=1 and bool_and(resource_id<>$2 and similar_group_id='') from mod_content_section_resources where version_id=$1`, version, entity).Scan(&unchanged); err != nil || !unchanged {
		t.Fatal("archive left stale card/group", err)
	}
}

func (f test013Fixture) seedProjectImport(t *testing.T, version, entity int64) string {
	t.Helper()
	pkg, job, revision := newExportID(), newExportID(), newExportID()
	user := f.userIDs[f.editor]
	var file int64
	if err := f.db.QueryRow(f.ctx, `insert into oss_files(object_key,uploader_id)values('test/project.zip',$1)returning id`, user).Scan(&file); err != nil {
		t.Fatal(err)
	}
	f.execProject(t, `insert into catalog_import_packages(id,sha256,archive_file_id,archive_name,schema_version,exporter_version,minecraft_version,loader,manifest,uploaded_by)
 values($1,repeat('1',64),$2,'project.zip','mcmods-export/v1','test','1.21.1','neoforge','{}',$3)`, pkg, file, user)
	f.execProject(t, `insert into catalog_import_jobs(id,mod_id,package_id,target_version_id,importer_version,status,created_by,run_token)
 values($1,$2,$3,$4,$5,'importing',$6,'batch')`, job, f.modID, pkg, version, modExportImporterVersion, user)
	f.execProject(t, `insert into catalog_import_revisions(id,mod_id,package_id,job_id,target_version_id,revision_no,status,minecraft_version,loader,exporter_version,source_namespace,is_active,import_run_token)
 values($1,$2,$3,$4,$5,1,'ready','1.21.1','neoforge','test','test013',true,'batch')`, revision, f.modID, pkg, job, version)
	f.execProject(t, `insert into resource_import_snapshots(id,resource_id,revision_id,registry,names)values($1,$2,$3,'minecraft:item','{}')`, newExportID(), entity, revision)
	return revision
}

func TestW10StagedRelationsAndTemplateReuseIntegration(t *testing.T) {
	f := newTEST013Fixture(t)
	ctx := f.ctx
	version := f.version(t, f.editor, "test013-mod", "import")
	var vid, id int64
	if err := f.db.QueryRow(ctx, `select id from mod_content_versions where public_id=$1`, version.PublicID).Scan(&vid); err != nil {
		t.Fatal(err)
	}
	f.execProject(t, `insert into resource_kinds(code,family)values('minecraft.natural_generation','worldgen') on conflict do nothing;
 insert into catalog_entities(identity_key,entity_type,status) values('w10:dimension','resource','active'),('w10:biome','resource','active'),('w10:natural_generation','resource','active');
 insert into game_resources(entity_id,canonical_id,namespace,kind_code,resource_path)select id,identity_key,'w10','minecraft.'||split_part(identity_key,':',2),split_part(identity_key,':',2) from catalog_entities where identity_key like 'w10:%'`)
	if err := f.db.QueryRow(ctx, `select entity_id from game_resources where canonical_id='w10:dimension'`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	revision := f.seedProjectImport(t, vid, id)
	var job string
	if err := f.db.QueryRow(ctx, `update catalog_import_revisions set is_active=false,status='staging' where id=$1 returning job_id`, revision).Scan(&job); err != nil {
		t.Fatal(err)
	}
	for _, size := range []int{1, 3} {
		tx, err := f.db.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		if _, err = tx.Exec(ctx, `delete from resource_import_snapshots where revision_id=$1`, revision); err != nil {
			t.Fatal(err)
		}
		for offset := 0; offset < 3; offset += size {
			if _, err = tx.Exec(ctx, `insert into resource_import_snapshots(id,resource_id,revision_id,registry,data)
 select gen_random_uuid()::text,g.entity_id,$1,g.kind_code,
 case when kind_code='minecraft.natural_generation' then '{"resolvedBiomeIds":["w10:biome"],"dimensionIds":["w10:dimension"]}'::jsonb else '{}'::jsonb end
 from game_resources g where namespace='w10' order by g.entity_id limit $2 offset $3`, revision, size, offset); err != nil {
				t.Fatal(err)
			}
		}
		if err = finishStagedCatalogRevisionsTx(ctx, tx, job, "batch", "ready", []string{revision}); err != nil {
			t.Fatal(err)
		}
		var correct int
		if err = tx.QueryRow(ctx, `select count(*) from resource_import_snapshots s join game_resources g on g.entity_id=s.resource_id
 where s.revision_id=$1 and (g.kind_code='minecraft.dimension' and s.data->'biomeIds'='["w10:biome"]' or g.kind_code='minecraft.biome' and s.data->'dimensionIds'='["w10:dimension"]')`, revision).Scan(&correct); err != nil || correct != 2 {
			t.Fatalf("batch %d: %d %v", size, correct, err)
		}
		if err = tx.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
	}
	var template int64
	if err := f.db.QueryRow(ctx, `insert into mod_content_templates(owner_mod_id,code,builtin,status)values($1,'custom_test',false,'active')returning id`, f.modID).Scan(&template); err != nil {
		t.Fatal(err)
	}
	var unrelated int64
	if err := f.db.QueryRow(ctx, `insert into mod_content_templates(owner_mod_id,code,builtin,status)values($1,'other_test',false,'active') returning id`, f.modID).Scan(&unrelated); err != nil {
		t.Fatal(err)
	}
	guard, err := f.db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer guard.Rollback(ctx)
	if err = validateModContentTemplateDeletionTx(ctx, guard, template); err != nil {
		t.Fatal(err)
	}
	if _, err = guard.Exec(ctx, `update mod_content_templates set status='archived' where id=$1`, template); err != nil {
		t.Fatal(err)
	}
	other, err := f.db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Rollback(ctx)
	if _, err = other.Exec(ctx, `set local lock_timeout='250ms'`); err != nil {
		t.Fatal(err)
	}
	const attach = `insert into mod_content_sections(mod_id,version_id,template_id,display_mode)values($1,$2,$3,'compact')`
	if _, err = other.Exec(ctx, attach, f.modID, vid, unrelated); err != nil {
		t.Fatalf("unrelated deployment blocked: %v", err)
	}
	if _, err = other.Exec(ctx, attach, f.modID, vid, template); err == nil || !strings.Contains(err.Error(), "55P03") || !retryableContentWrite(err) {
		t.Fatalf("concurrent attachment did not wait for template: %v", err)
	}
	if err = other.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err = guard.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err = f.db.Exec(ctx, attach, f.modID, vid, template); err == nil || !strings.Contains(err.Error(), "23514") {
		t.Fatalf("archived attachment: %v", err)
	}
	f.execProject(t, `insert into mod_content_templates(owner_mod_id,code,builtin,status)values($1,'custom_test',false,'pending')`, f.modID)
}
