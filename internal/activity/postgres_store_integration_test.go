package activity

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"mcmods-cn-backend/internal/config"
	"mcmods-cn-backend/internal/database"
)

type replayProjectionProcessor struct {
	fail      bool
	attempts  int
	committed int
}

func (processor *replayProjectionProcessor) ProcessActivityBatch(context.Context, []Event) error {
	return errors.New("durable projection used the non-transactional processor")
}

func (processor *replayProjectionProcessor) ProcessActivityBatchTx(ctx context.Context, tx pgx.Tx, events []Event) error {
	processor.attempts++
	if processor.fail {
		return errors.New(strings.Repeat("错", 334))
	}
	for _, event := range events {
		if _, err := tx.Exec(ctx, `insert into durable_projection_probe(user_id,projected)
			values($1,1) on conflict(user_id) do update
			set projected=durable_projection_probe.projected+1`, event.UserID); err != nil {
			return err
		}
	}
	return nil
}

func (processor *replayProjectionProcessor) ActivityBatchCommitted(context.Context, []Event) {
	processor.committed++
}

func TestSiteActivityRefreshSerializesAcrossUTCDaysIntegration(t *testing.T) {
	if os.Getenv("MCMODS_RUN_DB_INTEGRATION") != "1" {
		t.Skip("requires isolated PostgreSQL")
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	fixture, err := database.NewIsolatedTestSchema(ctx, config.Load().DB.ConnString(), 4)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := fixture.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})
	pool := fixture.Pool
	var userID int64
	if err = pool.QueryRow(ctx, `insert into users(username,email,password_hash) values('metrics','metrics@example.test','unused') returning id`).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	events := []Event{{UserID: userID, ActionID: ActionCreate, ObjectTypeID: ObjectUser, OccurredAt: now}, {UserID: userID, ActionID: ActionCreate, ObjectTypeID: ObjectUser, OccurredAt: now.AddDate(0, 0, -1)}}
	const refresh = `select refresh_site_daily_metrics($1::date-1),refresh_site_daily_metrics($1::date)`
	for i, refreshFirst := range []bool{true, false} {
		holder, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer holder.Rollback(ctx)
		if refreshFirst {
			_, err = holder.Exec(ctx, refresh, now)
		} else {
			err = writeSiteActivityBatch(ctx, holder, events)
		}
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() {
			if refreshFirst {
				done <- newPostgresStore(pool, nil).WriteBestEffort(ctx, events)
			} else {
				_, err := pool.Exec(ctx, refresh, now)
				done <- err
			}
		}()
		for {
			var blocked bool
			if err = pool.QueryRow(ctx, `select exists(select from pg_stat_activity where datname=current_database() and $1::int=any(pg_blocking_pids(pid)))`, holder.Conn().PgConn().PID()).Scan(&blocked); err != nil {
				t.Fatal(err)
			}
			if blocked {
				break
			}
			select {
			case early := <-done:
				t.Fatalf("concurrent projection did not wait: %v", early)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			case <-time.After(10 * time.Millisecond):
			}
		}
		if err = holder.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		if err = <-done; err != nil {
			t.Fatal(err)
		}
		var days int
		if err = pool.QueryRow(ctx, `select count(*) from site_daily_metrics where metric_date between $1::date-1 and $1::date and actions=$2 and active_users=1`, now, i+1).Scan(&days); err != nil || days != 2 {
			t.Fatalf("verified %d UTC days at %d actions error=%v", days, i+1, err)
		}
	}
}

