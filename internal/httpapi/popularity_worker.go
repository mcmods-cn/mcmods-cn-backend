package httpapi

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"mcmods-cn-backend/internal/diagnostic"
	"mcmods-cn-backend/internal/lifecycle"
)

const (
	contentStatsPollInterval     = 2 * time.Second
	popularityDecayInterval      = 10 * time.Second
	siteCounterInterval          = time.Minute
	siteMetricsInterval          = 6 * time.Hour
	contentStatsBatchSize        = 100
	popularityRefreshMaxAttempts = 8
)

const popularityDueStatsEnqueueSQL = `insert into content_stats_refresh_queue(object_route_id,refresh_metrics,refresh_popularity)
	select stats.object_route_id,false,true from content_popularity_stats stats
	where stats.next_decay_at<=now()
 and (select q.object_route_id from content_stats_refresh_queue q where q.object_route_id=stats.object_route_id) is null
 order by stats.next_decay_at,stats.object_route_id limit 500
 on conflict(object_route_id) do nothing`

// A due row remains due until a refresh actually succeeds. Concurrent
// business mutations retain the normal enqueue semantics.
const commentHeatDueSQL = `insert into comment_heat_refresh_queue(comment_id)
 select c.id from comments c where c.parent_id is null and c.status='published' and c.heat_due_at<=now()
 and not exists(select 1 from comment_heat_refresh_queue q where q.comment_id=c.id)
 order by c.heat_due_at,c.id limit 500 on conflict(comment_id) do nothing`

// A completed queue row can be recreated at attempt one. Match the claiming
// UPDATE's PostgreSQL row version and lease timestamp until its transaction
// removes the row. A superseded transaction rolls back its projection writes.
type statsRefreshClaim struct {
	attempt  int
	lockedAt time.Time
	xid      uint32
}

const (
	statsLeaseIntervalSQL = `interval '5 minutes'`
	currentStatsLeaseSQL  = `status='processing' and locked_at=$2 and xmin=$3 and locked_at>=clock_timestamp()-` + statsLeaseIntervalSQL
)

var errStatsLeaseLost = errors.New("statistics refresh lease superseded")

func (claim statsRefreshClaim) finish(ctx context.Context, tx pgx.Tx, statement string, id int64) error {
	result, err := tx.Exec(ctx, statement, id, claim.lockedAt, claim.xid)
	if err != nil {
		return err
	}
	if result.RowsAffected() == 0 {
		return errStatsLeaseLost
	}
	return nil
}

type contentStatsRefreshTask struct {
	routeID           int64
	refreshMetrics    bool
	refreshPopularity bool
	statsRefreshClaim
}

type commentHeatRefreshTask struct {
	commentID int64
	statsRefreshClaim
}

// StartPopularityRefreshScheduler drains durable, coalescing queues. Request
// transactions only increment lightweight counters and mark a numeric route
// dirty; expensive joins and time-decay calculations never block a user write.
// SKIP LOCKED claims make the same queue safe across multiple backend replicas.
func StartPopularityRefreshScheduler(ctx context.Context, db *pgxpool.Pool) {
	if db == nil {
		return
	}
	lifecycle.Go(ctx, func() {
		lifecycle.Run(ctx, func() { enqueueTimeDependentStats(ctx, db) })
		lifecycle.Run(ctx, func() { drainStatsQueues(ctx, db) })
		lifecycle.Run(ctx, func() { refreshSiteDailyMetrics(ctx, db, true) })
		lifecycle.Run(ctx, func() { refreshSiteCurrentCounters(ctx, db) })
		pollTicker := time.NewTicker(contentStatsPollInterval)
		decayTicker := time.NewTicker(popularityDecayInterval)
		siteCounterTicker := time.NewTicker(siteCounterInterval)
		siteMetricsTicker := time.NewTicker(siteMetricsInterval)
		defer pollTicker.Stop()
		defer decayTicker.Stop()
		defer siteCounterTicker.Stop()
		defer siteMetricsTicker.Stop()
		for {
			select {
			case <-lifecycle.Stopping(ctx):
				return
			case <-pollTicker.C:
				lifecycle.Run(ctx, func() { drainStatsQueues(ctx, db) })
			case <-decayTicker.C:
				lifecycle.Run(ctx, func() { enqueueTimeDependentStats(ctx, db) })
			case <-siteCounterTicker.C:
				lifecycle.Run(ctx, func() { refreshSiteCurrentCounters(ctx, db) })
			case <-siteMetricsTicker.C:
				lifecycle.Run(ctx, func() { refreshSiteDailyMetrics(ctx, db, false) })
			}
		}
	})
}

func refreshSiteCurrentCounters(ctx context.Context, db *pgxpool.Pool) {
	refreshCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if _, err := db.Exec(refreshCtx, `select refresh_site_current_counters()`); err != nil {
		log.Printf("refresh administration current counters: %v", err)
	}
}

