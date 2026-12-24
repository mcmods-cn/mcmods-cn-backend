package httpapi

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	appconfig "mcmods-cn-backend/internal/config"
	"mcmods-cn-backend/internal/database"
)

func TestOPS010PopularityQueuesTerminateRecoverAndClaimOnceIntegration(t *testing.T) {
	if testing.Short() {
		t.Skip("OPS-010 exercises isolated multi-connection PostgreSQL popularity queues")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	pool := newOPS010IsolatedDatabase(t, ctx)

	stamp := time.Now().UnixNano()
	var actorID int64
	if err := pool.QueryRow(ctx, `insert into users(username,email,password_hash,email_verified)
		values($1,$2,'ops010',true) returning id`, fmt.Sprintf("ops010-%d", stamp),
		fmt.Sprintf("ops010-%d@example.invalid", stamp)).Scan(&actorID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `insert into mods(project_code,slug,primary_name,review_status,submitted_by)
		select 't029'||lpad(ordinal::text,5,'0'),'test029-popularity-'||ordinal,'TEST-029 project '||ordinal,'approved',$1
		from generate_series(1,31) ordinal`, actorID); err != nil {
		t.Fatal(err)
	}
	rows, err := pool.Query(ctx, `select mod.id,route.id from mods mod
		join public_routes route on route.entity_type='mod' and route.internal_id=mod.id
		where mod.project_code like 't029%' order by mod.project_code`)
	if err != nil {
		t.Fatal(err)
	}
	projectIDs := make([]int64, 0, 31)
	routeIDs := make([]int64, 0, 31)
	for rows.Next() {
		var projectID, routeID int64
		if err = rows.Scan(&projectID, &routeID); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		projectIDs = append(projectIDs, projectID)
		routeIDs = append(routeIDs, routeID)
	}
	if err = finishRows(rows); err != nil {
		t.Fatal(err)
	}
	if len(routeIDs) != 31 {
		t.Fatalf("created %d project routes, want 31", len(routeIDs))
	}

	if _, err = pool.Exec(ctx, `truncate content_stats_refresh_queue`); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `insert into content_stats_refresh_queue(object_route_id,refresh_metrics,refresh_popularity)
		select unnest($1::bigint[]),false,false`, routeIDs[:30]); err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	claims := make(chan []contentStatsRefreshTask, 2)
	claimErrors := make(chan error, 2)
	var claimers sync.WaitGroup
	for range 2 {
		claimers.Add(1)
		go func() {
			defer claimers.Done()
			<-start
			claimed, claimErr := claimContentStatsTasks(ctx, pool, 30)
			claims <- claimed
			claimErrors <- claimErr
		}()
	}
	close(start)
	claimers.Wait()
	close(claims)
	close(claimErrors)
	for claimErr := range claimErrors {
		if claimErr != nil {
			t.Fatal(claimErr)
		}
	}
	claimedRoutes := map[int64]bool{}
	for batch := range claims {
		for _, task := range batch {
			if claimedRoutes[task.routeID] {
				t.Fatalf("route %d was claimed by both workers", task.routeID)
			}
			claimedRoutes[task.routeID] = true
		}
	}
	if len(claimedRoutes) != 30 {
		t.Fatalf("two workers claimed %d unique routes, want 30", len(claimedRoutes))
	}
	if _, err = pool.Exec(ctx, `delete from content_stats_refresh_queue where object_route_id<>all($1::bigint[])`, []int64{routeIDs[0], routeIDs[1]}); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `update content_stats_refresh_queue set status='processing',attempts=$1,locked_at=now()-interval '6 minutes'
		where object_route_id=$2`, popularityRefreshMaxAttempts, routeIDs[0]); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `update content_stats_refresh_queue set status='processing',attempts=3,locked_at=now()-interval '6 minutes'
		where object_route_id=$1`, routeIDs[1]); err != nil {
		t.Fatal(err)
	}
	leaseRecovery, err := claimContentStatsTasks(ctx, pool, 2)
	if err != nil || len(leaseRecovery) != 1 || leaseRecovery[0].routeID != routeIDs[1] || leaseRecovery[0].attempt != 4 {
		t.Fatalf("stale lease recovery=%v/%v, want route %d attempt 4", leaseRecovery, err, routeIDs[1])
	}
	var exhaustedStatus, exhaustedError string
	if err = pool.QueryRow(ctx, `select status,last_error from content_stats_refresh_queue where object_route_id=$1`, routeIDs[0]).
		Scan(&exhaustedStatus, &exhaustedError); err != nil {
		t.Fatal(err)
	}
	if exhaustedStatus != "failed" || exhaustedError == "" {
		t.Fatalf("exhausted stale lease=(%s,%q), want failed with error", exhaustedStatus, exhaustedError)
	}

	var commentID int64
	if err = pool.QueryRow(ctx, `insert into comments(target_type,target_id,author_id,body)
		values('mod',$1,$2,'OPS-010 poison comment') returning id`, projectIDs[30], actorID).Scan(&commentID); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `truncate content_stats_refresh_queue,comment_heat_refresh_queue;
		create table test029_worker_failures(kind text primary key,failing boolean not null);
		insert into test029_worker_failures(kind,failing) values('content',true),('comment',true);
		create or replace function refresh_content_route_metrics(target_route_id bigint) returns void as $$
		begin
			if (select failing from test029_worker_failures where kind='content') then
				raise exception 'TEST029 content refresh failure';
			end if;
		end $$ language plpgsql;
		create or replace function refresh_comment_heat(changed_comment_id bigint) returns void as $$
		begin
			if (select failing from test029_worker_failures where kind='comment') then
				raise exception 'TEST029 comment refresh failure';
			end if;
		end $$ language plpgsql`); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `insert into content_stats_refresh_queue(object_route_id,refresh_metrics,refresh_popularity)
		values($1,true,false)`, routeIDs[30]); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `insert into comment_heat_refresh_queue(comment_id) values($1)`, commentID); err != nil {
		t.Fatal(err)
	}

	for attempt := 1; attempt <= popularityRefreshMaxAttempts; attempt++ {
		claimed, claimErr := claimContentStatsTasks(ctx, pool, 1)
		if claimErr != nil || len(claimed) != 1 {
			t.Fatalf("content claim %d=%d/%v", attempt, len(claimed), claimErr)
		}
		if processErr := processContentStatsTask(ctx, pool, claimed[0]); processErr == nil || !strings.Contains(processErr.Error(), "TEST029 content refresh failure") {
			t.Fatalf("content process %d error=%v", attempt, processErr)
		}
		assertOPS010QueueState(t, ctx, pool, "content_stats_refresh_queue", "object_route_id", routeIDs[30], attempt)
		if attempt < popularityRefreshMaxAttempts {
			if _, err = pool.Exec(ctx, `update content_stats_refresh_queue set available_at=now() where object_route_id=$1`, routeIDs[30]); err != nil {
				t.Fatal(err)
			}
		}
	}
	if claimed, claimErr := claimContentStatsTasks(ctx, pool, 1); claimErr != nil || len(claimed) != 0 {
		t.Fatalf("terminal content task remained claimable: %d/%v", len(claimed), claimErr)
	}
	if _, err = pool.Exec(ctx, `select enqueue_content_stats_refresh($1,true,false)`, routeIDs[30]); err != nil {
		t.Fatal(err)
	}
	assertOPS010Reactivated(t, ctx, pool, "content_stats_refresh_queue", "object_route_id", routeIDs[30])
	if _, err = pool.Exec(ctx, `update test029_worker_failures set failing=false where kind='content'`); err != nil {
		t.Fatal(err)
	}
	claimedContent, err := claimContentStatsTasks(ctx, pool, 1)
	if err != nil || len(claimedContent) != 1 {
		t.Fatalf("reactivated content claim=%d/%v", len(claimedContent), err)
	}
	if err = processContentStatsTask(ctx, pool, claimedContent[0]); err != nil {
		t.Fatal(err)
	}
	assertOPS010QueueDeleted(t, ctx, pool, "content_stats_refresh_queue", "object_route_id", routeIDs[30])

	for attempt := 1; attempt <= popularityRefreshMaxAttempts; attempt++ {
		claimed, claimErr := claimCommentHeatTasks(ctx, pool, 1)
		if claimErr != nil || len(claimed) != 1 {
			t.Fatalf("comment claim %d=%d/%v", attempt, len(claimed), claimErr)
		}
		if processErr := processCommentHeatTask(ctx, pool, claimed[0]); processErr == nil || !strings.Contains(processErr.Error(), "TEST029 comment refresh failure") {
			t.Fatalf("comment process %d error=%v", attempt, processErr)
		}
		if _, err = pool.Exec(ctx, `update comments set heat_due_at=now()-interval '1 minute' where id=$1`, commentID); err != nil {
			t.Fatal(err)
		}
		if _, err = pool.Exec(ctx, commentHeatDueSQL); err != nil {
			t.Fatal(err)
		}
		assertOPS010QueueState(t, ctx, pool, "comment_heat_refresh_queue", "comment_id", commentID, attempt)
		if attempt < popularityRefreshMaxAttempts {
			if _, err = pool.Exec(ctx, `update comment_heat_refresh_queue set available_at=now() where comment_id=$1`, commentID); err != nil {
				t.Fatal(err)
			}
		}
	}
	if claimed, claimErr := claimCommentHeatTasks(ctx, pool, 1); claimErr != nil || len(claimed) != 0 {
		t.Fatalf("terminal comment task remained claimable: %d/%v", len(claimed), claimErr)
	}
	if _, err = pool.Exec(ctx, `select enqueue_comment_heat_refresh($1)`, commentID); err != nil {
		t.Fatal(err)
	}
	assertOPS010Reactivated(t, ctx, pool, "comment_heat_refresh_queue", "comment_id", commentID)
	if _, err = pool.Exec(ctx, `update test029_worker_failures set failing=false where kind='comment'`); err != nil {
		t.Fatal(err)
	}
	claimedComments, err := claimCommentHeatTasks(ctx, pool, 1)
	if err != nil || len(claimedComments) != 1 {
		t.Fatalf("reactivated comment claim=%d/%v", len(claimedComments), err)
	}
	if err = processCommentHeatTask(ctx, pool, claimedComments[0]); err != nil {
		t.Fatal(err)
	}
	assertOPS010QueueDeleted(t, ctx, pool, "comment_heat_refresh_queue", "comment_id", commentID)
	var due bool
	if err = pool.QueryRow(ctx, `select heat_due_at>now() from comments where id=$1`, commentID).Scan(&due); err != nil || !due {
		t.Fatal("missing next decay time", err)
	}
	if _, err = pool.Exec(ctx, `update comments set heat_due_at=now() where id=$1`, commentID); err != nil {
		t.Fatal(err)
	}
	var replicas sync.WaitGroup
	for range 2 {
		replicas.Go(func() { enqueueTimeDependentStats(ctx, pool) })
	}
	replicas.Wait()
	var scheduled int
	if err = pool.QueryRow(ctx, `select count(*) from comment_heat_refresh_queue where comment_id=$1 and status='pending' and attempts=0`, commentID).Scan(&scheduled); err != nil || scheduled != 1 {
		t.Fatal("replicas did not enqueue one due job", scheduled, err)
	}
	if _, err = pool.Exec(ctx, `truncate content_stats_refresh_queue,comment_heat_refresh_queue`); err != nil {
		t.Fatal(err)
	}
	enqueueTimeDependentStats(ctx, pool)
	assertOPS010QueueDeleted(t, ctx, pool, "comment_heat_refresh_queue", "comment_id", commentID)

	if _, err = pool.Exec(ctx, `update test029_worker_failures set failing=true where kind='content'`); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `insert into content_stats_refresh_queue(object_route_id,refresh_metrics,refresh_popularity)
		values($1,true,false)`, routeIDs[30]); err != nil {
		t.Fatal(err)
	}
	brokenRetryTasks, err := claimContentStatsTasks(ctx, pool, 1)
	if err != nil || len(brokenRetryTasks) != 1 {
		t.Fatalf("broken retry claim=%d/%v", len(brokenRetryTasks), err)
	}
	constraintSQL := fmt.Sprintf(`alter table content_stats_refresh_queue add constraint test029_reject_retry
		check(object_route_id<>%d or status='processing')`, routeIDs[30])
	if _, err = pool.Exec(ctx, constraintSQL); err != nil {
		t.Fatal(err)
	}
	processErr := processContentStatsTask(ctx, pool, brokenRetryTasks[0])
	if processErr == nil || !strings.Contains(processErr.Error(), "test029_reject_retry") {
		t.Fatalf("retry persistence failure was swallowed: %v", processErr)
	}
	if _, err = pool.Exec(ctx, `alter table content_stats_refresh_queue drop constraint test029_reject_retry`); err != nil {
		t.Fatal(err)
	}
	if err = retryContentStatsTask(ctx, pool, brokenRetryTasks[0], errors.New(strings.Repeat("错", 334))); err != nil {
		t.Fatal(err)
	}
}

