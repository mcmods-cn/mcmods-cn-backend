package httpapi

import (
	"context"
	"image"
	"net/url"
	"os"
	"testing"
	"time"

	"mcmods-cn-backend/internal/config"
	"mcmods-cn-backend/internal/database"
	"mcmods-cn-backend/internal/security"
)

func TestCatalogMediaOwnershipAndImportProjectionIntegration(t *testing.T) {
	if os.Getenv("MCMODS_RUN_DB_INTEGRATION") != "1" {
		t.Skip("requires provisioned test schema")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	cfg := config.Load()
	f, err := database.NewIsolatedTestSchema(ctx, cfg.DB.ConnString(), 3)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := f.Close(context.Background()); err != nil {
			t.Error(err)
		}
	}()
	db := f.Pool
	s := &Server{db: db, cfg: cfg}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, e := db.Exec(ctx, q, args...); e != nil {
			t.Fatal(e)
		}
	}
	check := func(q string) {
		t.Helper()
		var ok bool
		if e := db.QueryRow(ctx, q).Scan(&ok); e != nil || !ok {
			t.Fatal(q, e)
		}
	}
	exec(`insert into users(id,username,email,password_hash) values(901,'importer','i@example.test','x');
 insert into mods(id,project_code,slug,primary_name,review_status) values(71,'searchdoc','search-doc','Search document','approved');
 insert into mod_content_versions(id,mod_id,label) values(72,71,'first'),(73,71,'second');
 insert into mod_content_sections(id,mod_id,version_id,template_id,display_mode)
 select v.id,71,v.id,t.id,'compact' from mod_content_versions v cross join mod_content_templates t where t.builtin and t.code='item_block';
 insert into catalog_entities(id,identity_key,entity_type,default_locale) select i,'resource:'||i,'resource','zh-CN' from generate_series(74,120)i;
 insert into game_resources(entity_id,kind_code,canonical_id,namespace,resource_path)
 select i,'minecraft.item','search:example'||i,'search','example'||i from generate_series(74,120)i;
 insert into mod_resource_bindings(resource_id,mod_id) select i,71 from generate_series(74,120)i;
 insert into mod_content_section_resources(section_id,version_id,resource_id,ordinal) select v,v,i,i from generate_series(74,120)i cross join generate_series(72,73)v;
 insert into oss_files(id,object_key)values(901,'source/archive');
 insert into catalog_import_packages(id,sha256,archive_file_id,archive_name,schema_version,exporter_version,minecraft_version,loader,manifest,uploaded_by)
 values('source',repeat('b',64),901,'source.zip','v1','test','1.21.1','unknown','{}',901);
 insert into catalog_import_jobs(id,mod_id,package_id,target_version_id,importer_version,status,run_token,heartbeat_at,created_by)
 values('a',71,'source',72,'test','importing','token',now(),901),('b',71,'source',73,'test','importing','token',now(),901);
 insert into catalog_import_revisions(id,mod_id,package_id,job_id,target_version_id,revision_no,minecraft_version,loader,exporter_version,source_namespace,submitted_by)
 select id,mod_id,package_id,id,target_version_id,1,'1.21.1','unknown','test','example',created_by from catalog_import_jobs;
 insert into resource_import_snapshots(id,revision_id,resource_id,registry,names)select 'snapshot-'||i,'a',i,'items','{"en":"refreshed"}' from generate_series(74,120)i`)
	check(`select count(*)=47 from content_subjects where subject_type='resource' and default_locale='zh-CN'`)
	cloud := ossConfigPayload{Bucket: "first", Endpoint: "https://oss-cn-test.aliyuncs.com", Region: "cn-test", Prefix: "mcmods"}
	next := cloud
	next.Bucket = "second"
	tx, e := db.Begin(ctx)
	if e != nil {
		t.Fatal(e)
	}
	defer tx.Rollback(ctx)
	if e = reserveLocationPrefix(ctx, tx, cloud, &next); e != nil || next.Prefix == cloud.Prefix {
		t.Fatal("conflicting bucket prefix", next, e)
	}
	retry := cloud
	retry.Bucket = next.Bucket
	if e = reserveLocationPrefix(ctx, tx, next, &retry); e != nil || retry.Prefix != next.Prefix {
		t.Fatal("unstable namespace", e)
	}
	if e = tx.Commit(ctx); e != nil {
		t.Fatal(e)
	}
	data, e := renderEmbeddedIconPNG(image.NewRGBA(image.Rect(0, 0, 32, 32)), 32)
	if e != nil {
		t.Fatal(e)
	}
	asset := func(key string) []modExportUploadAsset {
		return []modExportUploadAsset{{ObjectKey: "mcmods/" + key, Original: "icon.png", Digest: sha256Hex(data), ByteLength: int64(len(data)), Data: data, ContentType: "image/png", Width: 32, Height: 32}}
	}
	register := func(job string, batch []modExportUploadAsset) int64 {
		t.Helper()
		ids, e := s.registerCatalogImportArtifacts(ctx, job, "token", cloud, 901, "mcmods_exporter", batch)
		if e != nil {
			t.Fatal(e)
		}
		return ids[batch[0].ObjectKey]
	}
	first := asset("a")
	id := register("a", first)
	if first[0].Reused || id == 0 {
		t.Fatal("initial registration")
	}
	attach := func(job string) {
		exec(`insert into catalog_import_media(revision_id,asset_path,media_kind,oss_file_id,sha256,content_type,byte_length,width,height)values($1,'icon','png',$2,$3,'image/png',$4,32,32)`, job, id, sha256Hex(data), len(data))
	}
	attach("a")
	tx, e = db.Begin(ctx)
	if e != nil {
		t.Fatal(e)
	}
	defer tx.Rollback(ctx)
	if e = activateCatalogImportArtifactsTx(ctx, tx, "a", "token"); e != nil {
		t.Fatal(e)
	}
	if e = tx.Commit(ctx); e != nil {
		t.Fatal(e)
	}
	exec(`delete from content_stats_refresh_queue;update catalog_import_revisions set status='ready',is_active=true where id='a';update catalog_import_jobs set status='ready' where id='a'`)
	check(`select count(*)=47 and bool_and(version_id=72) from mod_content_section_resources where search_document @@ to_tsquery('simple','refreshed')`)
	check(`select count(*)=48 from content_stats_refresh_queue q join public_routes r on r.id=q.object_route_id where r.entity_type in ('mod','resource')`)
	second := asset("b")
	if other := register("b", second); other != id || !second[0].Reused {
		t.Fatal("identical media was not reused", other, id)
	}
	different := asset("another")
	different[0].Width = 64
	if other := register("b", different); other == id || different[0].Reused {
		t.Fatal("size mismatch reused")
	}
	attach("b")
	exec(`update catalog_import_jobs set status='ready' where id='b';delete from catalog_import_revisions where id='a'`)
	check(`select not exists(select from mod_content_section_resources where search_document @@ to_tsquery('simple','refreshed'))`)
	if _, e = db.Exec(ctx, `update oss_files set status='deleted' where id=$1`, id); e == nil {
		t.Fatal("deleted a referenced derivative")
	}
	exec(`delete from catalog_import_revisions where id='b'`)
	conn, e := db.Acquire(ctx)
	if e != nil {
		t.Fatal(e)
	}
	e = s.retireCatalogMedia(ctx, conn)
	conn.Release()
	if e != nil {
		t.Fatal(e)
	}
	check(`select f.status='deleted' and exists(select from oss_object_deletion_outbox where oss_file_id=f.id) from oss_files f where object_key='mcmods/a'`)
}

