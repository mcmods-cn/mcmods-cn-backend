package activity

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"math/rand/v2"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"mcmods-cn-backend/internal/diagnostic"
)

type postgresStore struct {
	db        *pgxpool.Pool
	processor ProjectionProcessor
}

func newPostgresStore(db *pgxpool.Pool, processor ProjectionProcessor) activityStore {
	if db == nil {
		return nil
	}
	return &postgresStore{db: db, processor: processor}
}

func (store *postgresStore) EnqueueDurable(ctx context.Context, event Event) error {
	return enqueueDurable(ctx, store.db, event)
}

// EnqueueDurableTx persists the intent in the caller's business transaction.
// Do not also record this mutation in the post-response middleware.
func EnqueueDurableTx(ctx context.Context, tx pgx.Tx, event Event) error {
	event, valid := normalizeEvent(event)
	if !valid || !IsDurableAction(event.ActionID) {
		return ErrInvalidEvent
	}
	return enqueueDurable(ctx, tx, event)
}

func enqueueDurable(ctx context.Context, query interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}, event Event) error {
	_, err := query.Exec(ctx, `insert into activity_event_outbox(
		user_id,action_id,object_type_id,object_route_id,object_public_id,
		object_entity_type,object_internal_id,markdown_added_bytes,
		markdown_deleted_bytes,occurred_at
	) values($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`,
		event.UserID, event.ActionID, event.ObjectTypeID, nullablePositive(event.ObjectRouteID),
		event.ObjectPublicID, event.ObjectEntityType, nullablePositive(event.ObjectInternalID),
		event.MarkdownAddedBytes, event.MarkdownDeletedBytes, event.OccurredAt.UTC())
	return err
}

func retryDeadlock(ctx context.Context, op func() error) error {
	for attempt := 0; ; attempt++ {
		err := op()
		var pg *pgconn.PgError
		if attempt >= 2 || !errors.As(err, &pg) || pg.Code != "40P01" {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(5+rand.IntN(20)<<attempt) * time.Millisecond):
		}
	}
}

func (store *postgresStore) WriteBestEffort(ctx context.Context, events []Event) error {
	return retryDeadlock(ctx, func() error { return store.writeOnce(ctx, slices.Clone(events)) })
}

func (store *postgresStore) writeOnce(ctx context.Context, events []Event) error {
	if len(events) == 0 {
		return nil
	}
	tx, err := store.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err = store.projectBatch(ctx, tx, events); err != nil {
		return err
	}
	if err = tx.Commit(ctx); err != nil {
		return err
	}
	if store.processor != nil {
		store.processor.ActivityBatchCommitted(ctx, events)
	}
	return nil
}

func (store *postgresStore) DrainDurable(ctx context.Context, limit int) (int, error) {
	var n int
	err := retryDeadlock(ctx, func() error {
		var err error
		n, err = store.drainOnce(ctx, limit)
		return err
	})
	return n, err
}