// Completing a task removes its row. The first claim after the same object
// becomes dirty again starts at attempt one, like the original expired claim.
func TestPopularityQueuesIgnoreRecreatedLeaseIntegration(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	pool := newOPS010IsolatedDatabase(t, ctx)
	if _, err := pool.Exec(ctx, `insert into users(id,username,email,password_hash)
		values(12345,'lease-owner','lease-owner@example.invalid','fixture');
		insert into mods(id,project_code,slug,primary_name,review_status,submitted_by)
		values(12345,'lease0001','lease-mod','Lease Mod','approved',12345);
		insert into comments(id,target_type,target_id,author_id,body)
		values(12345,'mod',12345,12345,'ordinary comment')`); err != nil {
		t.Fatal(err)
	}
	var routeID int64
	if err := pool.QueryRow(ctx, `select id from public_routes where entity_type='mod' and internal_id=12345`).Scan(&routeID); err != nil {
		t.Fatal(err)
	}
	claim := func(t *testing.T, attempt int) (contentStatsRefreshTask, commentHeatRefreshTask) {
		t.Helper()
		routes, err := claimContentStatsTasks(ctx, pool, 1)
		if err != nil || len(routes) != 1 || routes[0].attempt != attempt {
			t.Fatalf("route claim at attempt %d: %v, %v", attempt, routes, err)
		}
		comments, err := claimCommentHeatTasks(ctx, pool, 1)
		if err != nil || len(comments) != 1 || comments[0].attempt != attempt {
			t.Fatalf("comment claim at attempt %d: %v, %v", attempt, comments, err)
		}
		if _, err := pool.Exec(ctx, `update comments set heat_due_at=now() where id=12345`); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, commentHeatDueSQL); err != nil {
			t.Fatal(err)
		}
		var retained bool
		if err := pool.QueryRow(ctx, `select xmin=$1 and status='processing' from comment_heat_refresh_queue where comment_id=12345`, comments[0].xid).Scan(&retained); err != nil || !retained {
			t.Fatalf("scanner invalidated live lease: %v", err)
		}
		return routes[0], comments[0]
	}
	t.Run("short lease yields without spending an attempt", func(t *testing.T) {
		if _, err := pool.Exec(ctx, `truncate content_stats_refresh_queue,comment_heat_refresh_queue`); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `select enqueue_content_stats_refresh($1,true,false),enqueue_comment_heat_refresh(12345)`, routeID); err != nil {
			t.Fatal(err)
		}
		route, comment := claim(t, 1)
		before := statsNotStarted.Load()
		if err := pool.QueryRow(ctx, `update content_stats_refresh_queue set locked_at=clock_timestamp()-interval '4 minutes 54 seconds'
            where object_route_id=$1 returning locked_at,xmin`, routeID).Scan(&route.lockedAt, &route.xid); err != nil {
			t.Fatal(err)
		}
		if err := pool.QueryRow(ctx, `update comment_heat_refresh_queue set locked_at=clock_timestamp()-interval '4 minutes 54 seconds'
            where comment_id=12345 returning locked_at,xmin`).Scan(&comment.lockedAt, &comment.xid); err != nil {
			t.Fatal(err)
		}
		if err := processContentStatsTask(ctx, pool, route); err != nil {
			t.Fatal(err)
		}
		if err := processCommentHeatTask(ctx, pool, comment); err != nil {
			t.Fatal(err)
		}
		if statsNotStarted.Load() < before+2 {
			t.Fatal("short leases were not accounted for")
		}
		claim(t, 1)
	})
	for _, outcome := range []string{"late completion", "late failure"} {
		t.Run(outcome, func(t *testing.T) {
			if _, err := pool.Exec(ctx, `truncate content_stats_refresh_queue,comment_heat_refresh_queue`); err != nil {
				t.Fatal(err)
			}
			enqueue := func() {
				t.Helper()
				if _, err := pool.Exec(ctx, `select enqueue_content_stats_refresh($1,true,false),enqueue_comment_heat_refresh(12345)`, routeID); err != nil {
					t.Fatal(err)
				}
			}
			enqueue()
			oldRoute, oldComment := claim(t, 1)
			// Return the expired tuples' actual identities. The worker must
			// respect the deadline even before another transaction claims them.
			expiredRoute, expiredComment := oldRoute, oldComment
			if err := pool.QueryRow(ctx, `update content_stats_refresh_queue set locked_at=now()-interval '6 minutes'
				where object_route_id=$1 returning locked_at,xmin`, routeID).Scan(&expiredRoute.lockedAt, &expiredRoute.xid); err != nil {
				t.Fatal(err)
			}
			if err := pool.QueryRow(ctx, `update comment_heat_refresh_queue set locked_at=now()-interval '6 minutes'
				where comment_id=12345 returning locked_at,xmin`).Scan(&expiredComment.lockedAt, &expiredComment.xid); err != nil {
				t.Fatal(err)
			}
			if outcome == "late completion" {
				if err := processContentStatsTask(ctx, pool, expiredRoute); err != nil {
					t.Fatal(err)
				}
				if err := processCommentHeatTask(ctx, pool, expiredComment); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := retryContentStatsTask(ctx, pool, expiredRoute, errors.New("expired route")); err != nil {
					t.Fatal(err)
				}
				if err := retryCommentHeatTask(ctx, pool, expiredComment, errors.New("expired comment")); err != nil {
					t.Fatal(err)
				}
			}
			recoveredRoute, recoveredComment := claim(t, 2)
			if err := processContentStatsTask(ctx, pool, recoveredRoute); err != nil {
				t.Fatal(err)
			}
			if err := processCommentHeatTask(ctx, pool, recoveredComment); err != nil {
				t.Fatal(err)
			}
			enqueue()
			currentRoute, currentComment := claim(t, 1)
			var routeVersion, commentVersion string
			if err := pool.QueryRow(ctx, `select m.xmin::text,c.xmin::text from content_route_metrics m cross join comments c
				where m.object_route_id=$1 and c.id=12345`, routeID).Scan(&routeVersion, &commentVersion); err != nil {
				t.Fatal(err)
			}
			if outcome == "late completion" {
				if err := processContentStatsTask(ctx, pool, oldRoute); err != nil {
					t.Fatal(err)
				}
				if err := processCommentHeatTask(ctx, pool, oldComment); err != nil {
					t.Fatal(err)
				}
			} else {
				staleFailure := errors.New("expired worker")
				if err := retryContentStatsTask(ctx, pool, oldRoute, staleFailure); err != nil {
					t.Fatal(err)
				}
				if err := retryCommentHeatTask(ctx, pool, oldComment, staleFailure); err != nil {
					t.Fatal(err)
				}
			}
			var routeStillClaimed, commentStillClaimed, metricsUnchanged, heatUnchanged bool
			if err := pool.QueryRow(ctx, `select
				exists(select 1 from content_stats_refresh_queue where object_route_id=$1 and status='processing' and last_error=''),
				exists(select 1 from comment_heat_refresh_queue where comment_id=12345 and status='processing' and last_error=''),
				exists(select 1 from content_route_metrics where object_route_id=$1 and xmin::text=$2),
				exists(select 1 from comments where id=12345 and xmin::text=$3)`, routeID, routeVersion, commentVersion).
				Scan(&routeStillClaimed, &commentStillClaimed, &metricsUnchanged, &heatUnchanged); err != nil {
				t.Fatal(err)
			}
			if !routeStillClaimed || !commentStillClaimed || !metricsUnchanged || !heatUnchanged {
				t.Fatalf("current leases intact route=%t comment=%t, projections unchanged metrics=%t heat=%t",
					routeStillClaimed, commentStillClaimed, metricsUnchanged, heatUnchanged)
			}
			if err := processContentStatsTask(ctx, pool, currentRoute); err != nil {
				t.Fatal(err)
			}
			if err := processCommentHeatTask(ctx, pool, currentComment); err != nil {
				t.Fatal(err)
			}
			assertOPS010QueueDeleted(t, ctx, pool, "content_stats_refresh_queue", "object_route_id", routeID)
			assertOPS010QueueDeleted(t, ctx, pool, "comment_heat_refresh_queue", "comment_id", 12345)
		})
	}
}

