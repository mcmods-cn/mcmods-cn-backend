package database

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"image"
	"image/png"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func prior177() []string {
	all := currentDomains()
	all = all[:len(all)-len(importPipelineStatements())]
	// The pre-package release still installed the observation table.
	var prior []string
	for _, q := range all {
		if strings.HasPrefix(q, "create table catalog_import_capabilities (") {
			prior = append(prior, q)
		} else {
			prior = append(prior, freshDefinitions([]string{q})...)
		}
	}
	return append(prior, currentForeignKeyIndexes())
}

func TestF01ReleasedDefinitions(t *testing.T) {
	if got := definitionFingerprint(generation180Baseline()); got != generation180Definition {
		t.Fatalf("changed 180: %s", got)
	}
	if got := definitionFingerprint(prior177()); got != "f9dd6a3f66d67007922576c1ee583af3a2e59183420a370435697665faf40a56" {
		t.Fatalf("changed 177: %s", got)
	}
	ddl := strings.Join(schemaInstallationStatements(), "\n")
	for _, name := range strings.Fields("import_names_object pending_confirmation_deadline active_publication revision_job_identity import_job_version deleted_file_retention oss_nonnegative_sizes message_participants conversation_preview presence_owner answer_required answer_thread comment_tree changelog_category_owner unversioned_resource_reference detail_lineage detail_binding_owner detail_version_owner outbox_valid_claim outbox_valid_ack export_lease export_ready presence_expiry outbox_publishing_expiry user_quota_history busy_preparation_key busy_upload_key busy_multipart_key busy_reservation_key server_heat_desc server_heat_asc server_mod_identifier_search server_approved_mod_search server_raw_mod_search snapshot_metrics_insert snapshot_metrics_update parent_option_page update_review_total") {
		if !strings.Contains(ddl, name) {
			t.Errorf("missing %s", name)
		}
	}
}

func TestF01AnchoredReleases(t *testing.T) {
	for _, v := range []struct {
		gen int
		sql []string
	}{{177, prior177()}, {180, generation180Baseline()}} {
		t.Run(fmt.Sprint(v.gen), func(t *testing.T) {
			ctx := t.Context()
			pool := newBaselineTestDatabase(t, ctx)
			tx, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(ctx)
			installPriorSchema(t, ctx, tx, v.gen, definitionFingerprint(v.sql), v.sql)
			if _, err = tx.Exec(ctx, `insert into notifications(id,kind) values(77001,'system');
 insert into notification_read_watermarks(user_id,max_notification_id,read_at,visibility_snapshot)
 select id,77001,now(),pg_current_snapshot() from users;
 insert into experience_transactions(user_id,amount_delta,experience_after,reason) select id,9,9,'fixture' from users;
 update user_lifetime_experience set total=1`); err != nil {
				t.Fatal(err)
			}
			if err = tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			// Simulate an interrupted preparation, then an index substituted by name.
			c, err := pool.Acquire(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if err = prepareSearch181(ctx, c, v.gen); err != nil {
				c.Release()
				t.Fatal(err)
			}
			c.Release()
			exec, _ := coreChecks(t, ctx, pool)
			exec("drop index pending181_catalog_search_tags;create index pending181_catalog_search_tags on catalog_tags(entity_id)")
			if err = InitializeOrUpgrade(ctx, pool); err == nil || !strings.Contains(err.Error(), "unexpected staged index") {
				t.Fatalf("accepted staged drift: %v", err)
			}
			exec("drop index pending181_catalog_search_tags")
			var original string
			if err = pool.QueryRow(ctx, "select revision_xid::text from notifications where id=77001").Scan(&original); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if err = InitializeOrUpgrade(ctx, pool); err != nil {
					t.Fatal(err)
				}
			}
			_, check := coreChecks(t, ctx, pool)
			check("select exists(table notification_read_watermarks) and revision_xid::text='" + original + "' from notifications where id=77001")
			check("select bool_and(total=9) from user_lifetime_experience")
			check("select to_regnamespace('mcmods_search_181') is null and not exists(select from pg_class where left(relname,11)='pending181_') and not exists(select from pg_index where not indisvalid or not indisready)")
		})
	}
}

