package httpapi

import (
	"context"
	"errors"
	"fmt"
	"image"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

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
	if err = s.catalogImportUploadGuard("a", "token")(ctx, first[0].ObjectKey, func(context.Context) error { return nil }); err != nil {
		t.Fatal(err)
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
	// A second publication of the same observation must preserve identity,
	// alias provenance and the row versions used by the search projections.
	var stamp string
	for i := range 2 {
		if e = pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error { return promoteImportResources(ctx, tx, []string{"a"}) }); e != nil {
			t.Fatal(e)
		}
		var current string
		if e = db.QueryRow(ctx, `select r.xmin::text||'/'||a.xmin::text from game_resources r join game_resource_aliases a on a.resource_id=r.entity_id and a.source='canonical' where r.entity_id=74`).Scan(&current); e != nil || i > 0 && current != stamp {
			t.Fatal("rewritten duplicate", e, stamp, current)
		}
		stamp = current
	}
	exec(`insert into catalog_entities(id,identity_key,entity_type,status) values(301,'import-tag','tag','active');
 insert into catalog_tags(entity_id,registry,canonical_id)values(301,'minecraft:item','search:all');
 insert into tag_import_snapshots(id,tag_id,revision_id) values('tag-snapshot',301,'a');
 insert into tag_import_members(tag_snapshot_id,raw_member_id,ordinal,resource_id) select 'tag-snapshot','search:example'||i,i-74,i from generate_series(74,88)i;
 update catalog_entities set status='archived',archived_at=now() where id=74`)
	previews, e := s.catalogTagPreviewRows(ctx, []int64{301}, map[int64]bool{301: true}, "en-US", "zh-CN")
	if e != nil || len(previews[301]) != 8 || previews[301][0]["id"] != "search:example75" || previews[301][7]["id"] != "search:example82" {
		t.Fatal("imported visibility before ranking", previews, e)
	}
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
	// Eight blocked PUTs must coexist even with a three-connection pool.
	exec(`update catalog_import_jobs set status='importing',heartbeat_at=now(),run_token='token' where id='a'`)
	var batch []modExportUploadAsset
	for i := range 8 {
		a := asset(fmt.Sprintf("overlap%d", i))[0]
		a.Width = i + 100
		batch = append(batch, a)
	}
	register("a", batch)
	entered, release, done := make(chan struct{}, 8), make(chan struct{}), make(chan error, 8)
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	for _, a := range batch {
		go func() {
			done <- s.catalogImportUploadGuard("a", "token")(ctx, a.ObjectKey, func(put context.Context) error {
				entered <- struct{}{}
				select {
				case <-release:
					return nil
				case <-put.Done():
					return put.Err()
				}
			})
		}()
	}
	deadline := time.After(10 * time.Second)
	for range batch {
		select {
		case <-entered:
		case err := <-done:
			t.Fatal("early PUT", err)
		case <-deadline:
			t.Fatal("PUTs serialized")
		}
	}
	check(`select count(*)=8 from catalog_import_job_artifacts where upload_token is not null`)
	if err := s.catalogImportUploadGuard("a", "token")(ctx, batch[0].ObjectKey, func(context.Context) error { t.Fatal("duplicate PUT"); return nil }); !errors.Is(err, errModExportLeaseLost) {
		t.Fatal(err)
	}
	exec(`update catalog_import_jobs set heartbeat_at=now(),run_token='replacement' where id='a'`)
	close(release)
	for range batch {
		if err := <-done; !errors.Is(err, errModExportLeaseLost) {
			t.Fatal("stale confirmation", err)
		}
	}
	check(`select count(*)=8 and bool_and(uploaded_at is null and upload_token is null and cleanup_reason is not null) from catalog_import_job_artifacts where object_key like 'mcmods/overlap%'`)
	if ok, err := s.recoverOrphanedCatalogImportArtifacts(ctx); !ok || err != nil {
		t.Fatal(ok, err)
	}
	check(`select run_token='replacement' and status='importing' from catalog_import_jobs where id='a'`)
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
