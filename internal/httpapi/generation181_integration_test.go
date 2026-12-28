package httpapi

import (
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestF01WatchCountEvaluatedOnce(t *testing.T) {
	q, _ := buildCommentWatchPageQuery(12, 20, "unread", "unread", &commentWatchPageCursor{ID: 9, UnreadCount: 2})
	if strings.Count(q, "from comment_watch_replies") != 1 || !strings.Contains(q, "visible_counts.n>0") || !strings.Contains(q, "user_blocks") {
		t.Fatal(q)
	}
}

func TestF01DataPaths(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	pool := newTEST018IsolatedDatabase(t, ctx)
	server := &Server{db: pool}
	exec := func(q string) {
		t.Helper()
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatal(q, err)
		}
	}
	check := func(q string) {
		t.Helper()
		var ok bool
		if err := pool.QueryRow(ctx, q).Scan(&ok); err != nil || !ok {
			t.Fatal(q, err)
		}
	}
	exec(`insert into users(id,username,email,password_hash) select n,'actor'||n,n||'@example.test','x' from generate_series(2001,2600)n;
 insert into mods(id,project_code,slug,primary_name,review_status) values(2001,'modtest01','test','Test','approved');
 insert into oss_files(id,object_key) values(2001,'archive');
 insert into mod_content_versions(id,mod_id) values(2001,2001),(2002,2001),(2003,2001);
 insert into catalog_import_packages(id,sha256,archive_file_id,archive_name,schema_version,exporter_version,minecraft_version,loader,manifest,uploaded_by)
 values('p',repeat('a',64),2001,'archive','1','1','1.21','forge','{}',2001);
 insert into catalog_import_jobs(id,mod_id,package_id,target_version_id,importer_version,status,heartbeat_at,run_token,confirmation_expires_at)
 values('bad',2001,'p',2001,'1','importing',now()-interval '2 days','a',null),
 ('good',2001,'p',2002,'1','importing',now()-interval '1 day','b',null),
 ('expiry',2001,'p',2003,'1','confirmation_required',null,'',now()-interval '1 second');
 insert into catalog_import_revisions(id,mod_id,package_id,job_id,target_version_id,revision_no,minecraft_version,loader,exporter_version,source_namespace,status)
 values('r',2001,'p','good',2002,1,'1.21','forge','1','test','ready');
 insert into block_entity_meshes values('r','a',decode('ff','hex')),('r','b',decode('00','hex')),
 ('r','c',convert_to(repeat('x',1048577),'UTF8')),('r','d',convert_to('{}','UTF8'))`)
	t.Run("editor snapshot stays consistent during rename", func(t *testing.T) {
		exec(`insert into simple_projects(id,project_type,slug,primary_name,review_status) values(2001,'addon','before','Title','approved');
 insert into oss_files(stored_sha256,raster_digest,id,object_key,original_name,scan_status,content_type) values(repeat('a',64),repeat('a',64),2002,'gallery-before','before.png','clean','image/png'),(repeat('b',64),repeat('b',64),2003,'gallery-after','after.png','clean','image/png');
 insert into simple_project_gallery_images(project_id,oss_file_id) values(2001,2002)`)
		for _, editor := range []bool{false, true} {
			exec("update simple_projects set slug='before' where id=2001;update simple_project_gallery_images set oss_file_id=2002 where project_id=2001")
			hooked := &projectPool181{Pool: pool, change: func() {
				exec("update simple_projects set slug='after' where id=2001;update simple_project_gallery_images set oss_file_id=2003 where project_id=2001")
			}}
			item, err := simpleProjectBySiteID(ctx, hooked, "addon", "before", 2001, editor)
			if err != nil || item.SiteID != "before" || len(item.GalleryImages) != 1 || item.GalleryImages[0].Name != "before.png" || !strings.Contains(item.GalleryImages[0].URL, "/before/gallery/") {
				t.Fatal(editor, err, item.GalleryImages)
			}
			check("select slug='after' from simple_projects where id=2001")
		}
	})
	t.Run("mod heat cursor and continuation visibility", func(t *testing.T) {
		exec(`insert into mods(id,project_code,slug,primary_name,review_status) values
 (2002,'modtest02','next','Next','approved'),(2003,'modtest03','hide','Hide','pending');
 insert into content_popularity_stats(object_route_id,heat_score)
 select id,case public_id when 'modtest01' then 5 else 3 end from public_routes where entity_type='mod' and internal_id in(2001,2002)
 on conflict(object_route_id) do update set heat_score=excluded.heat_score`)
		for anchor, want := range map[string]string{"modtest01": "modtest02", "modtest03": ""} {
			w := httptest.NewRecorder()
			r := httptest.NewRequest("GET", "/api/v1/mods?sort=heat&afterProject="+anchor, nil).WithContext(ctx)
			page := parseProjectCatalogPage(w, r, "mod")
			if page == nil {
				t.Fatal(w.Body)
			}
			rows, total, closeFn := server.catalogRows(w, r, page, "mod", "m", "m.project_code", "where m.review_status='approved'", false, nil)
			if rows == nil {
				t.Fatalf("no catalog result: %s", w.Body)
			}
			got, err := pgx.CollectRows(rows, pgx.RowTo[string])
			closeFn()
			if err != nil || total != 2 || strings.Join(got, ",") != want {
				t.Fatal(anchor, total, got, err)
			}
		}
	})
	t.Run("server heat and installed mod search", func(t *testing.T) {
		exec(`insert into minecraft_servers(id,slug,address,normalized_address,handshake_host,connect_host,connect_port,name,primary_tag,submitted_by,review_status)
 select n,'server'||n,'localhost','s'||n,'localhost','localhost',25565,'Public server','survival',2001,'approved' from generate_series(2001,2002)n;
 insert into minecraft_server_mods(server_id,mod_id,raw_mod_id) values(2001,2001,'raw中abc'),(2002,2003,'different');
 insert into content_popularity_stats(object_route_id,heat_score) select id,internal_id-1999 from public_routes where entity_type='minecraft_server' and internal_id in(2001,2002)
 on conflict(object_route_id) do update set heat_score=excluded.heat_score`)
		for _, c := range []struct {
			q    string
			want int64
		}{{"", 2002}, {"中", 2001}, {"modtest01", 2001}, {"modtest03", 0}} {
			rows, _, err := server.databaseServerCatalogPage(ctx, serverCatalogPageRequest{Sort: catalogSortHeat, Direction: catalogSortDescending, Limit: 1, Query: c.q})
			if err != nil || (c.want == 0 && len(rows) != 0) || (c.want > 0 && (len(rows) != 1 || rows[0].InternalID != c.want)) {
				t.Fatal(c, rows, err)
			}
		}
		exec("delete from content_popularity_stats where object_route_id=(select id from public_routes where entity_type='minecraft_server' and internal_id=2002)")
		check("select catalog_heat=0 from minecraft_servers where id=2002")
	})
	t.Run("oversize layout stops before heavy hydration", func(t *testing.T) {
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		if _, err = tx.Exec(ctx, `create temporary table mod_content_sections(id bigint,parent_id bigint,mod_id bigint,status text);
 insert into mod_content_sections values(1,null,1,'active');
 create temporary table mod_content_section_resources as select 1 section_id,1 version_id,n resource_id from generate_series(1,20001)n;
 create temporary table catalog_entities as select resource_id id,'active'::text status,null::timestamptz archived_at from mod_content_section_resources;
 create temporary table mod_resource_version_details as select resource_id,version_id,'active'::text status from mod_content_section_resources;
 alter table catalog_entities add primary key(id);
 alter table mod_resource_version_details add primary key(resource_id,version_id);
 create index on mod_content_section_resources(section_id,version_id);
 analyze mod_content_section_resources;analyze mod_resource_version_details;analyze catalog_entities`); err != nil {
			t.Fatal(err)
		}
		if _, err = loadCurrentModContentLayout(ctx, tx, 1, 1, 1, "test", "ver", "", modContentLayoutPatch{}); !errors.Is(err, errLayoutResourceLimit) {
			t.Fatal(err)
		}
	})
	t.Run("bounded wallet settlement continues", func(t *testing.T) {
		exec(`insert into user_currency_balances(user_id,currency_id) select 2001,id from currencies where code='diamond' on conflict do nothing;
 insert into currency_reward_claims(user_id,currency_id,transaction_type,operation_key,reference_type,reference_key,amount,remaining,metadata)
 select 2001,id,'test','reward'||n,'test',n,1,1,'{}' from currencies,generate_series(1,70)n where code='diamond';
 select settle_deleted_bounty_refunds(2001,id) from currencies where code='diamond'`)
		check("select count(*)=6 from currency_reward_claims where remaining>0")
		c, err := pool.Acquire(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Release()
		for range 2 {
			if err = settlePendingWallets(ctx, c); err != nil {
				t.Fatal(err)
			}
		}
		check("select balance=70 from user_currency_balances w join currencies c on c.id=w.currency_id where w.user_id=2001 and c.code='diamond'")
		check("select count(*)=70 and sum(amount_delta)=70 from currency_transactions where user_id=2001 and transaction_type='test'")
	})
	t.Run("paged preview input and revision-only saves", func(t *testing.T) {
		exec(`insert into seed_crawler_runs(id) values(2001);
 insert into seed_crawler_candidates(id,first_seen_run_id,last_seen_run_id,external_project_id,project_type)
 select 3000+n,2001,2001,'seed'||n,'mod' from generate_series(1,101)n;
 insert into seed_crawler_translation_tasks(candidate_id,locale,status) values(3101,'fr-FR','completed'),(3101,'de-DE','failed')`)
		worker := SeedCrawlerWorker{server: server}
		var hits []seedModrinthHit
		for i := 1; i <= 102; i++ {
			hits = append(hits, seedModrinthHit{ProjectID: fmt.Sprintf("seed%d", i)})
		}
		result, err := worker.previewInputs(ctx, hits)
		if err != nil || len(result) != 101 || strings.Join(result["seed101"].Done, ",") != "fr-FR" {
			t.Fatal(err, len(result), result["seed101"])
		}
		req := markdownPlaygroundDraftRequest{Content: strings.Repeat("x", 2<<20), ClientSequence: 1, SaveSessionID: "session1"}
		record, err := saveMarkdownPlaygroundDraftRecord(ctx, pool, 2001, req)
		if err != nil || record.Revision != 1 || record.Content != req.Content || record.UpdatedAt.IsZero() {
			t.Fatal("invalid draft acknowledgement", err)
		}
		if _, err = saveMarkdownPlaygroundDraftRecord(ctx, pool, 2001, req); !errors.Is(err, errMarkdownDraftConflict) {
			t.Fatal(err)
		}
	})
	t.Run("per record privacy validation", func(t *testing.T) {
		cfg := pool.Config()
		realDatabase := cfg.ConnConfig.Database
		cfg.ConnConfig.Database = "wrong_database"
		cfg.BeforeConnect = func(_ context.Context, c *pgx.ConnConfig) error { c.Database = realDatabase; return nil }
		mismatch, err := pgxpool.NewWithConfig(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer mismatch.Close()
		if _, err = DiagnoseImportPrivacy(ctx, mismatch, "r", 3); err == nil || !strings.Contains(err.Error(), "target or access mode mismatch") {
			t.Fatalf("unverified live target: %v", err)
		}
		report, err := DiagnoseImportPrivacy(ctx, pool, "r", 3)
		if err != nil || !report.Truncated || report.Scanned != 3 || len(report.Findings) != 3 || report.Findings[0].Reason != "INVALID_MESH_ENCODING" || report.Findings[2].Reason != "PAYLOAD_EXCEEDS_DIAGNOSTIC_BOUND" {
			t.Fatal(report, err)
		}
		next, err := DiagnoseImportPrivacy(ctx, pool, "r", 20, report.NextCursor)
		if err != nil || next.BySource["mesh"] != 1 || len(next.Findings) != 0 {
			t.Fatal(next, err)
		}
	})
	t.Run("duplicate archive lookup does not lock package", func(t *testing.T) {
		staging, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer staging.Rollback(ctx)
		if _, err = staging.Exec(ctx, `select id from catalog_import_jobs where id='good' for update;
 update catalog_import_packages set profile='staged' where id='p'`); err != nil {
			t.Fatal(err)
		}
		submit, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer submit.Rollback(ctx)
		if _, err = submit.Exec(ctx, "set local lock_timeout='1s';select id from oss_files where id=2001 for update"); err != nil {
			t.Fatal(err)
		}
		in := catalogImportPackageInput{ID: "again", SHA256: strings.Repeat("a", 64), ArchiveFileID: 2001, ArchiveName: "archive", UploadedBy: 2001}
		id, err := insertCatalogImportPackage(ctx, submit, in)
		if err != nil || id != "p" {
			t.Fatal(id, err)
		}
		in.UploadedBy = 2002
		if _, err = insertCatalogImportPackage(ctx, submit, in); !errors.Is(err, errCatalogImportPackageSourceChanged) {
			t.Fatal(err)
		}
	})
	t.Run("one bad attempt does not starve peers", func(t *testing.T) {
		exec("alter table nats_outbox add constraint fail_oldest check(aggregate_id<>'bad')")
		if err := server.recoverStaleModExportJobs(ctx); err != nil {
			t.Fatal(err)
		}
		check("select status='importing' and error_code='recovery_retry' from catalog_import_jobs where id='bad'")
		check("select status='queued' from catalog_import_jobs where id='good'")
		check("select status='failed' from catalog_import_jobs where id='expiry'")
		if err := server.recoverStaleModExportJobs(ctx); err != nil {
			t.Fatal(err)
		}
		check("select count(*)=1 from nats_outbox where event_type='mod.catalog_import.recovered'")
	})
	t.Run("fanout interruption and replay", func(t *testing.T) {
		exec(`insert into content_revisions(id,aggregate_type,aggregate_key,revision_no,snapshot,snapshot_hash) values(2001,'test','test',1,'{}','x');
 insert into change_requests(id,aggregate_type,aggregate_key,proposed_revision_id,status) values(2001,'test','test',2001,'approved');
 insert into review_completion_subscriptions(change_request_id,user_id) select 2001,n from generate_series(2001,2600)n`)
		if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error { return createReviewCompletionNotificationsTx(ctx, tx, 2001, "approved") }); err != nil {
			t.Fatal(err)
		}
		check("select count(*)=1 from nats_outbox where event_type='review.completion.batch'")
		check("select not exists(select from nats_outbox where event_type='review.completed')")
		var first, second []byte
		worker := &NotificationWorker{db: pool}
		page := func(dst *[]byte) {
			if err := pool.QueryRow(ctx, "select payload from nats_outbox where event_type='review.completion.batch' order by id desc limit 1").Scan(dst); err != nil {
				t.Fatal(err)
			}
			if err := worker.handleEvent(ctx, *dst); err != nil {
				t.Fatal(err)
			}
		}
		page(&first)
		check("select count(*)=512 from nats_outbox where event_type='review.completed'")
		page(&second)
		for _, raw := range [][]byte{first, second} {
			if err := worker.handleEvent(ctx, raw); err != nil {
				t.Fatal(err)
			}
		}
		check("select count(*)=600 and count(distinct aggregate_id)=600 from nats_outbox where event_type='review.completed'")
	})
	t.Run("retention preserves replay and lifetime totals", func(t *testing.T) {
		exec(`insert into notifications(id,recipient_id,kind,source_event_id,updated_at) values
 (2001,2001,'system','read',now()-interval '2 years'),(2002,2001,'system','unread',now()-interval '2 years');
 insert into notification_receipts(notification_id,user_id,read_at,read_revision_xid)
 select id,recipient_id,case when id=2001 then now() end,revision_xid from notifications where id in (2001,2002);
 insert into notification_read_watermarks(user_id,max_notification_id,read_at) values(2001,2002,now());
 insert into audit_events(aggregate_type,aggregate_key,action,ip,user_agent,created_at) values('a','b','aged','192.0.2.1','ua',now()-interval '40 days');
 insert into anti_abuse_review_history(event_public_id,revision,actor_id,disposition,note,reviewed_at,legal_hold)
 values('old',1,2001,'acknowledged','note',now()-interval '2 years',false),('hold',1,2001,'acknowledged','held',now()-interval '2 years',true);
 insert into yggdrasil_tokens(user_id,access_token_hash,client_token,expires_at) values(2001,repeat('a',64),'expired',now()-interval '10 days'),(2001,repeat('b',64),'live',now()+interval '1 day');
 insert into request_receipts values(2001,'test','old',sha256('[]'),'{}',now()-interval '91 days');
 insert into broadcast_mail_status(notification_id,enqueued,producer_finished_at) values(2001,2,now()-interval '100 days');
 insert into broadcast_mail_operations values('accepted',2001),('unknown',2001);
 insert into processed_events(consumer,event_id,event_type,processed_at) values
 ('notification.email','accepted','accepted',now()-interval '100 days'),('notification.email','unknown','smtp.attempt',now()-interval '100 days');
 insert into nats_outbox(event_id,operation_id,subject,aggregate_type,aggregate_id,payload,status,published_at,consumed_at)
 values('long-ago','long-ago','test','user','2001','null','published',now(),now());
 insert into outbox_archive(event_id,trace_id,payload,archived_at) values('long-ago','trace','{"ok":true}',now()-interval '100 days');
 insert into content_view_daily(object_route_id,view_date,counter_shard,views) select id,current_date-500,1,7 from public_routes where public_id='modtest01';
 insert into content_unique_views(object_route_id,viewer_hash,first_seen_at,last_seen_at)
 select id,sha256('viewer'),now()-interval '500 days',now()-interval '500 days' from public_routes where public_id='modtest01'`)
		for range 2 {
			for _, policy := range historyPolicies() {
				exec(policy.statement())
			}
		}
		exec("insert into notifications(recipient_id,kind,source_event_id) values(2001,'system','read') on conflict do nothing")
		check("select count(*)=1 and min(source_event_id)='unread' from notifications where recipient_id=2001")
		check("select count(*)=1 and min(operation_id)='unknown' from broadcast_mail_operations")
		check("select accepted_archived=1 from broadcast_mail_status where notification_id=2001")
		check("select payload='null' and trace_id='' and payload_digest is not null from outbox_archive where event_id='long-ago'")
		check("select not exists(table event_client_details)")
		check("select bool_and((note<>'' and actor_id is not null)=legal_hold) from anti_abuse_review_history")
		check("select count(*)=1 and min(client_token)='live' from yggdrasil_tokens where user_id=2001")
		err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			_, err := (requestReceipt{2001, "test", "old"}).claim(ctx, tx, []string{})
			return err
		})
		if !errors.Is(err, errArchivedReceipt) {
			t.Fatal(err)
		}
		check("select result is null and intent_digest is not null from request_receipts where action='test'")
		for range 2 {
			check("select sum(views)=7 from content_popularity_view_totals where object_route_id=(select id from public_routes where public_id='modtest01')")
			check("select unique_view_count=1 from content_popularity_lifetime_facts where object_route_id=(select id from public_routes where public_id='modtest01')")
			exec("select rebuild_content_popularity_lifetime_facts(id) from public_routes where public_id='modtest01'")
		}
	})
	t.Run("creator link order and no-op", func(t *testing.T) {
		exec("insert into creators(id,kind,name,normalized_name,created_by,review_status) values(2001,'author','author','author',2001,'approved')")
		var s creatorSnapshot
		for i := range 64 {
			s.Links = append(s.Links, creatorLinkPayload{Type: "website", URL: fmt.Sprintf("https://example.test/%d", i)})
		}
		apply := func() error {
			return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error { return applyCreatorRelationsTx(ctx, tx, 2001, s, "approved", false, 2001) })
		}
		if err := apply(); err != nil {
			t.Fatal(err)
		}
		exec("create table link_versions as select id,xmin::text version from creator_links where creator_id=2001")
		if err := apply(); err != nil {
			t.Fatal(err)
		}
		check("select count(*)=64 and bool_and(l.xmin::text=v.version) from creator_links l join link_versions v using(id)")
		s.Links[0], s.Links[63] = s.Links[63], s.Links[0]
		if err := apply(); err != nil {
			t.Fatal(err)
		}
		check("select url='https://example.test/63' from creator_links where creator_id=2001 and display_order=0")
	})
}

// Run a second connection's write between the parent QueryRow.Scan and
// the first association query, without depending on timing or sleeps.
type projectPool181 struct {
	*pgxpool.Pool
	change func()
}

func (p *projectPool181) BeginTx(ctx context.Context, opts pgx.TxOptions) (pgx.Tx, error) {
	tx, err := p.Pool.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return &projectRead181{Tx: tx, change: p.change}, nil
}

type projectRead181 struct {
	pgx.Tx
	change func()
}

func (p *projectRead181) Query(ctx context.Context, query string, args ...any) (pgx.Rows, error) {
	if p.change != nil {
		p.change()
		p.change = nil
	}
	return p.Tx.Query(ctx, query, args...)
}