func assertOPS010QueueState(t *testing.T, ctx context.Context, pool *pgxpool.Pool, table, idColumn string, id int64, attempt int) {
	t.Helper()
	query := fmt.Sprintf(`select status,attempts,locked_at is null,last_error from %s where %s=$1`, table, idColumn)
	var status, lastError string
	var attempts int
	var unlocked bool
	if err := pool.QueryRow(ctx, query, id).Scan(&status, &attempts, &unlocked, &lastError); err != nil {
		t.Fatal(err)
	}
	wantStatus := "pending"
	if attempt == popularityRefreshMaxAttempts {
		wantStatus = "failed"
	}
	if status != wantStatus || attempts != attempt || !unlocked || lastError == "" {
		t.Fatalf("%s %d=(%s,%d,unlocked=%v,error=%q), want (%s,%d,true,nonempty)",
			table, id, status, attempts, unlocked, lastError, wantStatus, attempt)
	}
}

func assertOPS010Reactivated(t *testing.T, ctx context.Context, pool *pgxpool.Pool, table, idColumn string, id int64) {
	t.Helper()
	query := fmt.Sprintf(`select status,attempts,locked_at is null,last_error from %s where %s=$1`, table, idColumn)
	var status, lastError string
	var attempts int
	var unlocked bool
	if err := pool.QueryRow(ctx, query, id).Scan(&status, &attempts, &unlocked, &lastError); err != nil {
		t.Fatal(err)
	}
	if status != "pending" || attempts != 0 || !unlocked || lastError != "" {
		t.Fatalf("reactivated %s %d=(%s,%d,unlocked=%v,error=%q)", table, id, status, attempts, unlocked, lastError)
	}
}

