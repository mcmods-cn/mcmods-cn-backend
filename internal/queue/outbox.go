package queue

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/sync/errgroup"

	"mcmods-cn-backend/internal/diagnostic"
	"mcmods-cn-backend/internal/lifecycle"
)

var errStreamBackpressure = errors.New("JetStream capacity unavailable")

type OutboxMetrics struct {
	Published uint64
	Failed    uint64
	Retried   uint64
	Dead      uint64
}

type OutboxDispatcher struct {
	db    *pgxpool.Pool
	queue *Client

	idErr       error
	workerID    string
	lease       time.Duration
	mu          sync.Mutex
	active      map[string]int
	totalActive int
	published   atomic.Uint64
	failed      atomic.Uint64
	retried     atomic.Uint64
	dead        atomic.Uint64
}

type outboxRecord struct {
	ID, Attempts, MaxAttempts int64
	Event                     EventEnvelope
	TaskCode                  string
	localConsumer             bool
}

func EnqueueTx(ctx context.Context, tx pgx.Tx, taskCode, eventType, aggregateType, aggregateID, traceID string, payload any) (string, error) {
	if tx == nil {
		return "", errors.New("outbox transaction is required")
	}
	if taskCode == "" || eventType == "" || aggregateType == "" || aggregateID == "" {
		return "", errors.New("outbox event identity is incomplete")
	}
	if trace := diagnostic.From(ctx); trace.ID != "" {
		traceID = trace.ID
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	eventID, err := NewID()
	if err != nil {
		return "", err
	}
	_, err = tx.Exec(ctx, `insert into nats_outbox(
		event_id,event_type,schema_version,subject,aggregate_type,aggregate_id,trace_id,payload,occurred_at,status,available_at,operation_id,delivery_id)
		values($1,$2,1,$3,$4,$5,$6,$7::jsonb,now(),'pending',now(),gen_random_uuid()::text,gen_random_uuid()::text)`,
		eventID, eventType, taskCode, aggregateType, aggregateID, traceID, string(raw))
	return eventID, err
}

// OutboxEntry identifies one event in a batch for the same task and aggregate type.
type OutboxEntry struct {
	EventType, AggregateID string
	Payload                any
}

// EnqueueBatchTx preserves independent delivery, tracing and replay identities.
func EnqueueBatchTx(ctx context.Context, tx pgx.Tx, taskCode, aggregateType string, events []OutboxEntry) error {
	if tx == nil || taskCode == "" || aggregateType == "" {
		return errors.New("outbox batch identity is incomplete")
	}
	for len(events) > 0 {
		n := min(512, len(events))
		ids, types, keys, payloads := make([]string, n), make([]string, n), make([]string, n), make([]string, n)
		for i, e := range events[:n] {
			if e.EventType == "" || e.AggregateID == "" {
				return errors.New("outbox event identity is incomplete")
			}
			raw, err := json.Marshal(e.Payload)
			if err != nil {
				return err
			}
			id, err := NewID()
			if err != nil {
				return err
			}
			ids[i], types[i], keys[i], payloads[i] = id, e.EventType, e.AggregateID, string(raw)
		}
		tag, err := tx.Exec(ctx, `insert into nats_outbox(
            event_id,event_type,schema_version,subject,aggregate_type,aggregate_id,trace_id,payload,occurred_at,status,available_at,operation_id,delivery_id)
            select id,kind,1,$5,$6,agg,$7,body::jsonb,now(),'pending',now(),gen_random_uuid()::text,gen_random_uuid()::text
            from unnest($1::text[],$2::text[],$3::text[],$4::text[]) e(id,kind,agg,body)`, ids, types, keys, payloads, taskCode, aggregateType, diagnostic.From(ctx).ID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != int64(n) {
			return errors.New("incomplete outbox batch")
		}
		events = events[n:]
	}
	return nil
}

func NewOutboxDispatcher(db *pgxpool.Pool, client *Client) *OutboxDispatcher {
	id, err := NewID()
	return &OutboxDispatcher{db: db, queue: client, idErr: err, workerID: "dispatcher-" + id, lease: 5 * time.Minute, active: make(map[string]int)}
}

func NewPostgresDeadLetterSink(db *pgxpool.Pool) DeadLetterSink {
	return func(ctx context.Context, dead DeadLetter) error {
		if db == nil {
			return errors.New("dead letter database is required")
		}
		err := storeLetter(ctx, db, dead)
		var pg *pgconn.PgError
		if !errors.Is(err, ErrInvalidEventEnvelope) && !(errors.As(err, &pg) && (strings.HasPrefix(pg.Code, "22") || pg.Code == "54000" || pg.Code == "54001")) {
			return err
		}
		// Bad identity or an unrepresentable jsonb value must never occupy
		// a real event's replay slot. Retain an idempotent, non-replayable record.
		return storeLetter(ctx, db, quarantineLetter(dead))
	}
}

func quarantineLetter(d DeadLetter) DeadLetter {
	hash := sha256.Sum256(d.Payload)
	prefix := d.Payload[:min(len(d.Payload), 4096)]
	payload, _ := json.Marshal(map[string]any{"base64": base64.StdEncoding.EncodeToString(prefix), "bytes": len(d.Payload), "sha256": fmt.Sprintf("%x", hash)})
	id := fmt.Sprintf("quarantine-%x", sha256.Sum256([]byte(fmt.Sprintf("%q/%q/%x", d.TaskCode, d.EventID, hash))))
	return DeadLetter{EventID: id, EventType: "broker.quarantined", TaskCode: "quarantine", FailureStage: "quarantine", Attempts: 1, Payload: payload, LastError: "invalid recovery identity or unrepresentable payload"}
}

func storeLetter(ctx context.Context, db *pgxpool.Pool, dead DeadLetter) error {
	for _, value := range []string{dead.EventID, dead.OperationID, dead.DeliveryID, dead.TaskCode, dead.EventType, dead.AggregateID, dead.AggregateType, dead.FailureStage} {
		if !utf8.ValidString(value) || strings.ContainsRune(value, 0) {
			return ErrInvalidEventEnvelope
		}
	}
	if dead.Attempts > 2147483647 || len(dead.EventID) > 512 || len(dead.FailureStage) > 1024 || !utf8.Valid(dead.Payload) || bytes.IndexByte(dead.Payload, 0) >= 0 {
		return ErrInvalidEventEnvelope
	}
	lastError := safeDeliveryDetail(dead.LastError)
	payload := dead.Payload
	if !json.Valid(payload) {
		if len(payload) > 4096 {
			return ErrInvalidEventEnvelope
		}
		// Keep malformed input inspectable without making the jsonb sink
		// permanently fail. It remains ineligible for administrator replay.
		payload, _ = json.Marshal(map[string]string{"invalidEnvelope": string(payload)})
	}
	op, delivery := dead.OperationID, dead.DeliveryID
	if _, e, err := UnwrapEvent(payload); err == nil {
		if e.EventID != dead.EventID || op != "" && op != e.OperationID || delivery != "" && delivery != e.DeliveryID ||
			dead.EventType != "" && dead.EventType != e.EventType ||
			dead.AggregateType != "" && dead.AggregateType != e.AggregateType ||
			dead.AggregateID != "" && dead.AggregateID != e.AggregateID {
			return ErrInvalidEventEnvelope
		}
		op, delivery = e.OperationID, e.DeliveryID
	}
	if op == "" {
		op = dead.EventID
	}
	if delivery == "" {
		delivery = dead.EventID
	}
	_, err := db.Exec(ctx, `insert into dead_letter_events(
 event_id,event_type,subject,payload,failure_stage,aggregate_type,aggregate_id,attempts,last_error,operation_id,delivery_id)
 select $1,$2,$3,$4::jsonb,$5,$6,$7,$8,$9,$10,$11
 where not exists(select 1 from nats_outbox where event_id=$1 and
 (consumed_at is not null or coalesce(operation_id,event_id)<>$10 or coalesce(nullif(delivery_id,''),event_id)<>$11))
 on conflict(event_id,failure_stage) do update set failed_at=now(),replayed_at=null,attempts=excluded.attempts,
 last_error=excluded.last_error,payload=excluded.payload,delivery_id=excluded.delivery_id
 where dead_letter_events.replayed_at is not null and dead_letter_events.delivery_id<>excluded.delivery_id
 and exists(select 1 from nats_outbox where event_id=$1 and delivery_id=$11)`,
		dead.EventID, dead.EventType, dead.TaskCode, string(payload), dead.FailureStage,
		dead.AggregateType, dead.AggregateID, dead.Attempts, lastError, op, delivery)
	return err
}

func (dispatcher *OutboxDispatcher) Start(ctx context.Context) <-chan struct{} {
	done := make(chan struct{})
	if dispatcher == nil || dispatcher.db == nil {
		close(done)
		return done
	}
	lifecycle.Go(ctx, func() {
		defer close(done)
		var work sync.WaitGroup
		defer work.Wait()
		launch := func(deliver func() error) {
			work.Go(func() {
				if err := lifecycle.Protect(deliver); err != nil && ctx.Err() == nil {
					slog.Error("local outbox delivery failed", "module", "outbox", "error_code", deliveryFailure(err))
				}
			})
		}
		ticker := time.NewTimer(jitteredRetryDelay(time.Second))
		defer ticker.Stop()
		for {
			select {
			case <-lifecycle.Stopping(ctx):
				return
			case <-ticker.C:
				ticker.Reset(jitteredRetryDelay(time.Second))
				if !lifecycle.CanClaim(ctx) {
					continue
				}
				if err := dispatcher.reconcileExpired(ctx); err != nil && ctx.Err() == nil {
					slog.Error("outbox reconciliation failed", "error_code", deliveryFailure(err))
				}
				if _, err := dispatcher.dispatchAvailable(ctx, 64, launch); err != nil && ctx.Err() == nil {
					slog.Error("outbox dispatch failed", "module", "outbox", "error_code", deliveryFailure(err))
				}
			}
		}
	})
	return done
}

func (dispatcher *OutboxDispatcher) Metrics() OutboxMetrics {
	if dispatcher == nil {
		return OutboxMetrics{}
	}
	return OutboxMetrics{Published: dispatcher.published.Load(), Failed: dispatcher.failed.Load(), Retried: dispatcher.retried.Load(), Dead: dispatcher.dead.Load()}
}

func (dispatcher *OutboxDispatcher) DispatchBatch(ctx context.Context, limit int) (int, error) {
	var local errgroup.Group
	count, err := dispatcher.dispatchAvailable(ctx, limit, local.Go)
	return count, errors.Join(err, local.Wait())
}

// Claim only work that can start now. A long local task keeps its own slot
// between polling ticks; other task types can still be delivered.
func (dispatcher *OutboxDispatcher) dispatchAvailable(ctx context.Context, limit int, launch func(func() error)) (int, error) {
	if dispatcher == nil || dispatcher.db == nil || dispatcher.queue == nil {
		return 0, ErrUnavailable
	}
	if dispatcher.idErr != nil {
		return 0, dispatcher.idErr
	}
	if limit < 1 || limit > 500 {
		limit = 64
	}
	if err := dispatcher.recoverStale(ctx, limit); err != nil {
		return 0, err
	}
	for count := 0; count < limit; {
		if !lifecycle.CanClaim(ctx) {
			return count, nil
		}
		batch, local, err := dispatcher.claim(ctx, min(limit-count, 8))
		if err != nil || len(batch) == 0 {
			return count, err
		}
		count += len(batch)
		if !local {
			stop, err := dispatcher.publishWindow(ctx, batch)
			if err != nil || stop {
				return count, err
			}
			continue
		}
		record := batch[0]
		launch(func() error {
			defer func() {
				dispatcher.mu.Lock()
				defer dispatcher.mu.Unlock()
				dispatcher.active[record.TaskCode]--
				dispatcher.totalActive--
				if dispatcher.active[record.TaskCode] == 0 {
					delete(dispatcher.active, record.TaskCode)
				}
			}()
			return dispatcher.deliverLocal(ctx, record)
		})
	}
	return limit, nil
}

func (dispatcher *OutboxDispatcher) recoverStale(ctx context.Context, limit int) error {
	_, err := dispatcher.db.Exec(ctx, `update nats_outbox set
 status=case when consumed_at is null then 'failed' else 'published' end,
 published_at=case when consumed_at is not null then coalesce(published_at,consumed_at) end,
 check_after=null,locked_at=null,locked_by='',available_at=now(),updated_at=now()
		where status='publishing' and locked_at < now()-$1::interval and id in (select id from nats_outbox where status='publishing' and locked_at < now()-$1::interval
		order by locked_at,id limit $2 for update skip locked)`, dispatcher.lease.String(), limit)
	if err != nil {
		return fmt.Errorf("recover stale outbox publishing leases: %w", err)
	}
	return nil
}

func (dispatcher *OutboxDispatcher) claim(ctx context.Context, window int) ([]outboxRecord, bool, error) {
	dispatcher.mu.Lock()
	defer dispatcher.mu.Unlock()
	dispatcher.queue.mu.RLock()
	if !dispatcher.queue.canClaimLocked() || dispatcher.queue.jetStream != nil && (dispatcher.queue.conn == nil || !dispatcher.queue.conn.IsConnected()) {
		dispatcher.queue.mu.RUnlock()
		return nil, false, nil
	}
	tasks, local := dispatcher.queue.cfg.Tasks, dispatcher.queue.jetStream == nil
	maxActive := 64
	if dispatcher.queue.options.MaxConcurrent > 0 {
		maxActive = min(maxActive, dispatcher.queue.options.MaxConcurrent)
	}
	dispatcher.queue.mu.RUnlock()
	if local && dispatcher.totalActive >= maxActive {
		return nil, local, nil
	}
	excluded := make([]string, 0, len(tasks))
	for _, task := range tasks {
		if dispatcher.queue.taskBlocked(task.Code) || !task.Enabled || (local && dispatcher.active[task.Code] >= task.MaxConcurrent) {
			excluded = append(excluded, task.Code)
		}
	}
	if local {
		window = 1
	} else {
		window = min(window, maxActive)
	}
	rows, err := dispatcher.db.Query(ctx, `with candidate as (
		select id from nats_outbox where published_at is null and consumed_at is null and status in ('pending','failed') and available_at<=now()
		  and subject <> all($2::text[]) order by available_at,id limit $3 for update skip locked
	) update nats_outbox o set status='publishing',locked_at=now(),locked_by=$1,attempts=o.attempts+1,updated_at=now()
	from candidate where o.id=candidate.id
	returning o.id,o.event_id,coalesce(o.operation_id,o.event_id),coalesce(nullif(o.delivery_id,''),o.event_id),o.event_type,o.schema_version,o.occurred_at,o.aggregate_type,o.aggregate_id,o.trace_id,
	          o.payload,o.subject,o.attempts-1,o.max_attempts`, dispatcher.workerID, excluded, window)
	if err != nil {
		return nil, local, err
	}
	batch, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (outboxRecord, error) {
		var record outboxRecord
		err := row.Scan(&record.ID, &record.Event.EventID, &record.Event.OperationID, &record.Event.DeliveryID, &record.Event.EventType, &record.Event.SchemaVersion, &record.Event.OccurredAt,
			&record.Event.AggregateType, &record.Event.AggregateID, &record.Event.TraceID, &record.Event.Payload, &record.TaskCode,
			&record.Attempts, &record.MaxAttempts)
		return record, err
	})
	if err == nil && local && len(batch) != 0 {
		dispatcher.active[batch[0].TaskCode]++
		dispatcher.totalActive++
	}
	return batch, local, err
}

// Renew ownership until the *whole* PubAck window is ready to settle.
func (d *OutboxDispatcher) publishWindow(ctx context.Context, batch []outboxRecord) (bool, error) {
	work, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var leases, pubs sync.WaitGroup
	results := make([]settlement, len(batch))
	var stop atomic.Bool
	for i, r := range batch {
		leases.Go(func() { d.renewLease(work, cancel, r) })
		pubs.Go(func() {
			raw, err := json.Marshal(r.Event)
			if !lifecycle.CanClaim(work) || stop.Load() {
				err = errDeliveryModeChanged
			} else if err == nil {
				err = d.queue.PublishEvent(work, r.TaskCode, r.Event.EventID, raw)
			}
			if errors.Is(err, ErrUnavailable) || errors.Is(err, errPublishUnconfirmed) || streamCapacityExceeded(err) {
				stop.Store(true)
			}
			results[i] = classify(r, err, false)
		})
	}
	pubs.Wait()
	cancel(nil)
	leases.Wait()
	// A canceled publication may already be stored. Never issue a new
	// delivery ID or assume a missing PubAck is a definite rejection.
	settleCtx, done := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer done()
	err := d.settle(settleCtx, results)
	if cause := context.Cause(work); !errors.Is(cause, context.Canceled) {
		err = errors.Join(err, cause)
	}
	return stop.Load(), errors.Join(err, ctx.Err())
}

func (d *OutboxDispatcher) deliverLocal(ctx context.Context, r outboxRecord) error {
	work, cancel := context.WithCancelCause(ctx)
	var lease sync.WaitGroup
	lease.Go(func() { d.renewLease(work, cancel, r) })
	raw, err := json.Marshal(r.Event)
	if err == nil {
		err = d.queue.HandleLocally(work, r.TaskCode, r.Event.EventID, raw)
	}
	cancel(nil)
	lease.Wait()
	if cause := context.Cause(work); !errors.Is(cause, context.Canceled) {
		return cause
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		r.localConsumer = !errors.Is(err, ErrUnavailable)
		return d.fail(ctx, r, err)
	}
	return d.settle(ctx, []settlement{classify(r, nil, true)})
}

func (dispatcher *OutboxDispatcher) renewLease(ctx context.Context, cancel context.CancelCauseFunc, record outboxRecord) {
	interval := dispatcher.lease / 3
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			update, stop := context.WithTimeout(ctx, interval)
			tag, err := dispatcher.db.Exec(update, `update nats_outbox set locked_at=now(),updated_at=now()
				where id=$1 and status='publishing' and locked_by=$2 and attempts=$3`, record.ID, dispatcher.workerID, record.Attempts+1)
			stop()
			if err != nil {
				cancel(fmt.Errorf("renew publishing lease for row %d: %w", record.ID, err))
				return
			}
			if tag.RowsAffected() != 1 {
				cancel(fmt.Errorf("outbox row %d lost publishing ownership during delivery", record.ID))
				return
			}
		}
	}
}

