package queue

import (
	"context"
	"encoding/json"
	"errors"
	"mcmods-cn-backend/internal/config"
	"strings"
	"testing"
	"time"
)

func TestF03DerivedDurableMigrationEvenWhileFrozen(t *testing.T) {
	cfg := NormalizeConfig(config.NATSConfig{Enabled: true, JetStream: config.JetStreamConfig{Enabled: true}})
	c := &Client{cfg: cfg, options: Options{BroadcastOnly: true}, frozen: true}
	for _, change := range []func(*config.NATSConfig){
		func(n *config.NATSConfig) { n.JetStream.AckWait += time.Second },
		func(n *config.NATSConfig) { n.JetStream.MaxDeliver++ },
		func(n *config.NATSConfig) { n.Tasks[0].MaxConcurrent++ },
	} {
		n := cfg
		n.Tasks = append([]config.NATSTaskConfig{}, cfg.Tasks...)
		change(&n)
		if !errors.Is(c.CheckTopology(n), ErrMigrationRequired) {
			t.Fatal("incompatible derived consumer accepted")
		}
	}
	policies, e := streamPolicies(cfg)
	if e != nil || len(policies) != 2 {
		t.Fatal(e)
	}
	for _, s := range policies {
		if s.MaxMsgSize <= 0 || s.MaxMsgs <= 0 || s.MaxBytes <= 0 {
			t.Fatal("missing stream guard")
		}
	}
}
func TestF03LocalReadinessAndPanicIsolation(t *testing.T) {
	c := New(t.Context(), config.NATSConfig{})
	defer c.Close()
	if c.Status().DeliveryReady {
		t.Fatal("no handlers")
	}
	for _, task := range c.Status().Tasks {
		_ = c.SubscribeTask(task.Code, func(context.Context, []byte) error { return nil })
	}
	if !c.Status().LocalReady {
		t.Fatal("registered local fallback unavailable")
	}
	if e := c.RunTask(t.Context(), "ai", func(context.Context) error { panic("secret@example.org") }); e == nil || e.Error() != "worker panic" {
		t.Fatal("unsafe panic outcome")
	}
	if e := c.RunTask(t.Context(), "ai", func(context.Context) error { return nil }); e != nil {
		t.Fatal(e)
	}
	if x := classify(outboxRecord{MaxAttempts: 1}, errors.New("smtp secret@example.org"), true); x.detail != "delivery_failed" || x.state != "dead" {
		t.Fatal(x.detail)
	}
	c.FreezeDispatch(true)
	if c.Status().DeliveryReady {
		t.Fatal("frozen worker ready")
	}
}

func TestF03PoisonAdvisoryAndBroadcastLimit(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	cfg := NormalizeConfig(config.NATSConfig{Enabled: true, Realtime: true, URL: jetStreamIntegrationURL(t), SubjectPrefix: "f03-" + randomEventID(),
		JetStream: config.JetStreamConfig{Enabled: true, Stream: uniqueJetStreamName("F03_")}})
	c := New(ctx, cfg)
	defer c.Close()
	if err := c.StartupError(); err != nil {
		t.Fatal(err)
	}
	c.mu.RLock()
	js := c.jetStream
	c.mu.RUnlock()
	defer js.DeleteStream(cfg.JetStream.Stream)
	defer js.DeleteStream(cfg.JetStream.Stream + "_DLQ")
	seen := make(chan DeadLetter, 4)
	c.SetDeadLetterSink(func(ctx context.Context, d DeadLetter) error {
		select {
		case seen <- d:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	subject := strings.TrimSuffix(advisorySubject(cfg.JetStream.Stream), ">") + "fixture"
	if _, err := js.Publish(subject, []byte("bad advisory")); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(maximumDeliveries{Stream: cfg.JetStream.Stream, Consumer: cleanDurable(cfg.Tasks[0].QueueGroup), Sequence: 1000, Deliveries: 3})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := js.Publish(subject, raw); err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for len(got) < 2 {
		select {
		case d := <-seen:
			got[d.FailureStage] = true
		case <-ctx.Done():
			t.Fatal("advisory recovery stalled", got)
		}
	}
	if !got["quarantine"] || !got["consumer:"+cfg.Tasks[0].Code] {
		t.Fatal(got)
	}
	for range cap(c.broadcasts) {
		c.broadcasts <- struct{}{}
	}
	if !errors.Is(c.PublishBroadcast(ctx, "news", "busy"), ErrUnavailable) || c.Status().BroadcastRejected != 1 {
		t.Fatal("broadcast saturation ignored")
	}
	for range cap(c.broadcasts) {
		<-c.broadcasts
	}
	stopped, stop := context.WithCancel(ctx)
	stop()
	if !errors.Is(c.PublishBroadcast(stopped, "news", "late"), context.Canceled) {
		t.Fatal("canceled dispatch")
	}
	if err := c.PublishBroadcast(ctx, "news", "healthy"); err != nil {
		t.Fatal(err)
	}
}
