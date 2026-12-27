package queue

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/nats-io/nats.go"

	"mcmods-cn-backend/internal/config"
)

func TestOperationReceiptFencesStaleDeliveryAndCommitsAfterEffectIntegration(t *testing.T) {
	db := openOutboxStateTestDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	c := New(ctx, config.NATSConfig{})
	defer c.Close()
	c.SetReceiptStore(db)
	tx, err := db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	id, err := EnqueueTx(ctx, tx, "ai", "ai.request", "task", "42", "trace", map[string]int{"job": 42})
	if err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	var e EventEnvelope
	if err = db.QueryRow(ctx, `update nats_outbox set status='published',published_at=now(),check_after=now()-interval '1 minute' where event_id=$1
 returning operation_id,event_id,delivery_id,event_type,aggregate_type,aggregate_id,schema_version,occurred_at,trace_id,payload`, id).Scan(&e.OperationID, &e.EventID, &e.DeliveryID, &e.EventType, &e.AggregateType, &e.AggregateID, &e.SchemaVersion, &e.OccurredAt, &e.TraceID, &e.Payload); err != nil {
		t.Fatal(err)
	}
	if e.OperationID == "" || e.DeliveryID == "" || e.OperationID == e.EventID || e.DeliveryID == e.EventID || e.OperationID == e.DeliveryID {
		t.Fatal("outbox identities not independently assigned")
	}
	calls := 0
	fail := errors.New("rollback before commit")
	handler := func(ctx context.Context, _ []byte) error {
		calls++
		if OperationIDFromContext(ctx) != e.OperationID || EventIDFromContext(ctx) != e.EventID {
			t.Fatal("lost envelope identity")
		}
		if calls == 1 {
			return fail
		}
		_, err := db.Exec(ctx, `insert into processed_events(consumer,event_id,event_type) values('ai',$1,'done')`, e.OperationID)
		return err
	}
	run := func(item EventEnvelope) error {
		return c.handleOperation(eventContext(ctx, &item), "ai", &item, item.Payload, handler)
	}
	for _, change := range []func(*EventEnvelope){
		func(v *EventEnvelope) { v.EventID = "missing" }, func(v *EventEnvelope) { v.TraceID = "other" }, func(v *EventEnvelope) { v.Payload = []byte("{}") }, func(v *EventEnvelope) { v.OperationID = "other" },
	} {
		item := e
		change(&item)
		if !errors.Is(run(item), ErrInvalidEventEnvelope) {
			t.Fatal("unverified delivery accepted")
		}
	}
	old := e
	old.DeliveryID = "retired"
	if err := run(old); err != nil || calls != 0 {
		t.Fatalf("stale delivery: %v calls=%d", err, calls)
	}
	if !errors.Is(run(e), fail) {
		t.Fatal("uncommitted work acknowledged")
	}
	if err = NewOutboxDispatcher(db, c).reconcileExpired(ctx); err != nil {
		t.Fatal(err)
	}
	var held bool
	if err = db.QueryRow(ctx, `select consumed_at is null and check_after is null and exists(select 1 from dead_letter_events d where d.operation_id=o.operation_id and d.event_id=o.event_id and d.delivery_id=o.delivery_id and d.failure_stage='consumer:ai') from nats_outbox o where event_id=$1`, id).Scan(&held); err != nil || !held {
		t.Fatalf("missing expiry evidence: %v %v", held, err)
	}
	for range 2 {
		if err := run(e); err != nil {
			t.Fatal(err)
		}
	}
	var done bool
	if err = db.QueryRow(ctx, `select consumed_at is not null and check_after is null and exists(select 1 from processed_events p where p.event_id=o.operation_id and p.processed_at<=o.consumed_at) from nats_outbox o where event_id=$1`, id).Scan(&done); err != nil || !done || calls != 2 {
		t.Fatalf("effect/receipt order: %v %v calls=%d", done, err, calls)
	}
	if _, err = db.Exec(ctx, `with archived as(insert into outbox_archive(event_id,payload,trace_id) select event_id,payload,trace_id from nats_outbox where event_id=$1 returning event_id)
 update nats_outbox set payload='null',trace_id='' where event_id in(table archived)`, id); err != nil {
		t.Fatal(err)
	}
	if err = run(e); err != nil || calls != 2 {
		t.Fatal("archive replayed", err, calls)
	}
	forged := e
	forged.TraceID = "forged"
	if !errors.Is(run(forged), ErrInvalidEventEnvelope) {
		t.Fatal("archive bypassed envelope validation")
	}
}

func TestStreamCapacityThresholdsAndReadOnlyAPISample(t *testing.T) {
	for n, want := range map[uint64]string{79: "ok", 80: "warning", 94: "warning", 95: "critical", 100: "full"} {
		info := &nats.StreamInfo{Config: nats.StreamConfig{MaxBytes: 100}, State: nats.StreamState{Bytes: n}}
		if got := streamSample(info).CapacityState; got != want {
			t.Fatalf("at %d%% got %s", n, got)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cfg := config.NATSConfig{Enabled: true, URL: jetStreamIntegrationURL(t), SubjectPrefix: "usage-" + randomEventID(), JetStream: config.JetStreamConfig{Enabled: true, Stream: uniqueJetStreamName("USAGE_"), MaxBytes: 1 << 20, MaxDeliver: 3, MaxAge: time.Hour, DeadLetterMaxBytes: 2 << 20, DeadLetterMaxAge: 2 * time.Hour}}
	worker := New(ctx, cfg)
	defer worker.Close()
	if err := worker.StartupError(); err != nil {
		t.Fatal(err)
	}
	defer worker.jetStream.DeleteStream(cfg.JetStream.Stream)
	defer worker.jetStream.DeleteStream(cfg.JetStream.Stream + "_DLQ")
	api := NewWithOptions(ctx, cfg, Options{BroadcastOnly: true})
	defer api.Close()
	got := api.StreamUsage(ctx)
	if got == nil || got.DeadLetter == nil || got.Replicas != 1 || got.MaxBytes != 1<<20 || got.MaxAgeSeconds != 3600 || got.DeadLetter.Name != cfg.JetStream.Stream+"_DLQ" || got.DeadLetter.MaxBytes != 2<<20 || got.DeadLetter.MaxAgeSeconds != 7200 || !api.Status().DispatchPaused {
		t.Fatalf("read-only stream sample: %+v", got)
	}
	bad := cfg
	bad.JetStream.DeadLetterMaxAge += time.Hour
	if err := api.Reconfigure(bad); !errors.Is(err, ErrStreamDrift) {
		t.Fatalf("DLQ drift accepted: %v", err)
	}
	if got = api.StreamUsage(ctx); got == nil || got.DeadLetter == nil || got.DeadLetter.MaxAgeSeconds != 7200 {
		t.Fatal("DLQ changed during preflight")
	}
}