func TestDurableOutboxProjectionFailureRollsBackAndReplaysIntegration(t *testing.T) {
	if os.Getenv("MCMODS_RUN_DB_INTEGRATION") != "1" {
		t.Skip("set MCMODS_RUN_DB_INTEGRATION=1 to verify atomic durable activity projection")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	// PostgreSQL does not resolve unqualified application functions in
	// pg_temp. Use an owned ordinary schema for the transaction's projection.
	fixture, err := database.NewIsolatedTestSchema(ctx, config.Load().DB.ConnString(), 1)
	if err != nil {
		t.Fatal(err)
	}
	pool := fixture.Pool
	defer func() {
		if dropErr := fixture.Close(context.Background()); dropErr != nil {
			t.Errorf("drop ephemeral schema: %v", dropErr)
		}
	}()
	if _, err = pool.Exec(ctx, `create temporary table durable_projection_probe(
		user_id bigint primary key,projected integer not null)`); err != nil {
		t.Fatal(err)
	}

	var userID int64
	suffix := time.Now().UnixNano()
	if err = pool.QueryRow(ctx, `insert into users(username,email,password_hash,email_verified)
		values($1,$2,'projection-replay-test',true) returning id`,
		fmt.Sprintf("projection-replay-%d", suffix), fmt.Sprintf("projection-replay-%d@example.invalid", suffix)).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	processor := &replayProjectionProcessor{fail: true}
	store := newPostgresStore(pool, processor)
	if err = store.EnqueueDurable(ctx, Event{
		UserID: userID, ActionID: ActionCreate, ObjectTypeID: ObjectUser, OccurredAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}

	if count, drainErr := store.DrainDurable(ctx, 10); drainErr == nil || !strings.Contains(drainErr.Error(), "错") || count != 0 {
		t.Fatalf("failed projection drained count=%d err=%v; want 0/error", count, drainErr)
	}
	assertDurableActivityState(t, ctx, pool, userID, 1, 0)
	assertDurableProjectionState(t, ctx, pool, userID, 0)
	if processor.committed != 0 {
		t.Fatalf("post-commit hook called %d times after rollback", processor.committed)
	}
	if processor.attempts != 1 {
		t.Fatalf("transactional processor called %d times after failure; want 1", processor.attempts)
	}

	var detail string
	var retried bool
	if err := pool.QueryRow(ctx, `select last_error,attempts=1 and available_at>created_at from activity_event_outbox where user_id=$1`, userID).Scan(&detail, &retried); err != nil || detail != strings.Repeat("错", 333) || !retried {
		t.Fatalf("failure did not preserve its diagnostic and backoff: bytes=%d, retried=%t, err=%v", len(detail), retried, err)
	}
	processor.fail = false
	if _, err = pool.Exec(ctx, `update activity_event_outbox set available_at=clock_timestamp() where user_id=$1`, userID); err != nil {
		t.Fatal(err)
	}
	if count, drainErr := store.DrainDurable(ctx, 10); drainErr != nil || count != 1 {
		t.Fatalf("replayed projection drained count=%d err=%v; want 1/nil", count, drainErr)
	}
	assertDurableActivityState(t, ctx, pool, userID, 0, 1)
	assertDurableProjectionState(t, ctx, pool, userID, 1)
	if processor.committed != 1 {
		t.Fatalf("post-commit hook called %d times; want 1", processor.committed)
	}
	if processor.attempts != 2 {
		t.Fatalf("transactional processor called %d times after replay; want 2", processor.attempts)
	}
	t.Run("best effort view rolls back both facts and rewards", func(t *testing.T) {
		events := []Event{{UserID: userID, ActionID: ActionView, ObjectTypeID: ObjectUser, OccurredAt: time.Now().UTC()}}
		processor.fail = true
		if err := store.WriteBestEffort(ctx, events); err == nil {
			t.Fatal("view committed with failed projection")
		}
		assertDurableActivityState(t, ctx, pool, userID, 0, 1)
		assertDurableProjectionState(t, ctx, pool, userID, 1)
		processor.fail = false
		if err := store.WriteBestEffort(ctx, events); err != nil {
			t.Fatal(err)
		}
		assertDurableActivityState(t, ctx, pool, userID, 0, 2)
		assertDurableProjectionState(t, ctx, pool, userID, 2)
	})
}

func assertDurableActivityState(t *testing.T, ctx context.Context, pool *pgxpool.Pool, userID int64, wantOutbox, wantRaw int) {
	t.Helper()
	var outboxRows, rawRows int
	if err := pool.QueryRow(ctx, `select
		(select count(*) from activity_event_outbox where user_id=$1),
		(select count(*) from user_activity_events where user_id=$1)`, userID).Scan(&outboxRows, &rawRows); err != nil {
		t.Fatal(err)
	}
	if outboxRows != wantOutbox || rawRows != wantRaw {
		t.Fatalf("durable state outbox=%d raw=%d; want %d/%d", outboxRows, rawRows, wantOutbox, wantRaw)
	}
}

func assertDurableProjectionState(t *testing.T, ctx context.Context, pool *pgxpool.Pool, userID int64, want int) {
	t.Helper()
	var projected int
	if err := pool.QueryRow(ctx, `select coalesce(max(projected),0) from durable_projection_probe where user_id=$1`, userID).Scan(&projected); err != nil {
		t.Fatal(err)
	}
	if projected != want {
		t.Fatalf("durable projection=%d; want %d", projected, want)
	}
}

func TestDurableOutboxSurvivesProducerAndDrainsExactlyOnceAcrossWorkers(t *testing.T) {
	if os.Getenv("MCMODS_RUN_DB_INTEGRATION") != "1" {
		t.Skip("set MCMODS_RUN_DB_INTEGRATION=1 with an isolated PostgreSQL test database")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	pool, err := pgxpool.New(ctx, config.Load().DB.ConnString())
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err = database.Initialize(ctx, pool); err != nil {
		t.Fatal(err)
	}

	suffix := time.Now().UnixNano()
	var userID, routeID int64
	err = pool.QueryRow(ctx, `insert into users(username,email,password_hash,email_verified)
		values($1,$2,'integration-test',true) returning id`,
		fmt.Sprintf("activity-it-%d", suffix), fmt.Sprintf("activity-it-%d@example.invalid", suffix)).Scan(&userID)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, _ = pool.Exec(context.Background(), `delete from user_activity_events where user_id=$1`, userID)
		_, _ = pool.Exec(context.Background(), `delete from users where id=$1`, userID)
	}()
	if err = pool.QueryRow(ctx, `select id from public_routes where entity_type='user' and internal_id=$1`, userID).Scan(&routeID); err != nil {
		t.Fatal(err)
	}

	producer := newPostgresStore(pool, nil)
	const eventCount = 20
	for index := range eventCount {
		err = producer.EnqueueDurable(ctx, Event{
			UserID: userID, ActionID: ActionCreate, ObjectTypeID: ObjectUser,
			ObjectRouteID: routeID, MarkdownAddedBytes: index, OccurredAt: time.Now().UTC(),
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	var queued int
	if err = pool.QueryRow(ctx, `select count(*) from activity_event_outbox where user_id=$1`, userID).Scan(&queued); err != nil || queued != eventCount {
		t.Fatalf("durable queue count=%d err=%v", queued, err)
	}

	var drained atomic.Int64
	var workers sync.WaitGroup
	for range 4 {
		workers.Add(1)
		go func() {
			defer workers.Done()
			consumer := newPostgresStore(pool, nil)
			for {
				count, drainErr := consumer.DrainDurable(ctx, 5)
				if drainErr != nil {
					t.Errorf("drain durable outbox: %v", drainErr)
					return
				}
				drained.Add(int64(count))
				if count == 0 {
					return
				}
			}
		}()
	}
	workers.Wait()
	if drained.Load() != eventCount {
		t.Fatalf("drained %d events, want %d", drained.Load(), eventCount)
	}
	var remaining, persisted, statisticsCount int
	if err = pool.QueryRow(ctx, `select count(*) from activity_event_outbox where user_id=$1`, userID).Scan(&remaining); err != nil {
		t.Fatal(err)
	}
	if err = pool.QueryRow(ctx, `select count(*) from user_activity_events where user_id=$1 and action_id=$2`, userID, ActionCreate).Scan(&persisted); err != nil {
		t.Fatal(err)
	}
	if err = pool.QueryRow(ctx, `select coalesce((action_counts->>'create')::int,0) from user_statistics_totals where user_id=$1`, userID).Scan(&statisticsCount); err != nil {
		t.Fatal(err)
	}
	if remaining != 0 || persisted != eventCount || statisticsCount != eventCount {
		t.Fatalf("remaining=%d persisted=%d statistics=%d", remaining, persisted, statisticsCount)
	}
}

func TestDurableOutboxConcurrentLoadIntegration(t *testing.T) {
	if os.Getenv("MCMODS_RUN_ACTIVITY_LOAD") != "1" {
		t.Skip("set MCMODS_RUN_ACTIVITY_LOAD=1 only against an authorized development/test database")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	poolConfig, err := pgxpool.ParseConfig(config.Load().DB.ConnString())
	if err != nil {
		t.Fatal(err)
	}
	poolConfig.MaxConns = 12
	poolConfig.MinConns = 2
	pool, err := pgxpool.NewWithConfig(ctx, poolConfig)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err = database.Initialize(ctx, pool); err != nil {
		t.Fatal(err)
	}

	suffix := time.Now().UnixNano()
	var userID, routeID int64
	err = pool.QueryRow(ctx, `insert into users(username,email,password_hash,email_verified)
		values($1,$2,'activity-load-test',true) returning id`,
		fmt.Sprintf("activity-load-%d", suffix), fmt.Sprintf("activity-load-%d@example.invalid", suffix)).Scan(&userID)
	if err != nil {
		t.Fatal(err)
	}
	if err = pool.QueryRow(ctx, `select id from public_routes where entity_type='user' and internal_id=$1`, userID).Scan(&routeID); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, _ = pool.Exec(context.Background(), `delete from user_activity_events where user_id=$1`, userID)
		_, _ = pool.Exec(context.Background(), `delete from users where id=$1`, userID)
	}()

	options := Options{
		BatchSize: 256, QueueCapacity: 4096, FlushInterval: 20 * time.Millisecond,
		RetryMinDelay: 20 * time.Millisecond, RetryMaxDelay: time.Second,
		WriteTimeout: 10 * time.Second, DurableEnqueueTimeout: 5 * time.Second,
	}
	monitors := make([]*Monitor, 4)
	for index := range monitors {
		monitors[index] = NewMonitor(pool, nil, options)
	}
	defer func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer closeCancel()
		for _, monitor := range monitors {
			_ = monitor.Close(closeCtx)
		}
	}()

	const eventCount = 2000
	startedAt := time.Now()
	jobs := make(chan int)
	errCh := make(chan error, 32)
	var producers sync.WaitGroup
	for worker := range 20 {
		producers.Add(1)
		go func(workerID int) {
			defer producers.Done()
			for sequence := range jobs {
				event := Event{UserID: userID, ActionID: ActionEdit, ObjectTypeID: ObjectUser,
					ObjectRouteID: routeID, MarkdownAddedBytes: sequence % 100, OccurredAt: time.Now().UTC()}
				if enqueueErr := monitors[workerID%len(monitors)].RecordDurable(ctx, event); enqueueErr != nil {
					select {
					case errCh <- enqueueErr:
					default:
					}
					cancel()
					return
				}
			}
		}(worker)
	}
sendJobs:
	for sequence := range eventCount {
		select {
		case jobs <- sequence:
		case <-ctx.Done():
			break sendJobs
		}
	}
	close(jobs)
	producers.Wait()
	close(errCh)
	for enqueueErr := range errCh {
		t.Fatalf("concurrent durable enqueue failed: %v", enqueueErr)
	}
	if err := ctx.Err(); err != nil {
		t.Fatalf("concurrent durable enqueue cancelled: %v", err)
	}
	enqueueDuration := time.Since(startedAt)

	deadline := time.Now().Add(45 * time.Second)
	var persisted, queued int
	for time.Now().Before(deadline) {
		if err = pool.QueryRow(ctx, `select count(*) from user_activity_events where user_id=$1 and action_id=$2`, userID, ActionEdit).Scan(&persisted); err != nil {
			t.Fatal(err)
		}
		if err = pool.QueryRow(ctx, `select count(*) from activity_event_outbox where user_id=$1`, userID).Scan(&queued); err != nil {
			t.Fatal(err)
		}
		if persisted == eventCount && queued == 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if persisted != eventCount || queued != 0 {
		t.Fatalf("load drain incomplete: persisted=%d queued=%d", persisted, queued)
	}
	totalDuration := time.Since(startedAt)
	t.Logf("durable activity load: events=%d producers=20 consumers=4 enqueue=%s enqueue_rate=%.2f/s total=%s total_rate=%.2f/s",
		eventCount, enqueueDuration, float64(eventCount)/enqueueDuration.Seconds(), totalDuration, float64(eventCount)/totalDuration.Seconds())
}
