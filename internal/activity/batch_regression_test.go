package activity

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"mcmods-cn-backend/internal/config"
	"mcmods-cn-backend/internal/database"
)

func TestBoundedDeadlockRetry(t *testing.T) {
	for _, tc := range []struct {
		code string
		want int
	}{{"40P01", 3}, {"23514", 1}, {"08006", 1}} {
		n := 0
		err := retryDeadlock(t.Context(), func() error { n++; return &pgconn.PgError{Code: tc.code} })
		if n != tc.want || err == nil {
			t.Fatalf("%s: %d %v", tc.code, n, err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if !errors.Is(retryDeadlock(ctx, func() error { return &pgconn.PgError{Code: "40P01"} }), context.Canceled) {
		t.Fatal("ignored cancellation")
	}
}

func TestReverseActivityCopyIntegration(t *testing.T) {
	if os.Getenv("MCMODS_RUN_DB_INTEGRATION") != "1" {
		t.Skip("requires PostgreSQL")
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	f, err := database.NewIsolatedTestSchema(ctx, config.Load().DB.ConnString(), 4)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close(context.Background())
	db := f.Pool
	if _, err = db.Exec(ctx, `insert into users(username,email,password_hash) values('first','first@x.test','x'),('second','second@x.test','x')`); err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 1, 1, 21, 0, 0, 0, time.UTC)
	// A date-wide exclusive lock would block the second connection even for
	// disjoint actors. A refresh must still conflict with the writer.
	writer, err := db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Rollback(ctx)
	if _, err = writer.Exec(ctx, `select record_site_activity_batch(array['2025-12-01 00:00+00'::timestamptz],array[1::bigint])`); err != nil {
		t.Fatal(err)
	}
	other, err := db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Rollback(ctx)
	if _, err = other.Exec(ctx, `set local lock_timeout='1000ms';select record_site_activity_batch(array['2025-12-01 00:00+00'::timestamptz],array[2::bigint])`); err != nil {
		t.Fatal("independent shard blocked", err)
	}
	var refresh bool
	if err = other.QueryRow(ctx, `select pg_try_advisory_xact_lock(1936027697,'2025-12-01'::date-'2000-01-01'::date)`).Scan(&refresh); err != nil || refresh {
		t.Fatal("refresh raced a writer", err)
	}
	if err = other.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err = writer.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	for range 4 {
		ready := make(chan bool, 2)
		start := make(chan struct{})
		done := make(chan error, 2)
		for i := range 2 {
			go func() {
				tx, err := db.Begin(ctx)
				ready <- true
				<-start
				if err == nil {
					defer tx.Rollback(ctx)
					rows := make([][]any, 200)
					for j := range rows {
						rows[j] = []any{int64(1 + (i+j/100)%2), ActionCreate, ObjectUser, at}
					}
					// Deliberately bypass the client sort and retry, exercising the transition table.
					_, err = tx.CopyFrom(ctx, pgx.Identifier{"user_activity_events"}, []string{"user_id", "action_id", "object_type_id", "occurred_at"}, pgx.CopyFromRows(rows))
					if err == nil {
						err = tx.Commit(ctx)
					}
				}
				done <- err
			}()
		}
		<-ready
		<-ready
		close(start)
		for range 2 {
			if err = <-done; err != nil {
				t.Fatal(err)
			}
		}
	}
	var n int
	if err = db.QueryRow(ctx, `select count(*) from user_statistics_daily d join user_statistics_totals t using(user_id)
 where d.action_count=800 and t.action_count=800 and d.action_counts->>'create'='800'`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("stats %d %v", n, err)
	}
	if _, err = db.Exec(ctx, `select refresh_site_current_counters();delete from user_activity_events;select refresh_site_daily_metrics('2026-01-01');select refresh_site_daily_metrics('2026-01-01')`); err != nil {
		t.Fatal(err)
	}
	if err = db.QueryRow(ctx, `select actions from site_daily_metrics where active_users=2 and metric_date='2026-01-01'`).Scan(&n); err != nil || n != 1600 {
		t.Fatalf("retained %d %v", n, err)
	}
	if _, err = db.Exec(ctx, `alter table user_activity_events add constraint bad_actor check(user_id<>2);
 insert into activity_event_outbox(user_id,action_id,object_type_id,occurred_at) values(1,2,1,now()),(2,2,1,now())`); err != nil {
		t.Fatal(err)
	}
	store := newPostgresStore(db, nil)
	if n, err := store.DrainDurable(ctx, 2); n != 1 || err == nil {
		t.Fatalf("split %d %v", n, err)
	}
	if _, err = db.Exec(ctx, `alter table user_activity_events drop constraint bad_actor;select recover_activity_intent(id,'constraint repaired') from activity_event_outbox where available_at='infinity' and last_error='projection sqlstate=23514'`); err != nil {
		t.Fatal(err)
	}
	if n, err := store.DrainDurable(ctx, 2); n != 1 || err != nil {
		t.Fatalf("recovery %d %v", n, err)
	}

	// A downstream constraint can clear after a restart. Back off only the
	// affected event, and quarantine a persistent fault on the fifth failure.
	if _, err := db.Exec(ctx, `create table durable_projection_probe(user_id bigint primary key check(user_id<>2),projected int);
		insert into activity_event_outbox(user_id,action_id,object_type_id,occurred_at)
		values(2,2,1,now()),(1,2,1,now())`); err != nil {
		t.Fatal(err)
	}
	store = newPostgresStore(db, &replayProjectionProcessor{})
	for attempt := 1; attempt <= 5; attempt++ {
		wanted := 0
		if attempt == 1 {
			wanted = 1
		}
		if n, err := store.DrainDurable(ctx, 2); n != wanted || err == nil {
			t.Fatalf("downstream failure %d: committed %d, err %v", attempt, n, err)
		}
		var valid bool
		if err := db.QueryRow(ctx, `select user_id=2 and attempts=$1 and (available_at='infinity')=($1=5)
			and (select projected=1 from durable_projection_probe where user_id=1)
			from activity_event_outbox`, attempt).Scan(&valid); err != nil || !valid {
			t.Fatalf("downstream failure %d: wrong retry or committed data: %v", attempt, err)
		}
		if _, err := db.Exec(ctx, `update activity_event_outbox set available_at=now() where isfinite(available_at)`); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := store.DrainDurable(ctx, 2); n != 0 || err != nil {
		t.Fatalf("quarantined event retried: %d %v", n, err)
	}
}

type independentActivityStore struct {
	*fakeActivityStore
	drained chan struct{}
}

func (s *independentActivityStore) DrainDurable(context.Context, int) (int, error) {
	select {
	case s.drained <- struct{}{}:
	default:
	}
	return 0, nil
}
func TestDurableDrainWhileViewsAreBlocked(t *testing.T) {
	store := &independentActivityStore{&fakeActivityStore{writeEntered: make(chan struct{}, 1), releaseWrite: make(chan struct{})}, make(chan struct{}, 1)}
	m := newMonitor(store, Options{BatchSize: 1, QueueCapacity: 2, FlushInterval: time.Hour, WriteTimeout: 5 * time.Second})
	defer func() {
		close(store.releaseWrite)
		if err := m.Close(context.Background()); err != nil {
			t.Error(err)
		}
	}()
	if !m.RecordBestEffort(testViewEvent()) {
		t.Fatal("view rejected")
	}
	select {
	case <-store.writeEntered:
	case <-time.After(time.Second):
		t.Fatal("missing view write")
	}
	select {
	case m.wake <- struct{}{}:
	case <-time.After(time.Second):
		t.Fatal("wake blocked")
	}
	select {
	case <-store.drained:
	case <-time.After(time.Second):
		t.Fatal("blocked write starved durable drain")
	}
}