func (store *postgresStore) drainOnce(ctx context.Context, limit int) (int, error) {
	if limit <= 0 {
		return 0, nil
	}
	tx, err := store.db.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)

	rows, err := tx.Query(ctx, `select id,user_id,action_id,object_type_id,object_route_id,
		object_public_id,object_entity_type,object_internal_id,markdown_added_bytes,
		markdown_deleted_bytes,occurred_at,reward_tasks,coalesce(reward_timezone,''),history_recorded
		from activity_event_outbox where available_at<=now()
		order by available_at,id limit $1 for update skip locked`, limit)
	if err != nil {
		return 0, err
	}
	ids := make([]int64, 0, limit)
	events := make([]Event, 0, limit)
	for rows.Next() {
		var id int64
		var event Event
		event.Reward = &RewardPolicy{}
		var routeID, internalID sql.NullInt64
		if err = rows.Scan(&id, &event.UserID, &event.ActionID, &event.ObjectTypeID, &routeID,
			&event.ObjectPublicID, &event.ObjectEntityType, &internalID, &event.MarkdownAddedBytes,
			&event.MarkdownDeletedBytes, &event.OccurredAt, &event.Reward.Tasks, &event.Reward.Timezone, &event.historyRecorded); err != nil {
			rows.Close()
			return 0, err
		}
		event.Reward.IntentID = id
		if routeID.Valid {
			event.ObjectRouteID = routeID.Int64
		}
		if internalID.Valid {
			event.ObjectInternalID = internalID.Int64
		}
		ids = append(ids, id)
		events = append(events, event)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	rows.Close()
	if len(events) == 0 {
		if err = tx.Commit(ctx); err != nil {
			return 0, err
		}
		return 0, nil
	}
	var committed []Event
	var failures []error
	var isolated []int64
	// Keep the claim locks through rollback of each failed projection. Only
	// item-level errors split. Infrastructure and task configuration retry as a unit.
	var project func([]int64, []Event) error
	project = func(keys []int64, batch []Event) error {
		sp, err := tx.Begin(ctx)
		if err != nil {
			return err
		}
		batch = slices.Clone(batch)
		err = store.projectBatch(ctx, sp, batch)
		if err == nil {
			_, err = sp.Exec(ctx, `delete from activity_event_outbox where id=any($1::bigint[])`, keys)
		}
		if err == nil {
			if err = sp.Commit(ctx); err != nil {
				return err
			}
			committed = append(committed, batch...)
			return nil
		}
		if rollbackErr := sp.Rollback(ctx); rollbackErr != nil {
			return errors.Join(err, rollbackErr)
		}
		var pg *pgconn.PgError
		dataFailure := errors.Is(err, ErrInvalidEvent)
		detail := diagnostic.Text(diagnostic.Safe(err.Error()), 1000)
		if errors.As(err, &pg) {
			if pg.Code == "40P01" || pg.Code == "40001" {
				return err
			}
			dataFailure = pg.Code == "23514" || pg.Code == "23503" || pg.Code == "22003" || pg.Code == "22001"
			detail = "projection sqlstate=" + pg.Code
		}
		if dataFailure && len(keys) > 1 {
			mid := len(keys) / 2
			if err := project(keys[:mid], batch[:mid]); err != nil {
				return err
			}
			return project(keys[mid:], batch[mid:])
		}
		failures = append(failures, err)
		// Reject a malformed source row immediately. A downstream check (for
		// example, a reward constraint) can recover after a deployment or
		// restart. Retry just that item before requiring audited recovery.
		const mark = `update activity_event_outbox set attempts=attempts+1,last_error=$2,
			available_at=case when $3 or ($4 and attempts>=4 and last_error=$2)
				then 'infinity'::timestamptz
				else clock_timestamp()+make_interval(secs=>power(2.0,least(attempts,8)::double precision)) end
			where id=any($1::bigint[])`
		var markErr error
		if dataFailure {
			permanent := errors.Is(err, ErrInvalidEvent) || pg != nil && pg.TableName == "user_activity_events"
			var quarantined bool
			markErr = tx.QueryRow(ctx, mark+` returning available_at='infinity'`, keys, detail, permanent, true).Scan(&quarantined)
			if quarantined {
				isolated = append(isolated, keys[0])
			}
		} else {
			_, markErr = tx.Exec(ctx, mark, keys, detail, false, false)
		}
		if markErr != nil {
			return errors.Join(err, markErr)
		}
		return nil
	}
	if err = project(ids, events); err != nil {
		return 0, err
	}
	if err = tx.Commit(ctx); err != nil {
		return 0, err
	}
	if store.processor != nil && len(committed) > 0 {
		store.processor.ActivityBatchCommitted(ctx, committed)
	}
	for _, id := range isolated {
		slog.Error("activity intent quarantined", "intent_id", id)
	}
	return len(committed), errors.Join(failures...)
}

func (store *postgresStore) DurableBacklog(ctx context.Context) (int64, *time.Time, error) {
	var count int64
	var oldest sql.NullTime
	err := store.db.QueryRow(ctx, `select count(*),min(created_at) from activity_event_outbox`).Scan(&count, &oldest)
	if err != nil {
		return 0, nil, err
	}
	if !oldest.Valid {
		return count, nil, nil
	}
	value := oldest.Time.UTC()
	return count, &value, nil
}

