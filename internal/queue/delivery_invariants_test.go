package queue

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats.go"

	"mcmods-cn-backend/internal/config"
)

func TestReceiptWinsStaleRecoveryAndFailedWindow(t *testing.T) {
	db := openOutboxStateTestDB(t)
	ctx := t.Context()
	c := New(ctx, config.NATSConfig{})
	defer c.Close()
	d := NewOutboxDispatcher(db, c)
	_, err := db.Exec(ctx, `insert into nats_outbox(id,event_id,event_type,subject,aggregate_type,aggregate_id,payload,status,locked_by,locked_at,attempts,consumed_at,check_after)
 select n,n::text,'test','ai','test','1','{}','publishing',$1,case when n=1 then now()-interval '2 hours' else now() end,1,case when n<4 then now() end,now() from generate_series(1,5)n`, d.workerID)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := d.DispatchBatch(ctx, 8); err != nil || n != 0 {
		t.Fatal(n, err)
	}
	items := []settlement{
		classify(outboxRecord{ID: 2, MaxAttempts: 1}, errors.New("terminal"), false),
		classify(outboxRecord{ID: 3, MaxAttempts: 5}, errors.New("retry"), false),
		classify(outboxRecord{ID: 4, MaxAttempts: 1}, ErrUnavailable, false),
		classify(outboxRecord{ID: 5, MaxAttempts: 1}, errPublishUnconfirmed, false),
	}
	if err = d.settle(ctx, items); err != nil {
		t.Fatal(err)
	}
	var ok bool
	if err = db.QueryRow(ctx, `select count(*) filter(where status='published' and published_at is not null and check_after is null and locked_at is null)=3 and count(*) filter(where status='failed' and attempts=0)=2 and count(*) filter(where id=5 and last_error=$1)=1 and not exists(select 1 from dead_letter_events) from nats_outbox`, errPublishUnconfirmed.Error()).Scan(&ok); err != nil || !ok {
		t.Fatal(ok, err)
	}
}

