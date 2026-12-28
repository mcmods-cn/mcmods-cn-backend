package queue

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"mcmods-cn-backend/internal/config"
	"mcmods-cn-backend/internal/lifecycle"
	"slices"
	"sync"
	"time"

	"github.com/nats-io/nats.go"
)

// Options are process policy. A settings reload cannot turn an API instance
// into a consumer or override the process-wide task budget.
type Options struct {
	pendingBytes int64 // optional tighter push budget

	FileBlocked   func() bool
	BroadcastOnly bool
	MaxConcurrent int
	CanClaim      func() bool
}

func (c *Client) canClaimLocked() bool {
	return !c.frozen && !c.closed && !c.stopping && !c.options.BroadcastOnly &&
		(c.options.CanClaim == nil || c.options.CanClaim())
}

// Count the entire delivery including its heartbeat, final ACK or dead letter.
// A generation retired during a reload must also finish using its old socket.
func (c *Client) beginDelivery(generation uint64) func() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.canClaimLocked() || generation != c.generation {
		return nil
	}
	group := c.deliveries
	group.Add(1)
	return group.Done
}

func (c *Client) StopClaim() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stopping {
		return
	}
	c.stopping = true
	close(c.stopClaim)
	c.notifyCapacityLocked()
	// Lock ordering mirrors reconfiguration. Do not hold mu while waiting
	// for a candidate connection or a persistence callback.
	go func() {
		<-c.recoveryDone
		c.reconfigureMu.Lock()
		current := c.deliveries
		stopPush(c.push)
		c.reconfigureMu.Unlock()
		current.Wait()
		c.retired.Wait()
		c.running.Wait()
		close(c.settled)
	}()
}

// CancelWork is the escalation after the soft drain deadline. Leave the
// transport open while canceled handlers release leases and deliveries settle.
func (c *Client) CancelWork() {
	if c != nil {
		c.StopClaim()
		c.cancelWork()
	}
}