func assertOPS010QueueDeleted(t *testing.T, ctx context.Context, pool *pgxpool.Pool, table, idColumn string, id int64) {
	t.Helper()
	query := fmt.Sprintf(`select count(*) from %s where %s=$1`, table, idColumn)
	var count int
	if err := pool.QueryRow(ctx, query, id).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("successful %s task %d was not deleted", table, id)
	}
}

func newOPS010IsolatedDatabase(t *testing.T, ctx context.Context) *pgxpool.Pool {
	t.Helper()
	requireOCT02DatabaseIntegration(t)
	baseConfig, err := pgxpool.ParseConfig(appconfig.Load().DB.ConnString())
	if err != nil {
		t.Fatal(err)
	}
	adminPool, err := pgxpool.NewWithConfig(ctx, baseConfig)
	if err != nil {
		t.Fatal(err)
	}
	scope := auditT002DatabaseScope{Prefix: "ops010_popularity_"}
	identity, err := createAuditT002OwnedDatabase(ctx, adminPool, scope)
	if err != nil {
		adminPool.Close()
		t.Fatalf("create isolated database %s: %v; no cleanup without original OID/owner/nonce", identity.Name, err)
	}
	databaseName := identity.Name
	t.Logf("AUDIT_T002_OWNED_DATABASE name=%s oid=%d owner=%s nonce_marker=%s", identity.Name, identity.OID, identity.Owner, identity.Marker)
	var pool *pgxpool.Pool
	t.Cleanup(func() {
		defer adminPool.Close()
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cleanupCancel()
		if dropErr := cleanupAuditT002OwnedDatabase(cleanupCtx, adminPool, scope, identity, func(ctx context.Context) error {
			if pool != nil {
				if err := closeAuditT002OwnedPool(ctx, pool); err != nil {
					return err
				}
				pool = nil
			}
			return nil
		}); dropErr != nil {
			t.Errorf("isolated database %s cleanup was not confirmed; retain scope for diagnosis: %v", identity.Name, dropErr)
		}
	})
	scopedConfig, err := pgxpool.ParseConfig(appconfig.Load().DB.ConnString())
	if err != nil {
		t.Fatal(err)
	}
	scopedConfig.ConnConfig.Database = databaseName
	scopedConfig.MaxConns, scopedConfig.MinConns = 8, 1
	pool, err = pgxpool.NewWithConfig(ctx, scopedConfig)
	if err != nil {
		t.Fatal(err)
	}
	if err = database.Initialize(ctx, pool); err != nil {
		t.Fatal(err)
	}
	return pool
}