func (store *postgresStore) PoolSnapshot() PoolSnapshot {
	stats := store.db.Stat()
	return PoolSnapshot{
		MaxConns: stats.MaxConns(), TotalConns: stats.TotalConns(), AcquiredConns: stats.AcquiredConns(),
		IdleConns: stats.IdleConns(), EmptyAcquireCount: stats.EmptyAcquireCount(),
		CanceledAcquireCount: stats.CanceledAcquireCount(), AcquireDurationMs: stats.AcquireDuration().Milliseconds(),
	}
}

func writeSiteActivityBatch(ctx context.Context, tx pgx.Tx, events []Event) error {
	return (&postgresStore{}).projectBatch(ctx, tx, events)
}
func (store *postgresStore) projectBatch(ctx context.Context, tx pgx.Tx, events []Event) error {
	if err := resolveObjectRouteIDs(ctx, tx, events); err != nil {
		return err
	}
	history := events
	if slices.ContainsFunc(events, func(e Event) bool { return e.historyRecorded }) {
		history = slices.DeleteFunc(slices.Clone(events), func(e Event) bool { return e.historyRecorded })
	}
	if len(history) > 0 {
		if err := copyActivityEvents(ctx, tx, history); err != nil {
			return err
		}
	}
	if err := store.processDurableProjections(ctx, tx, events); err != nil {
		return err
	}
	eventTimes := make([]time.Time, 0, len(events))
	actorIDs := make([]int64, 0, len(events))
	for _, event := range events {
		if event.UserID <= 0 {
			continue
		}
		eventTimes = append(eventTimes, event.OccurredAt.UTC())
		actorIDs = append(actorIDs, event.UserID)
	}
	if len(eventTimes) > 0 {
		_, err := tx.Exec(ctx, `select record_site_activity_batch($1::timestamptz[],$2::bigint[])`, eventTimes, actorIDs)
		return err
	}
	return nil
}

func (store *postgresStore) processDurableProjections(ctx context.Context, tx pgx.Tx, events []Event) error {
	if store.processor == nil {
		return nil
	}
	return store.processor.ProcessActivityBatchTx(ctx, tx, events)
}

type routeQueryer interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}

type activityCopier interface {
	CopyFrom(context.Context, pgx.Identifier, []string, pgx.CopyFromSource) (int64, error)
}

func copyActivityEvents(ctx context.Context, target activityCopier, events []Event) error {
	events = slices.Clone(events)
	slices.SortStableFunc(events, func(a, b Event) int {
		return cmp.Or(cmp.Compare(a.UserID, b.UserID), a.OccurredAt.UTC().Truncate(24*time.Hour).Compare(b.OccurredAt.UTC().Truncate(24*time.Hour)))
	})
	rows := make([][]any, 0, len(events))
	for _, event := range events {
		rows = append(rows, []any{
			event.UserID, event.ActionID, event.ObjectTypeID, nullablePositive(event.ObjectRouteID),
			event.MarkdownAddedBytes, event.MarkdownDeletedBytes, event.OccurredAt.UTC(),
		})
	}
	_, err := target.CopyFrom(ctx, pgx.Identifier{"user_activity_events"}, []string{
		"user_id", "action_id", "object_type_id", "object_route_id",
		"markdown_added_bytes", "markdown_deleted_bytes", "occurred_at",
	}, pgx.CopyFromRows(rows))
	return err
}

