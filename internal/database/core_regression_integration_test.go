package database

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

func coreChecks(t *testing.T, ctx context.Context, p *pgxpool.Pool) (func(string), func(string)) {
	exec := func(q string) {
		t.Helper()
		if _, err := p.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	check := func(q string) {
		t.Helper()
		var ok bool
		if err := p.QueryRow(ctx, q).Scan(&ok); err != nil || !ok {
			t.Fatalf("expected true: %s: %v", q, err)
		}
	}
	return exec, check
}

func TestOperationMigrationAndRestoreIntegration(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	pool := newBaselineTestDatabase(t, ctx)
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	installPriorSchema(t, ctx, tx, 175, "0abc51409db422697e4e350450e4293c6dcdaf84c3d04eda1d6791515471c988", append(generation174Statements(), generation175UpgradeStatements()...))
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	exec, check := coreChecks(t, ctx, pool)
	exec(`insert into nats_outbox(aggregate_type,aggregate_id,event_id,subject,event_type,status,payload,published_at)
 select 'user','42','old-'||i,'notifications',case when i=2 then 'notification.email.requested' else 'notifications.system' end,'published','{}',now() from generate_series(1,2101)i;
 update nats_outbox set event_type='notification.direct_message_email.requested' where event_id in ('old-4','old-5');
 update nats_outbox set payload='{"action":"email"}' where event_id='old-6';
 insert into processed_events(consumer,event_id,event_type)values('notifications.system','old-1','notifications.system'),
 ('notifications.system','old-4','notifications.system'),('notification.email','old-5','accepted');
 insert into notifications(kind,source_event_id) values('system','old-7');
 insert into dead_letter_events(event_id,event_type,subject,payload,failure_stage) values('old-3','notifications.system','notifications','{}','handler')`)
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	err = prepareOperationColumns(ctx, conn, 175)
	conn.Release()
	if err != nil {
		t.Fatal(err)
	}
	exec(`insert into nats_outbox(aggregate_type,aggregate_id,event_id,subject,payload)values('user','42','during','notifications','{}')`)
	check(`select bool_and(operation_id=event_id) and count(operation_id)=2102 from nats_outbox`)
	check(`select count(*)=4 and bool_and(convalidated) from pg_constraint
 where conrelid in ('dead_letter_events'::regclass,'nats_outbox'::regclass)
 and conname in ('operation_present','nats_outbox_operation_id_check','dead_letter_events_operation_id_check')`)
	if err = InitializeOrUpgrade(ctx, pool); err != nil {
		t.Fatal(err)
	}
	check(`select count(*) filter(where consumed_at is not null)=3 and count(check_after)=2097 and count(*) filter(where status='pending')=1 from nats_outbox`)
	check(`select count(*)=3 and bool_and(event_type='reconcile_required') from processed_events
 where event_id in ('old-2','old-4','old-6') and consumer='notification.email'`)
	check(`select count(*)=3 and bool_and(consumed_at is not null and check_after is null) from nats_outbox where event_id in ('old-1','old-5','old-7')`)
	check(`select check_after is null from nats_outbox where event_id='old-3'`)
	check(`select to_regclass('operation_backfill') is null and to_regclass('pending_operation_identity') is null`)

	exec(`delete from notifications where source_event_id='old-7';
 insert into users(id,username,email,password_hash) values(901,'restore','r@example.test','x');
 insert into notifications(id,kind) values(901,'system'),(902,'system'),(903,'system')`)
	exec(`insert into notification_read_watermarks(user_id,max_notification_id,read_at,visibility_snapshot) values(901,903,now(),pg_current_snapshot());
 insert into notification_receipts(user_id,notification_id,read_at) values(901,902,null)`)
	exec(`update notifications set updated_at=now() where id=903;update notification_incarnation set cluster_id=-1`)
	if err = VerifySchema(ctx, pool); err == nil || !strings.Contains(err.Error(), "restore") {
		t.Fatalf("stale snapshot accepted: %v", err)
	}
	if err = CheckSchemaGeneration(ctx, pool); err == nil {
		t.Fatal("restored database reported ready")
	}
	if err = InitializeOrUpgrade(ctx, pool); err != nil {
		t.Fatal(err)
	}
	check(`select not exists(table notification_read_watermarks) and count(*)=2 and count(*) filter(where n.id=901 and read_at is not null and n.revision_xid=r.read_revision_xid)=1 and count(*) filter(where n.id=902 and read_at is null)=1 from notification_receipts r join notifications n on r.notification_id=n.id`)
	if err = VerifySchema(ctx, pool); err != nil {
		t.Fatal(err)
	}
}

func TestCoreProjectionsAndQuotaIntegration(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	pool := newBaselineTestDatabase(t, ctx)
	if err := Initialize(ctx, pool); err != nil {
		t.Fatal(err)
	}
	exec, check := coreChecks(t, ctx, pool)
	exec(`insert into users(id,username,email,password_hash) values(901,'quota','q@example.test','x');
 begin;set local timezone='America/Los_Angeles';
 insert into oss_files(id,uploader_id,object_key,created_at,size_bytes,status)values(901,901,'manual-key','2026-06-03 00:10+00',12,'active');commit`)
	check(`select active_stored_bytes=12 from oss_user_daily_quota_usage where user_id=901 and usage_date='2026-06-03'`)
	exec(`begin;set local timezone='Pacific/Kiritimati';
 select rebuild_oss_user_daily_quota_usage(901,'2026-06-03');
 update oss_files set size_bytes=35 where id=901;commit`)
	check(`select active_stored_bytes=35 from oss_user_daily_quota_usage where user_id=901 and usage_date='2026-06-03'`)
	exec(`insert into community_posts(id,author_id,kind,category,title,source_locale,review_status) values(901,901,'discussion','general','Post','zh-CN','approved');
 insert into skin_texture_blobs(hash,oss_file_id,object_key,width,height,size_bytes) values(repeat('a',64),901,'manual-key',64,64,35);
 insert into skin_assets(id,blob_hash,owner_id,kind,display_name,downloads,visibility,review_status) values(901,repeat('a',64),901,'skin','Skin',7,'public','approved');
 insert into comment_target_counts(target_type,target_id,target_version_key,visible_count) values('community_post',901,0,8);
 insert into content_view_daily(object_route_id,views) select id,55 from public_routes where entity_type in ('community_post','skin') and internal_id=901;
 select refresh_content_popularity(id) from public_routes where entity_type in ('community_post','skin') and internal_id=901`)
	check(`select comment_count=8 and view_count=55 and heat_score>0 from community_post_catalog where id=901`)
	check(`select downloads=7 and view_count=55 and heat_score>0 from skin_public_catalog where asset_id=901`)
	exec(`insert into mods(id,project_code,slug,primary_name,review_status)values(901,new_public_id(),'remove-me','Disposable','approved');
 insert into content_view_daily(object_route_id,views) select id,19 from public_routes where entity_type='mod' and internal_id=901;
 insert into content_download_counters(object_route_id,owner_id,downloads) select id,901,14 from public_routes where entity_type='mod' and internal_id=901;
 insert into content_project_pages(object_route_id,page_hash) select id,sha256('first') from public_routes where entity_type='mod' and internal_id=901;
 insert into content_project_pages(object_route_id,page_hash) select id,sha256('second') from public_routes where entity_type='mod' and internal_id=901;
 delete from content_project_pages where page_hash=sha256('second')`)
	check(`select page_count=1 and download_count=14 from content_popularity_lifetime_facts where object_route_id=(select id from public_routes where entity_type='mod' and internal_id=901)`)
	exec(`delete from mods where id=901`)
	check(`select not exists(select from public_routes where entity_type='mod' and internal_id=901)`)
	exec(`insert into content_revisions(id,aggregate_type,aggregate_key,revision_no,snapshot,snapshot_hash) values(901,'draft','draft',1,'{}','test');
 insert into change_requests(id,public_id,aggregate_type,aggregate_key,proposed_revision_id) values(901,'change901','draft','draft',901);
 insert into minecraft_servers(id,public_id,slug,address,normalized_address,handshake_host,connect_host,connect_port,name,primary_tag,submitted_by)
 values(901,'server901','draft-901','draft.test','draft.test','draft.test','draft.test',25565,'Draft','survival',901);
 insert into user_drafts(user_id,draft_key,project_key,kind,edit_url,payload,expires_at,submitted_status,submitted_at,
 change_request_id,review_target_type,review_target_id,completion_key) values
 (901,'one','project','test','/draft','{}',now()+interval '1 day','approved',now(),901,'',null,'change:change901'),
 (901,'two','project','test','/draft','{}',now()+interval '1 day','approved',now(),901,'',null,null),
 (901,'three','project','test','/draft','{}',now()+interval '1 day','pending',now(),null,'server',901,null);
 delete from change_requests where id=901;
 delete from minecraft_servers where id=901`)
	check(`select count(*)=3 and count(completion_key)=3 and bool_and(change_request_id is null and review_target_id is null
 and completion_key=case draft_key when 'one' then 'change:change901' when 'two' then 'change:change901:'||public_id
 else 'server:server901:'||public_id end) from user_drafts where user_id=901`)
	check(`select count(*)>=11 and bool_and(coalesce(definition#>>'{entryTypes,1,names,zh-CN}','') not in ('',i18n_key)
 and coalesce(definition#>>'{entryTypes,1,names,zh-TW}','') not in ('',i18n_key)) from mod_content_templates
 where builtin and definition#>'{entryTypes,1}' is not null`)
	exec(`insert into mods(id,project_code,slug,primary_name) values(902,new_public_id(),'draft-a','A'),(903,new_public_id(),'draft-b','B');
 insert into mod_content_versions(id,mod_id,label) values(902,902,'first')`)
	section := `insert into mod_content_sections(mod_id,version_id,template_id,display_mode)
 select $1,902,id,'compact' from mod_content_templates where builtin and code='item_block'`
	var fk *pgconn.PgError
	if _, err := pool.Exec(ctx, section, 903); !errors.As(err, &fk) || fk.ConstraintName != "section_mod_version" {
		t.Fatal("cross-project section not rejected by its composite foreign key", err)
	}
	if tag, err := pool.Exec(ctx, section, 902); err != nil || tag.RowsAffected() != 1 {
		t.Fatal("same-project section was not inserted", err)
	}
	exec(`insert into permission_audit_logs(action,operator_id,created_at) values('old',901,now()-interval '12 years'),('new',901,now())`)
	for _, bad := range []string{`delete from permission_audit_logs where operator_id=901`, `update permission_audit_logs set action='overwrite' where operator_id=901`, `delete from users where id=901`} {
		if _, err := pool.Exec(ctx, bad); err == nil {
			t.Fatal("allowed immutable history mutation", bad)
		}
	}
	check(`select count(*)=2 from permission_audit_logs where operator_id=901`)
	exec(`delete from permission_audit_logs where operator_id=901 and action='old'`)
	check(`select count(*)=1 from permission_audit_logs where operator_id=901`)
	exec(`select nextval('users_id_seq')`)
	if err := VerifySchema(ctx, pool); err != nil {
		t.Fatal("sequence position changed catalog", err)
	}
	exec(`alter sequence users_id_seq increment by 7`)
	if err := VerifySchema(ctx, pool); err == nil || !strings.Contains(err.Error(), "catalog differs") {
		t.Fatal("sequence configuration drift ignored", err)
	}

}

func TestSeedPermissionTypesAreExplicit(t *testing.T) {
	expected := map[string]string{"shop.purchase": "write", "content.review": "moderation", "comment.pin": "moderation", "activity.read": "read"}
	seen := map[string]bool{}
	for _, p := range seedPermissions {
		if seen[p.Code] || p.AccessType == "" {
			t.Fatalf("duplicate or untyped permission %q", p.Code)
		}
		seen[p.Code] = true
		if want, ok := expected[p.Code]; ok {
			if p.AccessType != want {
				t.Errorf("%s: %s", p.Code, p.AccessType)
			}
			delete(expected, p.Code)
		}
	}
	if len(expected) != 0 {
		t.Fatal(expected)
	}
}

func TestRetainedFactsAndCatalogInvalidationIntegration(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	db := newBaselineTestDatabase(t, ctx)
	if err := Initialize(ctx, db); err != nil {
		t.Fatal(err)
	}
	exec, _ := coreChecks(t, ctx, db)
	exec(`insert into users(id,username,email,password_hash,created_at,security_score) values
		(901,'writer','writer@example.test','x',now()-interval '100 days',90),
		(902,'editor','editor@example.test','x',now()-interval '100 days',90)`)

	t.Run("UTC trust window survives event pruning", func(t *testing.T) {
		exec, check := coreChecks(t, ctx, db)
		exec(`insert into user_activity_events(user_id,action_id,object_type_id,occurred_at)
			select 901,2,1,((now() at time zone 'UTC')::date-d)::timestamp at time zone 'UTC'
			from unnest(array[90,-1]) d`)
		check(`select recent_author_actions(901)=0 and content_user_trust(901)=1`)
		exec(`insert into user_activity_events(user_id,action_id,object_type_id,occurred_at)
			select 901,2,1,((now() at time zone 'UTC')::date-89)::timestamp at time zone 'UTC'
			from generate_series(1,20)`)
		check(`select recent_author_actions(901)=20 and content_user_trust(901)=1.2`)
		exec(`delete from user_activity_events where user_id=901`)
		check(`select recent_author_actions(901)=20 and content_user_trust(901)=1.2`)
	})

	t.Run("comment counts, unchanged scores and physical removal", func(t *testing.T) {
		exec, check := coreChecks(t, ctx, db)
		exec(`insert into community_posts(id,author_id,kind,category,title,source_locale,review_status)
			values(901,901,'discussion','general','Post','zh-CN','approved');
			insert into comments(id,author_id,public_id,target_type,target_id,body,status)
			values(901,902,'cmt000901','community_post',901,'A visible comment','published');
			do $$ declare prior tid; begin
				perform refresh_comment_heat(901);
				select ctid into strict prior from comments where id=901;
				perform refresh_comment_heat(901);
				if prior<>(select ctid from comments where id=901) then raise exception 'unchanged comment rewritten';end if;
			end $$;
			select refresh_content_popularity(id) from public_routes where entity_type='community_post' and internal_id=901`)
		check(`select comment_count=1 and heat_score>0 from community_post_catalog where id=901`)
		exec(`delete from content_stats_refresh_queue;
			update comments set status='hidden' where id=901`)
		check(`select refresh_popularity from content_stats_refresh_queue q join public_routes r on q.object_route_id=r.id
			where r.entity_type='community_post' and r.internal_id=901`)
		exec(`select refresh_content_popularity(id) from public_routes where entity_type='community_post' and internal_id=901;
			delete from comments where id=901`)
		check(`select comment_count=0 and heat_score=0 from community_post_catalog where id=901`)
		check(`select not exists(select from public_routes where public_id='cmt000901')
			and not exists(select from content_subjects where subject_type='comment' and subject_id=901)
			and exists(select from public_id_registry where public_id='cmt000901')`)
	})

	t.Run("orphaned, rebound and removed submissions", func(t *testing.T) {
		exec, check := coreChecks(t, ctx, db)
		exec(`insert into mods(id,project_code,slug,primary_name,submitted_by) values(901,'mod000901','rebind','Mod',901);
			update mods set submitted_by=null where id=901`)
		const fact = ` from user_content_creation_facts where content_type='mod' and object_key='mod000901'`
		check(`select user_id=901 and not current_exists and deleted_at is not null` + fact)
		exec(`update mods set submitted_by=902 where id=901`)
		check(`select user_id=902 and current_exists and deleted_at is null` + fact)
		exec(`update mods set submitted_by=null where id=901; delete from mods where id=901`)
		check(`select user_id=902 and not current_exists` + fact)
	})

	t.Run("creator translation and claim changes", func(t *testing.T) {
		exec, check := coreChecks(t, ctx, db)
		exec(`insert into creators(id,kind,name,normalized_name) values(901,'author','Author','author'),(902,'team','Team','team');
			delete from search_index_queue;
			insert into content_localizations(subject_type,subject_id,locale,content_markdown)
			values ('author',901,'zh-CN','author translation'),('team',902,'zh-CN','team translation')`)
		check(`select count(*)=2 from search_index_queue where document_type='creator' and document_id in (901,902)`)
		for _, statement := range []string{
			`insert into creator_claims(creator_id,user_id,status) values(901,902,'approved')`,
			`update creator_claims set status='revoked' where creator_id=901`,
			`delete from creator_claims where creator_id=901`,
		} {
			exec(`delete from search_index_queue; ` + statement)
			check(`select count(*)=1 from search_index_queue where document_type='creator' and document_id=901 and operation='upsert'`)
		}
	})
}
