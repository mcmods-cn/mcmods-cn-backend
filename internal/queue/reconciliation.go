package queue

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/jackc/pgx/v5/pgconn"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats.go"

	"mcmods-cn-backend/internal/config"
)

func (c *Client) SetReceiptStore(db *pgxpool.Pool) { c.mu.Lock(); c.receipts = db; c.mu.Unlock() }

// The handler owns the transaction that claims its business key. This second
// receipt closes the publication ledger only after that transaction committed.
// A crash in between is safe through the handler's transactional claim/fence.
func (c *Client) handleOperation(ctx context.Context, task string, e *EventEnvelope, body []byte, fn taskHandler) error {
	c.mu.RLock()
	db := c.receipts
	c.mu.RUnlock()
	if db == nil {
		return fn(ctx, body)
	}
	var current, handled, consistent bool
	err := db.QueryRow(ctx, `select coalesce(nullif(delivery_id,''),event_id)=$4, consumed_at is not null,
		subject=$2 and operation_id=$3 and event_type=$5 and (case when a.payload_digest is not null then a.payload_digest=sha256(convert_to(jsonb_build_array($6::jsonb,$10::text)::text,'UTF8'))
 else coalesce(a.payload,o.payload)=$6::jsonb and coalesce(a.trace_id,o.trace_id)=$10 end) and aggregate_type=$7 and aggregate_id=$8
		and schema_version=$9 and occurred_at=$11
		from nats_outbox o left join outbox_archive a using(event_id) where event_id=$1`, e.EventID, task, e.OperationID, e.DeliveryID, e.EventType, string(body),
		e.AggregateType, e.AggregateID, e.SchemaVersion, e.TraceID, e.OccurredAt).Scan(&current, &handled, &consistent)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && !consistent {
		return ErrInvalidEventEnvelope
	}
	if err != nil || handled || !current {
		return err
	}
	if err = fn(ctx, body); err != nil {
		return err
	}
	_, err = db.Exec(ctx, `update nats_outbox set consumed_at=now(),check_after=null,
 status=case when status='publishing' then status else 'published' end,
 published_at=case when status<>'publishing' then coalesce(published_at,now()) else published_at end
 where event_id=$1 and subject=$2 and operation_id=$3 and consumed_at is null
 and coalesce(nullif(delivery_id,''),event_id)=$4`, e.EventID, task, e.OperationID, e.DeliveryID)
	return err
}

// MaxAge can expire both an original and its advisory during a long outage.
// Check the published intent independently and retain an inspectable envelope.
// Never rerun a provider operation automatically from this path.
func (d *OutboxDispatcher) reconcileExpired(parent context.Context) error {
	ctx, cancel := context.WithTimeout(parent, 3*time.Second)
	defer cancel()
	_, err := d.db.Exec(ctx, `with expired as (
 select id from nats_outbox where status='published' and consumed_at is null and check_after<now()
 order by check_after,id limit 32 for update skip locked
 ),due as (update nats_outbox o set check_after=null from expired where o.id=expired.id returning o.*)
 insert into dead_letter_events(event_id,operation_id,delivery_id,event_type,subject,payload,failure_stage,aggregate_type,aggregate_id,attempts,last_error)
 select event_id,operation_id,delivery_id,event_type,subject,
 jsonb_build_object('event_id',event_id,'operation_id',operation_id,'delivery_id',delivery_id,'event_type',event_type,
 'schema_version',schema_version,'occurred_at',occurred_at,'aggregate_type',aggregate_type,'aggregate_id',aggregate_id,'trace_id',trace_id,'payload',payload),
 'consumer:'||subject,aggregate_type,aggregate_id,attempts,'broker retention elapsed without a committed receipt; reconcile before replay'
 from due on conflict(event_id,failure_stage) do update set replayed_at=null,failed_at=now(),last_error=excluded.last_error,
 delivery_id=excluded.delivery_id,payload=excluded.payload where dead_letter_events.replayed_at is not null and dead_letter_events.delivery_id<>excluded.delivery_id`)
	return err
}

func (c *Client) persistExhausted(letter DeadLetter) error {
	c.mu.RLock()
	sink := c.deadLetterSink
	c.mu.RUnlock()
	if sink == nil {
		return ErrUnavailable
	}
	ctx, cancel := context.WithTimeout(c.workCtx, 3*time.Second)
	defer cancel()
	return sink(WithOperationID(WithEventID(ctx, letter.EventID), letter.OperationID), letter)
}

type maximumDeliveries struct {
	Stream     string `json:"stream"`
	Consumer   string `json:"consumer"`
	Sequence   uint64 `json:"stream_seq"`
	Deliveries int    `json:"deliveries"`
}