func (dispatcher *OutboxDispatcher) fail(ctx context.Context, record outboxRecord, cause error) error {
	return dispatcher.settle(ctx, []settlement{classify(record, cause, true)})
}

type settlement struct {
	record        outboxRecord
	state, detail string
	delay         time.Duration
	refund, local bool
}

func classify(r outboxRecord, err error, local bool) settlement {
	x := settlement{record: r, state: "published", local: local}
	switch {
	case err == nil:
	case errors.Is(err, ErrTaskDisabled) || errors.Is(err, errDeliveryModeChanged):
		x.state, x.refund = "pending", true
	case !local && errors.Is(err, errPublishUnconfirmed):
		// Allow time for the original delivery's receipt to arrive. The next
		// claim checks consumed_at and reuses the same broker deduplication ID.
		x.state, x.refund, x.delay, x.detail = "failed", true, 30*time.Second, errPublishUnconfirmed.Error()
	case !local && (errors.Is(err, ErrUnavailable) || streamCapacityExceeded(err)):
		x.state, x.refund, x.delay = "failed", true, 30*time.Second
		x.detail = ErrUnavailable.Error()
		if streamCapacityExceeded(err) {
			x.detail = errStreamBackpressure.Error()
		}
	default:
		x.detail = deliveryFailure(err)
		x.state = "failed"
		x.delay = jitteredRetryDelay(time.Second * time.Duration(1<<min(r.Attempts+1, 8)))
		if r.Attempts+1 >= r.MaxAttempts {
			x.state = "dead"
		}
	}
	return x
}