func (c *Client) Wait(ctx context.Context) error {
	if c == nil {
		return nil
	}
	select {
	case <-c.settled:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Drain waits for local executors and asynchronously dispatched messages
// before asking nats.go to drain subscriptions and flush its outbound buffer.
func (c *Client) Drain(ctx context.Context) error {
	if c == nil {
		return nil
	}
	c.StopClaim()
	if err := c.Wait(ctx); err != nil {
		return err
	}
	c.mu.RLock()
	conn := c.conn
	c.mu.RUnlock()
	if conn == nil {
		return nil
	}
	return drainConnection(ctx, conn)
}

func drainConnection(ctx context.Context, conn *nats.Conn) error {
	if conn.IsClosed() {
		return nil
	}
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
	}
	if err := conn.FlushWithContext(ctx); err != nil {
		return err
	}
	closed := conn.StatusChanged(nats.CLOSED)
	if err := conn.Drain(); err != nil && !errors.Is(err, nats.ErrConnectionClosed) {
		return err
	}
	if conn.IsClosed() {
		return nil
	}
	select {
	case <-closed:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *Client) retire(conn *nats.Conn, deliveries *sync.WaitGroup) {
	c.retired.Go(func() {
		deliveries.Wait()
		if err := drainConnection(c.ctx, conn); err != nil {
			slog.Warn("retired queue connection could not drain", "error", err)
			conn.Close()
		}
	})
}

// Binding to a separately provisioned durable keeps subscription.Drain from
// deleting the shared consumer (and its ACK floor) when its creator exits.
func (c *Client) bindPush(js nats.JetStreamContext, stream string, policy nats.ConsumerConfig, handle nats.MsgHandler, gate *activationGate) error {
	info, err := js.ConsumerInfo(stream, policy.Durable)
	if errors.Is(err, nats.ErrConsumerNotFound) {
		policy.DeliverSubject = nats.NewInbox()
		info, err = js.AddConsumer(stream, &policy)
		if err != nil {
			// A peer may have created it concurrently. Only bind a compatible durable.
			var checkErr error
			info, checkErr = js.ConsumerInfo(stream, policy.Durable)
			if checkErr != nil {
				return errors.Join(err, checkErr)
			}
		}
	} else if err != nil {
		return err
	}
	if err := validateConsumer(info.Config, policy); err != nil {
		return err
	}
	sub, err := js.QueueSubscribe(policy.FilterSubject, policy.DeliverGroup, func(m *nats.Msg) { _ = lifecycle.Protect(func() error { handle(m); return nil }) }, nats.Bind(stream, policy.Durable), nats.ManualAck(), nats.AckExplicit())
	if err != nil {
		return err
	}
	// nats.go counts the active callback as pending until it returns.
	// AckSync can release the next delivery before then, including when
	// the durable has MaxAckPending=1. Keep one slot for that handoff.
	if err = sub.SetPendingLimits(min(policy.MaxAckPending+1, 16), 2<<20); err != nil {
		_ = sub.Unsubscribe()
		return err
	}
	if gate != nil {
		gate.push = append(gate.push, sub)
	} else {
		c.push = append(c.push, sub)
	}
	return nil
}

func stopPush(subscriptions []*nats.Subscription) {
	for _, sub := range subscriptions {
		if err := sub.Drain(); err != nil && !errors.Is(err, nats.ErrConnectionClosed) && !errors.Is(err, nats.ErrBadSubscription) {
			slog.Warn("stop queue deliveries", "error", err)
		}
	}
}

func (c *Client) taskBlocked(code string) bool {
	return fileTask(code) && c.options.FileBlocked != nil && c.options.FileBlocked()
}

func fileTask(code string) bool {
	switch code {
	case "mod_export_import", "mod_metadata_import", "blueprint_convert", "favorite_modpack_export", "comment_log_attachment":
		return true
	}
	return false
}

func validateConsumer(got, want nats.ConsumerConfig) error {
	for _, p := range []struct {
		name      string
		got, want any
	}{
		{"filterSubject", got.FilterSubject, want.FilterSubject}, {"filterSubjects", len(got.FilterSubjects), 0},
		{"maxDeliver", got.MaxDeliver, want.MaxDeliver}, {"ackPolicy", got.AckPolicy, want.AckPolicy},
		{"ackWait", got.AckWait, want.AckWait}, {"deliverGroup", got.DeliverGroup, want.DeliverGroup},
		{"deliverSubject", got.DeliverSubject != "", true}, {"maxAckPending", got.MaxAckPending, want.MaxAckPending},
		{"headersOnly", got.HeadersOnly, false}, {"deliverPolicy", got.DeliverPolicy, want.DeliverPolicy},
		{"startSequence", got.OptStartSeq, uint64(0)}, {"startTime", got.OptStartTime != nil, false},
		{"flowControl", got.FlowControl, false}, {"heartbeat", got.Heartbeat, time.Duration(0)},
		{"rateLimit", got.RateLimit, uint64(0)}, {"replayPolicy", got.ReplayPolicy, want.ReplayPolicy},
		{"inactiveThreshold", got.InactiveThreshold, time.Duration(0)}, {"backOff", slices.Equal(got.BackOff, want.BackOff), true},
	} {
		if p.got != p.want {
			return fmt.Errorf("%w: consumer %s incompatible %s", ErrStreamDrift, want.Durable, p.name)
		}
	}
	return nil
}

// Called under reconfigureMu. A deleted or detached durable must trigger rebinding.
func (c *Client) auditConsumers() error {
	ctx, cancel := context.WithTimeout(c.ctx, 3*time.Second)
	defer cancel()
	c.mu.RLock()
	cfg, js := c.cfg, c.jetStream
	var names []config.NATSTaskConfig
	for _, t := range cfg.Tasks {
		if _, ok := c.liveTasks[t.Code]; ok {
			names = append(names, t)
		}
	}
	c.mu.RUnlock()
	pending := 0
	for _, task := range names {
		policy := durablePolicy(cfg, task)
		info, err := js.ConsumerInfo(cfg.JetStream.Stream, policy.Durable, nats.Context(ctx))
		if err != nil || !info.PushBound || validateConsumer(info.Config, policy) != nil {
			return ErrUnavailable
		}
		pending += info.NumAckPending
	}
	c.mu.Lock()
	c.pendingACKs = pending
	c.mu.Unlock()
	return nil
}