func (c *Client) subscribeAdvisories(js nats.JetStreamContext, cfg config.NATSConfig, generation uint64, gate *activationGate) error {
	stream := cfg.JetStream.Stream
	group := cleanDurable(cfg.SubjectPrefix + "-max-deliveries")
	return c.bindPush(js, stream+"_DLQ", nats.ConsumerConfig{
		Durable: group, DeliverGroup: group, FilterSubject: advisorySubject(stream), MaxAckPending: 8, AckWait: 15 * time.Second, MaxDeliver: -1, AckPolicy: nats.AckExplicitPolicy,
	}, func(msg *nats.Msg) {
		if !gate.wait() {
			return
		}
		finish := c.beginDelivery(generation)
		if finish == nil {
			return
		}
		defer finish()
		var a maximumDeliveries
		if json.Unmarshal(msg.Data, &a) != nil || a.Stream != stream || a.Sequence == 0 || a.Consumer == "" {
			c.setGenerationError(generation, errors.New("invalid max delivery advisory"))
			c.recoveryFailure(msg, ErrInvalidEventEnvelope)
			return
		}
		if err := c.restoreExhausted(js, cfg, a); err != nil {
			c.setGenerationError(generation, err)
			c.recoveryFailure(msg, err)
			return
		}
		ctx, cancel := context.WithTimeout(c.workCtx, 3*time.Second)
		defer cancel()
		if err := msg.AckSync(nats.Context(ctx)); err != nil {
			c.setGenerationError(generation, err)
		}
	}, gate)
}

func (c *Client) restoreExhausted(js nats.JetStreamContext, cfg config.NATSConfig, a maximumDeliveries) error {
	raw, err := js.GetMsg(a.Stream, a.Sequence)
	if err != nil && !errors.Is(err, nats.ErrMsgNotFound) {
		return err
	}
	for _, task := range cfg.Tasks {
		if cleanDurable(task.QueueGroup) != a.Consumer {
			continue
		}
		l := DeadLetter{EventID: fmt.Sprintf("%s:%d", a.Stream, a.Sequence), EventType: "broker.unresolved", TaskCode: task.Code, FailureStage: "consumer:" + task.Code, Attempts: max(1, a.Deliveries), LastError: "maximum deliveries exceeded; missing committed receipt"}
		if raw == nil {
			l.Payload, _ = json.Marshal(a)
		} else {
			if raw.Subject != fullSubject(cfg.SubjectPrefix, task.Subject) {
				return ErrInvalidEventEnvelope
			}
			l.Payload = raw.Data
			if _, e, err := UnwrapEvent(raw.Data); err == nil {
				l.EventID, l.OperationID, l.DeliveryID = e.EventID, e.OperationID, e.DeliveryID
				l.EventType, l.AggregateType, l.AggregateID = e.EventType, e.AggregateType, e.AggregateID
				// A worker can die after the DLQ publish but before the source
				// TERM reaches JetStream. Use the same per-delivery message ID
				// so the advisory cannot race the recovery consumer with a
				// second, less informative database write. A publish failure
				// leaves the advisory unacknowledged for another attempt.
				if err := c.publishDeadLetter(js, cfg, l); err != nil {
					return c.persistExhausted(l)
				}
				return nil
			}
		}
		return c.persistExhausted(l)
	}
	return fmt.Errorf("%w: unknown advisory consumer", ErrStreamDrift)
}

func (c *Client) recoveryFailure(msg *nats.Msg, cause error) {
	meta, err := msg.Metadata()
	if err != nil {
		return
	}
	var pg *pgconn.PgError
	permanent := errors.Is(cause, ErrInvalidEventEnvelope) || errors.Is(cause, ErrStreamDrift) ||
		errors.As(cause, &pg) && (strings.HasPrefix(pg.Code, "22") || strings.HasPrefix(pg.Code, "23") || strings.HasPrefix(pg.Code, "54"))
	c.mu.RLock()
	db := c.receipts
	c.mu.RUnlock()
	if permanent || meta.NumDelivered >= 6 {
		if db == nil && permanent {
			// Custom sinks must confirm a non-replayable capture as well.
			letter := quarantineLetter(DeadLetter{TaskCode: "recovery", EventID: fmt.Sprintf("%s:%d", meta.Stream, meta.Sequence.Stream), Payload: msg.Data})
			if err := c.persistExhausted(letter); err == nil {
				_ = msg.Term()
				return
			}
		}
		if db != nil {
			ctx, cancel := context.WithTimeout(c.workCtx, 3*time.Second)
			defer cancel()
			hash := sha256.Sum256(msg.Data)
			reason := "repeated_sink_failure"
			if permanent {
				reason = "invalid_recovery_record"
			}
			_, err = db.Exec(ctx, `insert into queue_recovery_exceptions(stream,seq,reason,payload_sha256,attempts)
 values($1,$2,$3,$4,$5) on conflict(stream,seq) do nothing`, meta.Stream, meta.Sequence.Stream, reason, hash[:], meta.NumDelivered)
			if err == nil {
				_ = msg.Term()
				return
			}
		}
	}
	_ = msg.NakWithDelay(jitteredRetryDelay(time.Second << min(meta.NumDelivered-1, 5)))
}