// The row lock taken by UPDATE orders publication against receipt commits.
// Every outcome, including a terminal failure, gives the receipt precedence.
func (d *OutboxDispatcher) settle(ctx context.Context, items []settlement) error {
	var ids, attempts []int64
	var states, details, bodies []string
	var delays []float64
	var refunds, local []bool
	for _, x := range items {
		r := x.record
		body := ""
		if r.localConsumer && x.state == "dead" {
			raw, err := json.Marshal(r.Event)
			if err != nil {
				return err
			}
			body = string(raw)
		}
		ids = append(ids, r.ID)
		attempts = append(attempts, r.Attempts+1)
		states = append(states, x.state)
		details = append(details, x.detail)
		delays = append(delays, x.delay.Seconds())
		refunds = append(refunds, x.refund)
		local = append(local, x.local)
		bodies = append(bodies, body)
	}
	var age float64
	if d.queue != nil {
		d.queue.mu.RLock()
		age = d.queue.cfg.JetStream.MaxAge.Seconds()
		d.queue.mu.RUnlock()
	}
	var published, failed, dead, total int64
	err := d.db.QueryRow(ctx, `with outcomes as (
 select * from unnest($2::bigint[],$3::bigint[],$4::text[],$5::text[],$6::float8[],$7::boolean[],$8::boolean[],$9::text[])
 as x(id,attempt,state,detail,delay,refund,local,body)
 ), settled as (
 update nats_outbox o set
 status=case when o.consumed_at is not null then 'published' else x.state end,
 published_at=case when o.consumed_at is not null or x.state='published' then coalesce(o.published_at,now()) end,
 consumed_at=case when x.local and x.state='published' then coalesce(o.consumed_at,now()) else o.consumed_at end,
 check_after=case when o.consumed_at is null and not x.local and x.state='published' then now()+$10::float8*interval '1 second' end,
 locked_at=null,locked_by='',updated_at=now(),
 last_error=case when o.consumed_at is not null then '' else x.detail end,
 available_at=now()+x.delay*interval '1 second',
 attempts=o.attempts-case when o.consumed_at is null and x.refund then 1 else 0 end
 from outcomes x where o.id=x.id and o.locked_by=$1 and o.status='publishing' and o.attempts=x.attempt
 returning o.*,x.body
 ), quarantined as (
 insert into dead_letter_events(event_id,event_type,subject,payload,failure_stage,aggregate_type,aggregate_id,attempts,last_error,operation_id,delivery_id)
 select event_id,event_type,subject,coalesce(nullif(body,'')::jsonb,payload),
 case when body='' then 'publish' else 'consumer:'||subject end,aggregate_type,aggregate_id,attempts,last_error,coalesce(operation_id,event_id),delivery_id
 from settled where status='dead' and consumed_at is null
 on conflict(event_id,failure_stage) do update set
 delivery_id=excluded.delivery_id,payload=excluded.payload,aggregate_type=excluded.aggregate_type,aggregate_id=excluded.aggregate_id,
 attempts=excluded.attempts,last_error=excluded.last_error,failed_at=now(),replayed_at=null)
 select count(*) filter(where status='published'),count(*) filter(where status='failed'),count(*) filter(where status='dead'),count(*) from settled`,
		d.workerID, ids, attempts, states, details, delays, refunds, local, bodies, age).Scan(&published, &failed, &dead, &total)
	if err != nil {
		return fmt.Errorf("settle outbox: %w", err)
	}
	d.published.Add(uint64(published))
	d.failed.Add(uint64(failed + dead))
	d.retried.Add(uint64(failed))
	d.dead.Add(uint64(dead))
	if total != int64(len(items)) {
		return fmt.Errorf("outbox lost publishing ownership: settled %d of %d", total, len(items))
	}
	return nil
}

func deliveryFailure(err error) string {
	switch {
	case errors.Is(err, ErrInvalidEventEnvelope):
		return "invalid_envelope"
	case errors.Is(err, context.DeadlineExceeded):
		return "delivery_timeout"
	case errors.Is(err, context.Canceled):
		return "delivery_canceled"
	default:
		return "delivery_failed"
	}
}
func safeDeliveryDetail(value string) string {
	switch value {
	case "invalid_envelope", "delivery_timeout", "delivery_canceled", "maximum deliveries exceeded; missing committed receipt", "invalid recovery identity or unrepresentable payload":
		return value
	}
	return "delivery_failed"
}