func TestBadRecoveryIsDurableAndDoesNotBlockNextLetter(t *testing.T) {
	db := openOutboxStateTestDB(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cfg := NormalizeConfig(config.NATSConfig{Enabled: true, URL: jetStreamIntegrationURL(t), SubjectPrefix: "bad-" + randomEventID(), JetStream: config.JetStreamConfig{Enabled: true, Stream: uniqueJetStreamName("BAD_")}})
	c := New(ctx, cfg)
	defer c.Close()
	sink := NewPostgresDeadLetterSink(db)
	done := make(chan struct{}, 1)
	c.SetDeadLetterSink(func(ctx context.Context, d DeadLetter) error {
		err := sink(ctx, d)
		if err == nil && d.EventID == "ok" {
			done <- struct{}{}
		}
		return err
	})
	for id, raw := range map[string][]byte{"wrong": deliveryTestEnvelope(t), "nul": {0}, "json": []byte(`{"bad":"\u0000"}`)} {
		if err := c.publishDeadLetter(c.jetStream, cfg, DeadLetter{TaskCode: "ai", EventID: id, Attempts: 1, Payload: raw}); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.publishDeadLetter(c.jetStream, cfg, DeadLetter{TaskCode: "ai", EventID: "ok", Attempts: 1, Payload: []byte("{}")}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	var n int
	if err := db.QueryRow(ctx, `select count(*) from dead_letter_events where failure_stage='quarantine' and length(payload->>'sha256')=64 and payload?'base64'`).Scan(&n); err != nil || n != 3 {
		t.Fatal(n, err)
	}
}

func TestRejectAckAndConsumerDrift(t *testing.T) {
	for _, name := range []string{"MAIN", "MAIN_DLQ"} {
		want := nats.StreamConfig{Name: name, MaxMsgs: -1, MaxMsgSize: -1}
		info := &nats.StreamInfo{Config: nats.StreamConfig{Name: name, MaxMsgs: -1, MaxMsgsPerSubject: -1, MaxMsgSize: -1}}
		if err := validateStream(info, want); err != nil {
			t.Fatal(err)
		}
		info.Config.NoAck = true
		if err := validateStream(info, want); !errors.Is(err, ErrStreamDrift) {
			t.Fatal(err)
		}
	}
	for name, policy := range map[string]nats.ConsumerConfig{"headersOnly": {HeadersOnly: true}, "deliverPolicy": {DeliverPolicy: nats.DeliverNewPolicy}, "flowControl": {FlowControl: true}} {
		policy.DeliverSubject = "inbox"
		if err := validateConsumer(policy, nats.ConsumerConfig{}); err == nil || !strings.Contains(err.Error(), name) {
			t.Fatal(err)
		}
	}
}

func TestByteWaitHeartbeatsAndHotHandlers(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	cfg := NormalizeConfig(config.NATSConfig{Enabled: true, Realtime: true, URL: jetStreamIntegrationURL(t), SubjectPrefix: "budget-" + randomEventID(), JetStream: config.JetStreamConfig{Enabled: true, Stream: uniqueJetStreamName("BUDGET_"), AckWait: 200 * time.Millisecond, MaxDeliver: 3}, Tasks: []config.NATSTaskConfig{{Code: "test", Enabled: true, Subject: "work", QueueGroup: "workers", MaxConcurrent: 2, TimeoutSeconds: 5}}})
	var blocked atomic.Bool
	c := NewWithOptions(ctx, cfg, Options{pendingBytes: 1 << 20, FileBlocked: blocked.Load})
	defer c.Close()
	release := make(chan struct{})
	unlock := sync.OnceFunc(func() { close(release) })
	defer unlock()
	started := make(chan bool, 4)
	if err := c.SubscribeTask("test", func(context.Context, []byte) error { started <- false; <-release; return nil }); err != nil {
		t.Fatal(err)
	}
	publishEnvelope(t, ctx, c, "test", "one", "{}")
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if err := c.SubscribeTask("test", func(context.Context, []byte) error { started <- true; return nil }); err != nil {
		t.Fatal(err)
	}
	broadcast := make(chan bool, 4)
	for _, hot := range []bool{false, true} {
		if err := c.SubscribeBroadcast("update", func(context.Context, string, []byte) { broadcast <- hot }); err != nil {
			t.Fatal(err)
		}
	}
	checkBroadcast := func() {
		t.Helper()
		if err := c.PublishBroadcast(ctx, "update", "live"); err != nil {
			t.Fatal(err)
		}
		select {
		case hot := <-broadcast:
			if !hot {
				t.Fatal("stale broadcast callback")
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	checkBroadcast()
	// Saturate the shared process budget independently of message framing.
	// The first message holds a small envelope. Charge the remaining headroom.
	var reserved int64
	for _, unit := range []int64{1 << 16, 1 << 10, 1} {
		for c.admission.TryAcquire(unit) {
			reserved += unit
		}
	}
	publishEnvelope(t, ctx, c, "test", "two", "{}")
	select {
	case <-started:
		t.Fatal("budget exceeded")
	case <-time.After(80 * time.Millisecond):
	}
	info, err := c.jetStream.ConsumerInfo(cfg.JetStream.Stream, "workers")
	if err != nil || info.Delivered.Consumer != 2 || info.NumAckPending != 2 {
		t.Fatal(info, err)
	}
	// Keep the bytes occupied through the acquisition deadline. The second
	// message must be given back, even though the first callback is blocked.
	for info.Delivered.Consumer < 3 {
		select {
		case <-ctx.Done():
			t.Fatal("byte waiter was never returned")
		case <-time.After(10 * time.Millisecond):
		}
		info, err = c.jetStream.ConsumerInfo(cfg.JetStream.Stream, "workers")
		if err != nil {
			t.Fatal(err)
		}
	}
	if info.Delivered.Consumer != 3 || info.NumAckPending != 2 {
		t.Fatal(info)
	}
	c.admission.Release(reserved)
	unlock()
	select {
	case hot := <-started:
		if !hot {
			t.Fatal("old callback")
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if err = c.ReconfigureWithPersistence(cfg, func(config.NATSConfig) error { blocked.Store(true); return nil }); err != nil {
		t.Fatal(err)
	}
	if err = c.recoverRuntime(); err != nil {
		t.Fatal(err)
	}
	c.reconfigureMu.Lock()
	bound := c.filesBlocked
	c.reconfigureMu.Unlock()
	if !bound {
		t.Fatal("stale gate")
	}
	checkBroadcast()
	publishEnvelope(t, ctx, c, "test", "three", "{}")
	select {
	case hot := <-started:
		if !hot {
			t.Fatal("old callback after reload")
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}