func refreshSiteDailyMetrics(ctx context.Context, db *pgxpool.Pool, includeToday bool) {
	refreshCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	dates := []int{1}
	if includeToday {
		dates = append(dates, 0)
	}
	if _, err := db.Exec(refreshCtx, `select refresh_site_daily_metrics(current_date-day_offset)
		from unnest($1::integer[]) day_offset`, dates); err != nil {
		log.Printf("refresh administration site metrics: %v", err)
	}
}

var statsLost, statsNotStarted atomic.Uint64

type statsQueue struct {
	table, key, flags string
	timeout           time.Duration
}

var contentQueue = statsQueue{"content_stats_refresh_queue", "object_route_id", "queue.refresh_metrics,queue.refresh_popularity", 30 * time.Second}
var heatQueue = statsQueue{"comment_heat_refresh_queue", "comment_id", "false,false", 15 * time.Second}

type statsJob struct {
	id                  int64
	metrics, popularity bool
	statsRefreshClaim
}

func drainStatsQueues(ctx context.Context, db *pgxpool.Pool) {
	// The worker executes synchronously. Never start a lease for queued work.
	content, heat := true, true
	for i := 0; i < 8*contentStatsBatchSize && (content || heat) && lifecycle.CanClaim(ctx); i++ {
		if heat && i < 4*contentStatsBatchSize {
			jobs, err := claimCommentHeatTasks(ctx, db, 1)
			if err != nil {
				log.Printf("claim comment heat: %v", err)
			}
			heat = len(jobs) > 0
			if heat {
				if err = processCommentHeatTask(ctx, db, jobs[0]); err != nil {
					log.Printf("refresh comment %d: %v", jobs[0].commentID, err)
				}
			}
		} else {
			heat = false
		}
		if content && lifecycle.CanClaim(ctx) {
			jobs, err := claimContentStatsTasks(ctx, db, 1)
			if err != nil {
				log.Printf("claim content stats: %v", err)
			}
			content = len(jobs) > 0
			if content {
				if err = processContentStatsTask(ctx, db, jobs[0]); err != nil {
					log.Printf("refresh route %d: %v", jobs[0].routeID, err)
				}
			}
		}
	}
}

