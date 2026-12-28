package database

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Observe the second writer actually waiting. Merely launching a goroutine
// before releasing the first transaction does not reproduce a stale snapshot.
func blockedWrite181(t *testing.T, pool *pgxpool.Pool, first, second string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	a, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Rollback(context.Background())
	b, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		t.Fatal(err)
	}
	pid := int(b.Conn().PgConn().PID())
	if _, err = a.Exec(ctx, first); err != nil {
		b.Rollback(ctx)
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		defer b.Rollback(context.Background())
		if _, err := b.Exec(ctx, second); err != nil {
			done <- err
			return
		}
		done <- b.Commit(ctx)
	}()
	for {
		var waiting bool
		if err = a.QueryRow(ctx, "select pg_backend_pid()=any(pg_blocking_pids($1))", pid).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("second writer did not wait: %v", err)
		case <-time.After(5 * time.Millisecond):
		}
	}
	if err = a.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err = <-done; err != nil {
		t.Fatal(err)
	}
}

func TestF01BlockedWriters(t *testing.T) {
	ctx := t.Context()
	pool := newBaselineTestDatabase(t, ctx)
	if err := Initialize(ctx, pool); err != nil {
		t.Fatal(err)
	}
	exec, check := coreChecks(t, ctx, pool)
	exec(`insert into users(id,username,email,password_hash,status,security_score) select n,'test'||n,n||'@example.test','x','active',80 from generate_series(901,903)n;
 insert into mods(id,project_code,slug,primary_name,review_status) values(901,'modtest01','test','Test','approved'),(902,'modtest02','next','Next','approved');
 insert into oss_files(id,uploader_id,object_key,size_bytes,status) values(901,901,'test',10,'active');
 insert into skin_texture_blobs(hash,oss_file_id,object_key,width,height,size_bytes) values(repeat('f',64),901,'test',64,64,10);
 insert into skin_assets(id,blob_hash,owner_id,kind,display_name,downloads,visibility,review_status) values(901,repeat('f',64),901,'skin','Skin',7,'public','approved');
 insert into content_popularity_stats(object_route_id) select id from public_routes where internal_id in (901,902) and entity_type in ('mod','skin');
 insert into content_view_daily(object_route_id,view_date,counter_shard,views) select id,current_date-1,0,1 from public_routes where public_id='modtest01'`)
	blockedWrite181(t, pool, "update mods set primary_name='Renamed' where id=901",
		"update content_popularity_stats set heat_score=12 where object_route_id=(select id from public_routes where public_id='modtest01')")
	check("select name='Renamed' and heat_score=12 from admin_project_catalog where public_id='modtest01'")
	blockedWrite181(t, pool, "update skin_assets set visibility='private' where id=901",
		"update content_popularity_stats set heat_score=12 where object_route_id=(select id from public_routes where entity_type='skin' and internal_id=901)")
	check("select not exists(select from skin_public_catalog where asset_id=901)")
	blockedWrite181(t, pool, "update oss_files set size_bytes=17 where id=901", "select rebuild_oss_user_quota_usage(901);select rebuild_oss_user_daily_quota_usage(901,(now() at time zone 'UTC')::date)")
	check("select active_stored_bytes=17 from oss_user_quota_usage where user_id=901")
	check("select active_stored_bytes=17 from oss_user_daily_quota_usage where user_id=901")
	blockedWrite181(t, pool, "delete from content_view_daily where view_date=current_date-1",
		"insert into content_view_daily(object_route_id,view_date,counter_shard,views) select id,current_date,0,8 from public_routes where public_id='modtest01'")
	check("select views=8 from content_popularity_view_totals where object_route_id=(select id from public_routes where public_id='modtest01')")
	exec(`insert into content_ratings(object_route_id,author_id,overall_score) select id,902,4 from public_routes where public_id in ('modtest01','modtest02')`)
	blockedWrite181(t, pool, "update users set security_score=20 where id=902",
		"insert into content_ratings(object_route_id,author_id,overall_score) select id,903,5 from public_routes where public_id='modtest02'")
	check("select rating_count=1 and rating_sum=5 from content_rating_global_stats where entity_type='mod'")
	check("select total=2 from published_review_totals where object_route_id=(select id from public_routes where public_id='modtest02')")
	exec("delete from content_ratings where author_id=903")
	check("select total=1 from published_review_totals where object_route_id=(select id from public_routes where public_id='modtest02')")
	for _, n := range []string{"1", "2"} {
		exec(`insert into content_revisions(id,entity_type,entity_id,aggregate_type,aggregate_key,revision_no,snapshot,snapshot_hash)
 values(90` + n + `,'mod',901,'mod','modtest01',` + n + `,'{}','test');
 insert into change_requests(id,entity_type,entity_id,aggregate_type,aggregate_key,proposed_revision_id,status,submitted_by,resolved_at)
 values(90` + n + `,'mod',901,'mod','modtest01',90` + n + `,'approved',901,now());
 select refresh_content_route_metrics(id) from public_routes where public_id='modtest01';
 delete from content_stats_refresh_queue`)
		check("select edit_count=" + n + " and last_edited_at is not null from content_route_metrics where object_route_id=(select id from public_routes where public_id='modtest01')")
	}
	check("select contribution_count=2 from user_daily_contributions where user_id=901")
	blockedWrite181(t, pool, "update change_requests set status='rejected' where id=901", "update change_requests set status='rejected' where id=902")
	check("select not exists(select from user_daily_contributions where user_id=901)")
	exec("insert into notifications(id,recipient_id,kind,source_event_id) values(901,901,'system','race')")
	blockedWrite181(t, pool, `with removed as(delete from notifications where id=901 returning source_event_id,recipient_id,project_update_event_id) insert into notification_replay_keys table removed`,
		"insert into notifications(recipient_id,kind,source_event_id) values(901,'system','race') on conflict do nothing")
	check("select not exists(select from notifications where source_event_id='race')")
}