func resolveObjectRouteIDs(ctx context.Context, queryer routeQueryer, events []Event) error {
	publicIDs := make([]string, 0, len(events))
	seen := make(map[string]struct{}, len(events))
	for _, event := range events {
		if event.ObjectRouteID > 0 || event.ObjectPublicID == "" {
			continue
		}
		if _, exists := seen[event.ObjectPublicID]; exists {
			continue
		}
		seen[event.ObjectPublicID] = struct{}{}
		publicIDs = append(publicIDs, event.ObjectPublicID)
	}
	resolvedPublicIDs := make(map[string]int64, len(publicIDs))
	if len(publicIDs) > 0 {
		rows, err := queryer.Query(ctx, `select public_id,id from public_routes where public_id=any($1)`, publicIDs)
		if err != nil {
			return err
		}
		for rows.Next() {
			var publicID string
			var routeID int64
			if err = rows.Scan(&publicID, &routeID); err != nil {
				rows.Close()
				return err
			}
			resolvedPublicIDs[publicID] = routeID
		}
		if err = rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
	}
	type internalKey struct {
		entityType string
		internalID int64
	}
	type resolvedRoute struct {
		id       int64
		publicID string
	}
	entityTypes := make([]string, 0, len(events))
	internalIDs := make([]int64, 0, len(events))
	seenInternal := make(map[internalKey]struct{}, len(events))
	for _, event := range events {
		if event.ObjectRouteID > 0 || event.ObjectEntityType == "" || event.ObjectInternalID <= 0 {
			continue
		}
		key := internalKey{entityType: event.ObjectEntityType, internalID: event.ObjectInternalID}
		if _, exists := seenInternal[key]; exists {
			continue
		}
		seenInternal[key] = struct{}{}
		entityTypes = append(entityTypes, key.entityType)
		internalIDs = append(internalIDs, key.internalID)
	}
	resolvedInternalIDs := make(map[internalKey]resolvedRoute, len(entityTypes))
	if len(entityTypes) > 0 {
		rows, err := queryer.Query(ctx, `select route.entity_type,route.internal_id,route.id,route.public_id
			from public_routes route
			join unnest($1::text[],$2::bigint[]) input(entity_type,internal_id)
			  on input.entity_type=route.entity_type and input.internal_id=route.internal_id`, entityTypes, internalIDs)
		if err != nil {
			return err
		}
		for rows.Next() {
			var key internalKey
			var route resolvedRoute
			if err = rows.Scan(&key.entityType, &key.internalID, &route.id, &route.publicID); err != nil {
				rows.Close()
				return err
			}
			resolvedInternalIDs[key] = route
		}
		if err = rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
	}
	for index := range events {
		if events[index].ObjectRouteID > 0 {
			continue
		}
		if events[index].ObjectPublicID != "" {
			events[index].ObjectRouteID = resolvedPublicIDs[events[index].ObjectPublicID]
		}
		if events[index].ObjectRouteID <= 0 && events[index].ObjectInternalID > 0 {
			key := internalKey{entityType: events[index].ObjectEntityType, internalID: events[index].ObjectInternalID}
			route := resolvedInternalIDs[key]
			events[index].ObjectRouteID = route.id
			if events[index].ObjectPublicID == "" {
				events[index].ObjectPublicID = route.publicID
			}
		}
	}
	return nil
}

func nullablePositive(value int64) any {
	if value <= 0 {
		return nil
	}
	return value
}

// RecordWithIDTx is for revisions that must link to an immediate history ID.
// A single statement captures the same route, timestamp and policy for the
// projection. System imports have no actor and therefore no reward intent.
func RecordWithIDTx(ctx context.Context, tx pgx.Tx, event Event) (string, error) {
	events := []Event{event}
	if err := resolveObjectRouteIDs(ctx, tx, events); err != nil {
		return "", err
	}
	if events[0].ObjectRouteID <= 0 {
		return "", pgx.ErrNoRows
	}
	var id string
	err := tx.QueryRow(ctx, `with recorded as (
 insert into user_activity_events(user_id,action_id,object_type_id,object_route_id,occurred_at,markdown_added_bytes,markdown_deleted_bytes)
 values(nullif($1::bigint,0),$2,$3,$4,clock_timestamp(),$5,$6) returning *
 ), intent as (
 insert into activity_event_outbox(user_id,action_id,object_type_id,object_route_id,object_public_id,occurred_at,markdown_added_bytes,markdown_deleted_bytes,history_recorded)
 select e.user_id,e.action_id,e.object_type_id,e.object_route_id,r.public_id,e.occurred_at,e.markdown_added_bytes,e.markdown_deleted_bytes,true
 from recorded e join public_routes r on r.id=e.object_route_id where e.user_id is not null
 ) select id::text from recorded`, event.UserID, event.ActionID, event.ObjectTypeID, events[0].ObjectRouteID, event.MarkdownAddedBytes, event.MarkdownDeletedBytes).Scan(&id)
	return id, err
}