func (q statsQueue) claim(ctx context.Context, db *pgxpool.Pool, limit int) ([]statsJob, error) {
	// SQL identifiers and projections come exclusively from the two declarations above.
	rows, err := db.Query(ctx, `with exhausted as (
 update `+q.table+` set status='failed',locked_at=null,last_error=case when last_error='' then 'processing lease expired at retry limit' else last_error end,updated_at=now()
 where `+q.key+` in (select `+q.key+` from `+q.table+` where status='processing' and attempts>=$2 and locked_at<now()-`+statsLeaseIntervalSQL+` limit 100 for update skip locked)
 ), candidates as (
 select `+q.key+` from `+q.table+` where (status='pending' and available_at<=now()) or (status='processing' and attempts<$2 and locked_at<now()-`+statsLeaseIntervalSQL+`)
 order by available_at,updated_at,`+q.key+` for update skip locked limit $1
 ) update `+q.table+` queue set status='processing',locked_at=clock_timestamp(),attempts=queue.attempts+1,updated_at=now()
 from candidates where queue.`+q.key+`=candidates.`+q.key+` returning queue.`+q.key+`,`+q.flags+`,queue.attempts,queue.locked_at,queue.xmin`, limit, popularityRefreshMaxAttempts)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (statsJob, error) {
		var job statsJob
		err := row.Scan(&job.id, &job.metrics, &job.popularity, &job.attempt, &job.lockedAt, &job.xid)
		return job, err
	})
}
func claimContentStatsTasks(ctx context.Context, db *pgxpool.Pool, limit int) ([]contentStatsRefreshTask, error) {
	jobs, err := contentQueue.claim(ctx, db, limit)
	tasks := make([]contentStatsRefreshTask, len(jobs))
	for i, j := range jobs {
		tasks[i] = contentStatsRefreshTask{j.id, j.metrics, j.popularity, j.statsRefreshClaim}
	}
	return tasks, err
}
func claimCommentHeatTasks(ctx context.Context, db *pgxpool.Pool, limit int) ([]commentHeatRefreshTask, error) {
	jobs, err := heatQueue.claim(ctx, db, limit)
	tasks := make([]commentHeatRefreshTask, len(jobs))
	for i, j := range jobs {
		tasks[i] = commentHeatRefreshTask{j.id, j.statsRefreshClaim}
	}
	return tasks, err
}
func (q statsQueue) owned() string { return q.key + `=$1 and ` + currentStatsLeaseSQL }
func (q statsQueue) run(ctx context.Context, db *pgxpool.Pool, id int64, claim statsRefreshClaim, project func(context.Context, pgx.Tx) error) error {
	taskCtx, cancel := context.WithTimeout(ctx, q.timeout)
	defer cancel()
	err := pgx.BeginFunc(taskCtx, db, func(tx pgx.Tx) error {
		var ready bool
		err := tx.QueryRow(taskCtx, `select locked_at+`+statsLeaseIntervalSQL+`>clock_timestamp()+make_interval(secs=>$4) from `+q.table+` where `+q.owned(), id, claim.lockedAt, claim.xid, q.timeout.Seconds()).Scan(&ready)
		if errors.Is(err, pgx.ErrNoRows) {
			statsNotStarted.Add(1)
			return errStatsLeaseLost
		}
		if err != nil {
			return err
		}
		if !ready {
			statsNotStarted.Add(1)
			return claim.finish(taskCtx, tx, `update `+q.table+` set status='pending',attempts=attempts-1,locked_at=null,updated_at=now() where `+q.owned(), id)
		}
		if err = project(taskCtx, tx); err != nil {
			return err
		}
		return claim.finish(taskCtx, tx, `delete from `+q.table+` where `+q.owned(), id)
	})
	if errors.Is(err, errStatsLeaseLost) {
		statsLost.Add(1)
		log.Printf("statistics lease lost queue=%s id=%d", q.table, id)
		return nil
	}
	return err
}
func processContentStatsTask(ctx context.Context, db *pgxpool.Pool, task contentStatsRefreshTask) error {
	err := contentQueue.run(ctx, db, task.routeID, task.statsRefreshClaim, func(ctx context.Context, tx pgx.Tx) error {
		if task.refreshMetrics {
			if _, err := tx.Exec(ctx, `select refresh_content_route_metrics($1)`, task.routeID); err != nil {
				return err
			}
		}
		if task.refreshPopularity {
			if _, err := tx.Exec(ctx, `select refresh_content_popularity($1)`, task.routeID); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return errors.Join(err, retryContentStatsTask(ctx, db, task, err))
	}
	return nil
}
func processCommentHeatTask(ctx context.Context, db *pgxpool.Pool, task commentHeatRefreshTask) error {
	err := heatQueue.run(ctx, db, task.commentID, task.statsRefreshClaim, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `select refresh_comment_heat($1)`, task.commentID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `update comments set heat_due_at=case when status='published' and greatest(created_at,last_reply_at)>=now()-interval '90 days'
 then now()+interval '15 minutes' end where id=$1 and parent_id is null`, task.commentID)
		return err
	})
	if err != nil {
		return errors.Join(err, retryCommentHeatTask(ctx, db, task, err))
	}
	return nil
}
func retryContentStatsTask(ctx context.Context, db *pgxpool.Pool, task contentStatsRefreshTask, cause error) error {
	return contentQueue.retry(ctx, db, task.routeID, task.statsRefreshClaim, cause)
}
func retryCommentHeatTask(ctx context.Context, db *pgxpool.Pool, task commentHeatRefreshTask, cause error) error {
	return heatQueue.retry(ctx, db, task.commentID, task.statsRefreshClaim, cause)
}
func (q statsQueue) retry(ctx context.Context, db *pgxpool.Pool, id int64, claim statsRefreshClaim, cause error) error {
	tag, err := db.Exec(ctx, `update `+q.table+` set locked_at=null,status=case when attempts>=$6 then 'failed' else 'pending' end,
 available_at=case when attempts>=$6 then available_at else now()+make_interval(secs=>$4) end,last_error=$5,updated_at=now()
 where `+q.owned(), id, claim.lockedAt, claim.xid, 1<<min(claim.attempt, 8), truncateWorkerError(cause), popularityRefreshMaxAttempts)
	if err != nil {
		return fmt.Errorf("persist %s retry: %w", q.table, err)
	}
	if tag.RowsAffected() == 0 {
		statsLost.Add(1)
	}
	return nil
}
func enqueueTimeDependentStats(ctx context.Context, db *pgxpool.Pool) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	err := pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `insert into stats_schedules(name,next_at) values('decay',now()+interval '9 seconds')
 on conflict(name) do update set next_at=excluded.next_at where stats_schedules.next_at<=now()`)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		if _, err = tx.Exec(ctx, popularityDueStatsEnqueueSQL); err != nil {
			return err
		}
		if _, err = tx.Exec(ctx, commentHeatDueSQL); err != nil {
			return err
		}
		tag, err = tx.Exec(ctx, `insert into stats_schedules(name,next_at) values('missing',now()+interval '15 minutes')
 on conflict(name) do update set next_at=excluded.next_at where stats_schedules.next_at<=now()`)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		_, err = tx.Exec(ctx, `insert into content_stats_refresh_queue(object_route_id,refresh_metrics,refresh_popularity)
 select route.id,true,true from public_routes route left join content_popularity_stats stats on stats.object_route_id=route.id
 where route.entity_type in ('mod','modpack','plugin','map','resource_pack','shader_pack','datapack','addon','minecraft_server')
 and stats.object_route_id is null and not exists(select 1 from content_stats_refresh_queue q where q.object_route_id=route.id)
 order by route.id limit 500 on conflict(object_route_id) do nothing`)
		return err
	})
	if err != nil {
		log.Printf("schedule due statistics: %v", err)
	}
}

func truncateWorkerError(err error) string {
	if err == nil {
		return ""
	}
	return diagnostic.Text(err.Error(), 1000)
}