func TestF01PopulatedUpgrade(t *testing.T) {
	ctx := t.Context()
	pool := newBaselineTestDatabase(t, ctx)
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	installPriorSchema(t, ctx, tx, 176, generation176Definition, generation176Baseline())
	var data bytes.Buffer
	if err = png.Encode(&data, image.NewNRGBA(image.Rect(0, 0, 4, 4))); err != nil {
		t.Fatal(err)
	}
	uri := "data:image/png;base64," + base64.StdEncoding.EncodeToString(data.Bytes())
	_, err = tx.Exec(ctx, `insert into users(id,username,email,password_hash) select n,'test'||n,n||'@example.test','x' from generate_series(901,903)n;
 insert into realtime_connection_leases select n::text,901,'abc',now()+interval '1 day' from generate_series(1,2049)n;
 insert into economy_operation_receipts(user_id,operation_key,intent,response) values(901,'old','["debit",5]','{"ok":true}');
 insert into notifications(id,kind,recipient_id) values(902,'system',null),(903,'follow',901);
 insert into notification_actors(notification_id,actor_id) values(903,902),(903,903);
 insert into broadcast_email_fanouts values(902,'old',901,903,'subject','body');
 insert into nats_outbox(event_id,event_type,subject,aggregate_type,aggregate_id,payload,operation_id)
 values('broadcast-old-user-901','notification.email.requested','notifications','user','901','{}','broadcast-email:old:901');
 insert into site_changelogs(id,change_date) values(901,current_date);
 insert into site_changelog_translations(changelog_id,locale,title,body_markdown,status) values
 (901,'en-US','hi','## **News**','published'),(901,'fr-FR','draft','hidden','draft');
 insert into site_page_translations(page_id,locale,title,body_markdown,status,revision)
 select id,'test','legacy','[sticker:test:live]','published',42 from site_pages where code='about';
 insert into experience_transactions(user_id,amount_delta,experience_after,reason) values(901,9,9,'earn'),(901,-2,7,'spend');
 insert into user_drafts(user_id,draft_key,project_key,kind,edit_url,payload,expires_at) values(901,'draft','old','mod','/edit','{}',now());
 insert into ai_tasks(task_uid,task_type,quota_reserved_tokens,created_by) values('paid','test',123,901);
 insert into ai_task_logs(event,payload) values
 ('provider_request_usage','{"taskId":"bad","state":"settled","inputTokens":99,"outputTokens":1,"costMicros":1000,"provider":"p","model":"p/m","user":"u"}'),
 ('provider_request_usage','{"taskId":0,"state":"reserved","reservedTokens":5,"reservedCostMicros":8,"provider":"p","model":"p/m","user":"u"}'),
 ('provider_request_usage','{"taskId":"9223372036854775808"}');
 insert into mods(id,project_code,slug,primary_name,review_status) values(901,'modtest01','test','Test','approved');
 insert into comments(id,target_type,target_id,author_id,body) values(901,'mod',901,901,'active comment');
 insert into modpacks(public_id,slug,primary_name) values('oldpack01','  ','Test'),('oldpack02','oldpack01','Busy');
 insert into oss_files(id,object_key) values(901,'test-archive'),(902,'cover'),(903,'gallery');
 insert into oss_files(id,object_key,stored_sha256,size_bytes,source,content_type,scan_status,bucket,endpoint,region)
 select n,'texture'||n,repeat('a',64),32,'minecraft_texture_derived','image/png','trusted_generated','bucket','endpoint','region' from generate_series(904,905)n;
 insert into skin_texture_blobs(hash,oss_file_id,object_key,width,height,size_bytes) values(repeat('a',64),904,'texture904',64,64,32);
 insert into blueprints(id,owner_id,source_format,status) values(901,901,'schem','deleted');
 insert into blueprint_job_artifacts(blueprint_id,attempt,role,file_id,bucket,endpoint,region,object_key,status) values(901,1,'cover',902,'b','e','r','cover','active');
 insert into project_external_sources(id,project_route_id,source_type,external_project_id,external_project_url,verified_at)
 select 901,id,'modrinth','test','https://example.test',now() from public_routes where public_id='modtest01';
 insert into project_auto_update_settings(id,project_route_id,update_kind,source_type,interval_code,enabled)
 select 901,id,'changelog','modrinth','week',true from public_routes where public_id='modtest01';
 insert into project_auto_update_runs(setting_id,status) values(901,'pending');
 insert into project_files(project_type,project_internal_id,oss_file_id,file_name,status) values('mod',901,901,'old','deleted');
 insert into mod_content_versions(id,mod_id,minecraft_versions) values(901,901,array['1.21']);
 insert into catalog_import_packages(id,sha256,archive_file_id,archive_name,schema_version,exporter_version,minecraft_version,loader,manifest,uploaded_by)
 values('p',repeat('a',64),901,'archive','1','1','1.21','forge','{}',901);
 insert into catalog_import_jobs(id,mod_id,package_id,target_version_id,importer_version,status) values('j',901,'p',901,'1','confirmation_required');
 insert into catalog_import_revisions(id,mod_id,package_id,job_id,target_version_id,revision_no,minecraft_version,loader,exporter_version,source_namespace,status,activated_at,is_active)
 select 'r'||n,901,'p','j',901,n,'1.21','forge','1','test',case when n=3 then 'ready' else 'superseded' end,now(),n=3 from generate_series(1,3)n;
 insert into catalog_import_capabilities(revision_id,capability_id,status) values('r1','c','yes'),('r2','c','no');
 insert into catalog_entities(id,identity_key,entity_type) values(901,'test-item','resource'),(902,'test-type','recipe_type'),(903,'test-recipe','recipe');
 insert into game_resources(entity_id,kind_code,canonical_id,namespace,resource_path) values(901,'minecraft.item','test:item','test','item');
 insert into resource_import_snapshots(id,resource_id,revision_id,registry,names) values('s1',901,'r1','item','[]'),('s2',901,'r2','item','null');
 insert into recipe_types(entity_id,canonical_id) values(902,'test:type');
 insert into recipes(entity_id,recipe_type_id,semantic_fingerprint,identity_source) values(903,902,'test','import');
 insert into recipe_import_snapshots(id,recipe_id,revision_id,source_recipe_id,source_id_kind,source_recipe_key,recipe_collection_path)
 values('old',903,'r1','test','manual','t','item'),('new',903,'r3','test','manual','t','item');
 insert into mod_metadata_import_jobs(user_id,provider,source_url,status) values(901,'modrinth','same','queued'),(901,'modrinth','same','running')`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = tx.Exec(ctx, `insert into minecraft_servers(slug,address,normalized_address,handshake_host,connect_host,connect_port,name,primary_tag,submitted_by,icon_data_uri)
 select 's'||n,'localhost','s'||n,'localhost','localhost',25565,'test','survival',901,case when n=3 then 'broken' when n=4 then repeat('a',50000) else $1 end from generate_series(1,4)n`, uri)
	if err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	exec, check := coreChecks(t, ctx, pool)
	if err = InitializeOrUpgrade(ctx, pool); err == nil || !strings.Contains(err.Error(), "2049 live") {
		t.Fatalf("missing lease drain: %v", err)
	}
	check("select generation=176 from schema_metadata")
	exec("update realtime_connection_leases set expires_at=now()-interval '1 day'")
	exec(`insert into mods(id,project_code,slug,primary_name) values(902,'modtest02','other','Other');
 insert into mod_gallery_images(mod_id,oss_file_id) values(901,903),(902,903)`)
	if err = InitializeOrUpgrade(ctx, pool); err == nil || !strings.Contains(err.Error(), "shared gallery files") {
		t.Fatalf("missing gallery preflight: %v", err)
	}
	check("select count(*)=2 from mod_gallery_images")
	exec("delete from mod_gallery_images where mod_id=902")
	for range 2 {
		if err = InitializeOrUpgrade(ctx, pool); err != nil {
			t.Fatal(err)
		}
	}
	for _, q := range []string{
		"select not exists(table realtime_connection_leases)",
		"select description like '%inherit%' and translations->'zh-CN'->>'description' like '%继承%' and not permission_granting from creator_role_definitions where code='contributor'",
		"select count(*)=2 from skin_texture_locations where blob_hash=repeat('a',64)",
		"select retire_at>now() and not legal_hold from blueprint_job_artifacts where file_id=902",
		"select source_id=901 and binding_generation=1 and execution_generation=1 and status='pending' from project_auto_update_runs where setting_id=901",
		"select count(*)=1 from project_gallery_owners where file_id=903",
		"select count(*)=1 and bool_and(encode(sha256(png),'hex')=digest) from minecraft_server_icons",
		"select count(icon_digest)=2 from minecraft_servers",
		"select count(*)=4 and count(*) filter(where reason like 'invalid%')=2 from migration_evidence where kind='server_icon'",
		"select intent_digest=sha256(convert_to(intent::text,'UTF8')) and response is not null and completed_at is not null from economy_operation_receipts where operation_key='old'",
		"select last_user_id=901 and enqueued=1 from broadcast_email_fanouts join broadcast_mail_status using(notification_id) where notification_id=902",
		"select count(*)=1 from nats_outbox where event_type='notification.broadcast_email.batch'",
		"select actor_count=2 from notifications where id=903",
		"select total=9 from user_lifetime_experience where user_id=901",
		"select published_revision=42 and published_title='legacy' from site_page_translations where locale='test'",
		"select published_summary='News' from site_changelog_translations where changelog_id=901 and locale='en-US'",
		"select published_revision=0 from site_changelog_translations where changelog_id=901 and locale='fr-FR'",
		"select quota_channel='user' from ai_tasks where task_uid='paid'",
		"select count(*)=12 and bool_and(tokens=105 and cost_micros=1008 and requests=2) from ai_quota_periods",
		"select count(*)=2 from migration_evidence where kind='ai_task_id'",
		"select count(*)=1 from comment_closure where ancestor_id=901 and descendant_id=901 and depth=0",
		"select heat_due_at<=now() from comments where id=901",
		"select slug='oldpack01-1' from modpacks where public_id='oldpack01'",
		"select retain_until>now() and check_after is not null from project_files where oss_file_id=901",
		"select confirmation_expires_at<=now() from catalog_import_jobs where id='j'",
		"select count(*)=2 and bool_and(revision_id<>'r3') from catalog_import_capabilities",
		"select count(*)=2 from recipe_import_versions where version_code='1.21' and recipe_id=903",
		"select count(*)=2 from migration_evidence where kind='import_names'",
		"select count(*)=2 and count(*) filter(where status='running')=1 and count(*) filter(where status='failed')=1 from mod_metadata_import_jobs",
	} {
		check(q)
	}
	exec(`insert into mod_content_versions(id,mod_id) values(902,902);
 insert into mod_resource_bindings(resource_id,mod_id) values(901,901);
 insert into mod_resource_version_details(resource_id,version_id,projection_source,import_source_kind,import_source_namespace,import_revision_id)
 select 901,901,'import',source_kind,source_namespace,id from catalog_import_revisions where id='r3';
 insert into unresolved_resource_references(source_entity_id,field_path,kind_code,raw_resource_id) values(901,'path','item','raw')`)
	check("select owner_mod_id=901 and length(import_generation)=36 from mod_resource_version_details where version_id=901")
	for _, bad := range []string{
		"update catalog_import_jobs set target_version_id=902 where id='j'",
		"update catalog_import_revisions set target_version_id=902 where id='r1'",
		"update catalog_import_revisions set status='rejected' where id='r3'",
		"update catalog_import_jobs set confirmation_expires_at=null where id='j'",
		"update mod_resource_version_details set import_revision_id='missing' where resource_id=901",
		"insert into mod_resource_version_details(resource_id,version_id) values(901,902)",
		"insert into unresolved_resource_references(source_entity_id,field_path,kind_code,raw_resource_id) values(901,'path','item','raw')",
		"update resource_import_snapshots set names='[]' where id='s1'",
		"update project_files set check_after=null where oss_file_id=901",
	} {
		reject181(t, ctx, pool, bad)
	}
	exec(`delete from user_drafts where user_id=901;delete from notification_actors where actor_id=902;
 update site_page_translations set body_markdown='new draft',status='draft' where locale='test'`)
	check("select generation=2 from draft_generations where user_id=901")
	check("select actor_count=1 from notifications where id=903")
	check("select count(*)=1 from sticker_content_references where sticker_code='live' and source_field='published_body'")
	exec("update site_page_translations set published_revision=0 where locale='test'")
	check("select not exists(select from sticker_content_references where sticker_code='live')")
}

func reject181(t *testing.T, ctx context.Context, pool *pgxpool.Pool, q string) {
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err = tx.Exec(ctx, q); err == nil {
		_, err = tx.Exec(ctx, "set constraints all immediate")
	}
	if err == nil {
		t.Fatalf("accepted %s", q)
	}
	type state interface{ SQLState() string }
	if e, ok := err.(state); !ok || !strings.HasPrefix(e.SQLState(), "23") {
		t.Fatalf("not an integrity rejection for %s: %v", q, err)
	}
}

func TestF01IntegrityAndProjections(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	pool := newBaselineTestDatabase(t, ctx)
	if err := Initialize(ctx, pool); err != nil {
		t.Fatal(err)
	}
	exec, check := coreChecks(t, ctx, pool)
	exec(`insert into users(id,username,email,password_hash) select n,'test'||n,n||'@example.test','x' from generate_series(901,903)n;
 insert into direct_conversations(id,user_low_id,user_high_id) values(901,901,902),(902,901,903);
 insert into direct_messages(id,conversation_id,sender_id,recipient_id,body) values(901,901,901,902,'a');
 insert into auth_sessions(session_hash,user_id,auth_version,expires_at) values(sha256('key'),901,1,now());
 insert into mods(id,project_code,slug,primary_name,review_status) values(901,'modtest01','test','Test','approved'),(902,'modtest02','next','Next','approved');
 insert into comments(id,target_type,target_id,author_id,body) values(901,'mod',901,901,'test');
 insert into comment_closure values(901,901,0);
 insert into comments(id,target_type,target_id,parent_id,root_id,depth,author_id,body) values(902,'mod',901,901,901,1,902,'reply');
 insert into comment_closure values(901,902,1),(902,902,0);
 insert into audit_events(aggregate_type,aggregate_key,action,ip,user_agent) values('test','key','test','192.0.2.1','agent')`)
	for _, q := range []string{
		"insert into direct_messages(conversation_id,sender_id,recipient_id,body)values(901,901,903,'b')",
		"update direct_conversations set last_message_id=901 where id=902",
		"insert into oss_files(object_key,size_bytes) values('invalid',-1)",
		"insert into oss_files(object_key,source_size_bytes) values('invalid',-1)",
		"insert into user_presence_sessions(session_hash,user_id) values(sha256('key'),902)",
		"insert into comments(target_type,target_id,parent_id,root_id,depth,author_id,body) values('mod',902,901,901,1,902,'invalid')",
		"update comments set target_id=902 where id=901",
		"update comments set parent_id=null,root_id=null,depth=0 where id=902",
		"update comments set target_id=902 where id=902",
		"insert into nats_outbox(subject,event_id,operation_id,aggregate_type,aggregate_id,payload,status) values('test','a','b','user','1','{}','publishing')",
		"insert into nats_outbox(subject,event_id,operation_id,aggregate_type,aggregate_id,payload,status) values('test','a','b','user','1','{}','published')",
	} {
		reject181(t, ctx, pool, q)
	}
	check("select count(*)=1 from audit_events e join event_client_details d on d.event_id=e.id where e.ip='' and e.user_agent='' and d.ip='192.0.2.1'")
	check(`with expected(idx,tbl,first_key) as (values
 ('outbox_publishing_expiry','nats_outbox','locked_at'),('presence_expiry','user_presence_sessions','last_active_at'),
 ('smtp_review_page','processed_events','processed_at'),('busy_multipart_key','oss_multipart_sessions','object_key'),
 ('busy_reservation_key','oss_user_upload_quota_reservations','object_key'),('busy_upload_key','oss_upload_capabilities','object_key'),
 ('busy_preparation_key','oss_upload_byte_bindings','upload_object_key'),('user_quota_history','ai_tasks','created_by'))
 select to_regclass('pending_email_reconciliation') is null and count(*)=8 from expected e join pg_index i
 on i.indrelid=to_regclass(e.tbl) and i.indexrelid=to_regclass(e.idx) and i.indisvalid and i.indisready and pg_get_indexdef(i.indexrelid,1,true)=e.first_key`)
	check("select catalog_search_grams('世界') @> catalog_search_grams('世') and not catalog_search_grams('世界') @> catalog_search_grams('中')")
	exec(`insert into content_popularity_lifetime_facts(object_route_id,page_count) select id,2147483648 from public_routes where public_id='modtest01'
 on conflict(object_route_id) do update set page_count=excluded.page_count;
 select refresh_content_popularity(id) from public_routes where public_id='modtest01'`)
	check("select page_count=2147483648 from content_popularity_stats p join public_routes r on r.id=p.object_route_id where r.public_id='modtest01'")
	exec(`insert into simple_projects(id,slug,project_type,primary_name,review_status) values(901,'addon-test','addon','Addon','approved');
 insert into simple_project_parent_refs(id,project_id,target_type,target_id) values(901,901,'mod',901);
 update mods set primary_name='Rename' where id=901`)
	check("select facet_label='Rename' and ref_count=1 from parent_facet_options where facet_key='mod:test'")
	exec("update mods set review_status='pending' where id=901")
	check("select not exists(select from parent_facet_options where facet_key='mod:test')")
	exec(`insert into community_posts(id,author_id,kind,category,title,source_locale) values(901,901,'discussion','general','Post','en-US');
 insert into content_revisions(id,aggregate_type,aggregate_key,revision_no,snapshot,snapshot_hash) values(901,'post','test',1,'{}','a'),(902,'post','test',2,'{}','b');
 insert into community_post_translations(post_id,locale,title,body_markdown,source_revision_id,glossary_hash)
 values(901,'en-US','Post','[sticker:test:old]',901,'a'),(901,'en-US','Post','[sticker:test:new]',902,'b');
 delete from community_post_translations where source_revision_id=902`)
	check("select count(*)=1 and bool_and(sticker_code='old') from sticker_content_references where source_type='community_post_translations'")
	reject181(t, ctx, pool, "update community_posts set resolution_status='answered',resolved_at=now() where id=901")
	reject181(t, ctx, pool, "update community_posts set resolution_status='answered',resolved_at=now(),accepted_comment_id=901 where id=901")
	exec(`insert into project_changelog_categories(id,object_route_id,default_locale)
 select 901,id,'en-US' from public_routes where public_id='modtest01'`)
	reject181(t, ctx, pool, `insert into project_changelogs(object_route_id,category_id,event_at,project_version,default_locale,created_by)
 select id,901,now(),'test','en-US',901 from public_routes where public_id='modtest02'`)
	exec(`insert into project_changelogs(object_route_id,category_id,event_at,project_version,default_locale,created_by)
 select id,901,now(),'test','en-US',901 from public_routes where public_id='modtest01';
 delete from project_changelog_categories where id=901`)
	check("select category_id is null and object_route_id is not null from project_changelogs where project_version='test'")
	exec(`insert into favorite_modpack_export_tasks(owner_user_id,collection_public_id_snapshot,pack_name,pack_version_id,minecraft_version,loader_type)
 values(901,'sample001','test','pack1','1.21','forge')`)
	reject181(t, ctx, pool, "update favorite_modpack_export_tasks set status='processing'")
	reject181(t, ctx, pool, "update favorite_modpack_export_tasks set status='ready'")
	for _, drift := range []string{
		"alter table oss_upload_byte_bindings drop constraint oss_upload_byte_bindings_file_fk,add constraint oss_upload_byte_bindings_file_fk foreign key(owner_id) references oss_files(id) on delete restrict",
		"drop index oss_upload_byte_bindings_committed_upload;create table impostor(like oss_upload_byte_bindings);create unique index oss_upload_byte_bindings_committed_upload on impostor(bucket,endpoint,upload_object_key) where status='committed'",
	} {
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = tx.Exec(ctx, drift); err != nil {
			tx.Rollback(ctx)
			t.Fatal(err)
		}
		err = RequireOSSUploadByteBindingSchema(ctx, tx)
		tx.Rollback(ctx)
		if err == nil || !strings.Contains(err.Error(), "incompatible OSS") {
			t.Fatalf("wrong relation accepted: %v", err)
		}
	}
	exec(`insert into user_role_bindings(user_id,role_id) select 901,min(id) from roles;
 insert into user_permissions(user_id,permission_id) select 901,min(id) from permissions;
 create temp table principal_versions as select id,permission_version from users where id in(901,902);
 update user_role_bindings set user_id=902 where user_id=901;
 update user_permissions set user_id=902 where user_id=901`)
	check("select bool_and(u.permission_version=p.permission_version+2) from users u join principal_versions p using(id)")
	exec(`insert into unresolved_references(source_type,source_id,reference_type,raw_identifier,normalized_identifier)
 values('test',1,'tag','#test:example','#test:example'),('test',2,'tag','test:item:updated','test:item:updated');
 insert into catalog_entities(id,identity_key,entity_type) values(901,'tag','tag');
 insert into catalog_tags(entity_id,registry,canonical_id) values(901,'test:item','test:example');
 update catalog_tags set canonical_id='updated' where entity_id=901`)
	check("select count(*)=2 from unresolved_references where status='resolved' and resolved_id=901 and source_type='test'")
	raw, err := os.ReadFile("../../local-lab/checks.sql")
	if err != nil {
		t.Fatal(err)
	}
	_, tail, found := strings.Cut(string(raw), "DO $verify$")
	body, _, end := strings.Cut(tail, "$verify$;")
	if !found || !end {
		t.Fatal("missing recovery gate")
	}
	gate := "DO $verify$" + strings.ReplaceAll(body, "__GENERATION__", fmt.Sprint(schemaGeneration)) + "$verify$;"
	exec(`insert into dead_letter_events(event_id,event_type,subject,payload,failure_stage,operation_id,replayed_at)
 values('dlq','test','test','{}','test','root',now())`)
	if _, err := pool.Exec(ctx, gate); err == nil || !strings.Contains(err.Error(), "lacks its original outbox") {
		t.Fatalf("missing root passed: %v", err)
	}
	exec(`insert into nats_outbox(subject,event_id,operation_id,aggregate_type,aggregate_id,payload) values('test','dlq','root','user','1','{}')`)
	exec(gate)
	exec("alter table direct_messages disable trigger all")
	if err := VerifySchema(ctx, pool); err == nil || !strings.Contains(err.Error(), "foreign key triggers") {
		t.Fatalf("failed to detect FK drift: %v", err)
	}
	exec("alter table direct_messages enable trigger all")
	if err := VerifySchema(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "select 1"); err != nil {
		t.Fatal(err)
	}
}
