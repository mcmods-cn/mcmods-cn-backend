package queue

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"mcmods-cn-backend/internal/config"
)

func TestDrainJoinsAsyncJetStreamHandlerBeforeConnectionClose(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	cfg := reconfigureTestConfig(jetStreamIntegrationURL(t))
	cfg.JetStream.Enabled = true
	cfg.JetStream.Stream = uniqueJetStreamName("DRAIN_")
	cfg.SubjectPrefix = "drain-" + randomEventID()[:16]
	client := New(ctx, cfg)
	defer client.Close()
	started := make(chan struct{})
	release := make(chan struct{})
	if err := client.SubscribeTask("ai", func(work context.Context, raw []byte) error {
		close(started)
		select {
		case <-release:
			return nil
		case <-work.Done():
			return work.Err()
		}
	}); err != nil {
		t.Fatal(err)
	}
	observer, err := nats.Connect(cfg.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer observer.Close()
	js, err := observer.JetStream()
	if err != nil {
		t.Fatal(err)
	}
	defer js.DeleteStream(cfg.JetStream.Stream)
	publishEnvelope(t, ctx, client, "ai", "drain", "{}")
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	client.StopClaim()
	client.StopClaim()
	short, stop := context.WithTimeout(ctx, 20*time.Millisecond)
	defer stop()
	if !errors.Is(client.Drain(short), context.DeadlineExceeded) || !client.Status().Connected {
		t.Fatal("drain closed a live handler")
	}
	close(release)
	if err = client.Drain(ctx); err != nil {
		t.Fatal(err)
	}
	if client.Status().Connected || client.TaskRuns()["ai"].Finished != 1 {
		t.Fatal("connection not closed after completion")
	}
	task, _ := findTask(client.cfg.Tasks, "ai")
	info, err := js.ConsumerInfo(cfg.JetStream.Stream, cleanDurable(task.QueueGroup))
	if err != nil || info.NumAckPending != 0 || info.AckFloor.Consumer != 1 {
		t.Fatalf("missing final acknowledgement: %+v %v", info, err)
	}
}

func TestTaskBudgetAcrossCodesAndStopWhileWaiting(t *testing.T) {
	ctx, stop := context.WithTimeout(t.Context(), 3*time.Second)
	defer stop()
	q := NewWithOptions(ctx, config.NATSConfig{}, Options{MaxConcurrent: 1})
	defer q.Close()
	entered, release, done := make(chan struct{}), make(chan struct{}), make(chan error, 2)
	go func() {
		done <- q.RunTask(ctx, "ai", func(task context.Context) error {
			close(entered)
			select {
			case <-task.Done():
				return task.Err()
			case <-release:
				return nil
			}
		})
	}()
	<-entered
	go func() {
		done <- q.RunTask(ctx, "notifications", func(context.Context) error { return errors.New("cross-task cap exceeded") })
	}()
	select {
	case err := <-done:
		t.Fatalf("task ran despite full budget: %v", err)
	case <-time.After(30 * time.Millisecond):
	}
	q.StopClaim()
	if err := <-done; !errors.Is(err, ErrTaskDisabled) {
		t.Fatal(err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := q.Wait(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestDependencyPauseAndResumeDurableConsumer(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	cfg := reconfigureTestConfig(jetStreamIntegrationURL(t))
	cfg.JetStream.Enabled = true
	cfg.JetStream.Stream = uniqueJetStreamName("PAUSE_")
	cfg.SubjectPrefix = "pause-" + randomEventID()[:16]
	var ready atomic.Bool
	observer, err := nats.Connect(cfg.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer observer.Close()
	js, err := observer.JetStream()
	if err != nil {
		t.Fatal(err)
	}
	api := NewWithOptions(ctx, cfg, Options{BroadcastOnly: true})
	defer api.Close()
	if _, err = js.StreamInfo(cfg.JetStream.Stream); !errors.Is(err, nats.ErrStreamNotFound) {
		t.Fatalf("API provisioned a task stream: %v", err)
	}
	events := make(chan struct{}, 1)
	if err = api.SubscribeBroadcast("messages", func(context.Context, string, []byte) { events <- struct{}{} }); err != nil {
		t.Fatal(err)
	}
	defer js.DeleteStream(cfg.JetStream.Stream)
	q := NewWithOptions(ctx, cfg, Options{CanClaim: ready.Load})
	defer q.Close()
	delivered := make(chan string, 4)
	if err := q.SubscribeTask("ai", func(ctx context.Context, raw []byte) error {
		delivered <- string(raw)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err = q.PublishBroadcast(ctx, "messages", "change"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-events:
	case <-ctx.Done():
		t.Fatal("no realtime broadcast to API")
	}
	for _, payload := range []string{"1", "2"} {
		ready.Store(false)
		q.RecheckClaims()
		for {
			q.mu.RLock()
			paused := len(q.liveTasks) == 0 && q.subscriptionsPending
			q.mu.RUnlock()
			if paused {
				break
			}
			select {
			case <-ctx.Done():
				t.Fatal("consumer did not pause")
			case <-time.After(5 * time.Millisecond):
			}
		}
		publishEnvelope(t, ctx, q, "ai", "pause", payload)
		select {
		case <-delivered:
			t.Fatal("delivery while dependency unavailable")
		case <-time.After(50 * time.Millisecond):
		}
		ready.Store(true)
		q.RecheckClaims()
		select {
		case got := <-delivered:
			if got != payload {
				t.Fatalf("got %s, expected %s", got, payload)
			}
		case <-ctx.Done():
			t.Fatalf("no redelivery after recovery: %+v", q.Status())
		}
	}
	if err = q.Drain(ctx); err != nil {
		t.Fatal(err)
	}
	if q.TaskRuns()["ai"].Finished != 2 {
		t.Fatal(q.TaskRuns())
	}
}

func TestCancelWorkKeepsTransportUntilCleanupFinishes(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	cfg := reconfigureTestConfig(jetStreamIntegrationURL(t))
	q := New(ctx, cfg)
	defer q.Close()
	started, cleanup, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	finished := make(chan error, 1)
	go func() {
		finished <- q.RunTask(ctx, "ai", func(work context.Context) error {
			close(started)
			<-work.Done()
			close(cleanup)
			select {
			case <-release:
				return work.Err()
			case <-ctx.Done():
				return ctx.Err()
			}
		})
	}()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	q.CancelWork()
	select {
	case <-cleanup:
	case <-ctx.Done():
		t.Fatal("task cancellation timed out")
	}
	if !q.Status().Connected {
		t.Fatal("broker closed while cleanup still running")
	}
	short, stop := context.WithTimeout(ctx, 20*time.Millisecond)
	defer stop()
	if !errors.Is(q.Drain(short), context.DeadlineExceeded) {
		t.Fatal("drain returned before task cleanup")
	}
	close(release)
	if err := <-finished; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if err := q.Drain(ctx); err != nil {
		t.Fatal(err)
	}
	if q.Status().Connected {
		t.Fatal("drain did not close broker")
	}
}