func TestSocialCatalogSortSources(t *testing.T) {
	for _, sort := range []string{"downloads", "favorites", "rating", "views", "comments", "heat"} {
		q := url.Values{"sort": []string{sort}}
		_, post := parseCommunityPostPageRequest(url.Values{"kind": {"tutorial"}, "sort": {sort}}, security.Claims{})
		_, skin := parseSkinCatalogPageRequest(q)
		unavailable := sort == "favorites" || sort == "rating"
		if (post != nil) != (unavailable || sort == "downloads") || (skin != nil) != unavailable {
			t.Fatalf("%s post=%v skin=%v", sort, post, skin)
		}
	}
}

func TestPlaceholderLosesToImportWithoutReservingIDIntegration(t *testing.T) {
	if os.Getenv("MCMODS_RUN_DB_INTEGRATION") != "1" {
		t.Skip("requires provisioned test schema")
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	f, err := database.NewIsolatedTestSchema(ctx, config.Load().DB.ConnString(), 3)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := f.Close(context.Background()); err != nil {
			t.Error(err)
		}
	}()
	if _, err := f.Pool.Exec(ctx, `insert into resource_kinds(code,family,user_visible)
		values('minecraft.item','item',true) on conflict do nothing`); err != nil {
		t.Fatal(err)
	}
	importer, err := f.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer importer.Rollback(ctx)
	var winner, reserved int64
	if err := importer.QueryRow(ctx, `with imported as (
		insert into catalog_entities(identity_key,entity_type) values('import:race','resource') returning id)
		insert into game_resources(entity_id,kind_code,canonical_id,namespace,resource_path)
		select id,'minecraft.item','fixture:race','fixture','race' from imported returning entity_id`).Scan(&winner); err != nil {
		t.Fatal(err)
	}
	if err := importer.QueryRow(ctx, "select count(*) from public_id_registry").Scan(&reserved); err != nil {
		t.Fatal(err)
	}
	editor, err := f.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer editor.Rollback(ctx)
	pid := editor.Conn().PgConn().PID()
	var got int64
	done := make(chan error, 1)
	go func() {
		var e error
		got, e = ensurePlaceholderGameResourceTx(ctx, editor, "minecraft.item", "fixture:race")
		done <- e
	}()
	// Do not release the winning transaction until the editor has actually
	// reached the conflict. Join the goroutine on every failure path.
	var blocked bool
	for !blocked {
		if err = importer.QueryRow(ctx, "select pg_backend_pid()=any(pg_blocking_pids($1))", pid).Scan(&blocked); err != nil {
			cancel()
			<-done
			t.Fatal(err)
		}
		if !blocked {
			select {
			case err = <-done:
				t.Fatal("expected a conflict with the uncommitted import", err)
			case <-time.After(10 * time.Millisecond):
			}
		}
	}
	if err := importer.Commit(ctx); err != nil {
		cancel()
		<-done
		t.Fatal(err)
	}
	if err := <-done; err != nil || got != winner {
		t.Fatalf("placeholder resolved to %d, want %d: %v", got, winner, err)
	}
	for range 10 {
		id, err := ensurePlaceholderGameResourceTx(ctx, editor, "minecraft.item", "fixture:race")
		if err != nil || id != winner {
			t.Fatalf("retry resolved to %d, want %d: %v", id, winner, err)
		}
	}
	var clean bool
	if err := editor.QueryRow(ctx, `select count(*)=$1 and not exists(
		select from catalog_entities where identity_key like 'placeholder:resource:%') from public_id_registry`, reserved).Scan(&clean); err != nil || !clean {
		t.Fatal("unused public ID or placeholder survived the lost insert", err)
	}
	if err := editor.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}
