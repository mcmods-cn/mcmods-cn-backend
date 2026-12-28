package queue

import (
	"context"
	"errors"
	"math/rand/v2"
	"strconv"
	"sync"
	"time"

	"github.com/nats-io/nats.go"
	"mcmods-cn-backend/internal/lifecycle"

	"mcmods-cn-backend/internal/config"
)

// A push subscription hands off work in arrival order. Settled workers exit
// when the queue empties, including after a configuration swap.
const maxEventBytes = 960 << 10

type taskInbox struct {
	mu      sync.Mutex
	running int
	waiting []func()
}

func (inbox *taskInbox) enqueue(limit int, job func()) {
	inbox.mu.Lock()
	if inbox.running >= limit {
		inbox.waiting = append(inbox.waiting, job)
		inbox.mu.Unlock()
		return
	}
	inbox.running++
	inbox.mu.Unlock()
	go func() {
		for {
			_ = lifecycle.Protect(func() error { job(); return nil })
			inbox.mu.Lock()
			if len(inbox.waiting) == 0 {
				inbox.running--
				inbox.mu.Unlock()
				return
			}
			job, inbox.waiting[0] = inbox.waiting[0], nil
			inbox.waiting = inbox.waiting[1:]
			inbox.mu.Unlock()
		}
	}()
}

func (c *Client) subscribeTaskOn(conn *nats.Conn, js nats.JetStreamContext, cfg config.NATSConfig, definition subscriptionDefinition, generation uint64, gate *activationGate) error {
	task, exists := findTask(cfg.Tasks, definition.taskCode)
	blocked := false
	if gate != nil {
		blocked = gate.filesBlocked && fileTask(task.Code)
	} else {
		blocked = c.taskBlocked(task.Code)
	}
	if !exists || !task.Enabled || blocked {
		return ErrTaskDisabled
	}
	if conn == nil || !conn.IsConnected() {
		return ErrUnavailable
	}
	// In Core-only mode, the PostgreSQL dispatcher invokes this registered
	// handler. A Core task subscription would also receive another instance's
	// JetStream publication on the same subject.
	if js == nil {
		return nil
	}
	var inbox taskInbox
	// A push consumer can assign more messages than one instance has handler
	// slots. Bound locally held deliveries, including those waiting for a slot.
	limit := task.MaxConcurrent
	if c.options.MaxConcurrent > 0 {
		limit = min(limit, c.options.MaxConcurrent)
	}
	// Broker policy must be identical across pods with different process limits.

	backoff := jetStreamBackoff(cfg.JetStream.AckWait, cfg.JetStream.MaxDeliver)
	handle := func(msg *nats.Msg) {
		if !gate.wait() {
			// Broker owns redelivery timing.
			return
		}
		finish := c.beginDelivery(generation)
		if finish == nil {
			// Leave unaccepted deliveries unacknowledged for another worker.
			return
		}
		size := int64(msg.Size())
		// Never wait holding an uncharged message. Leave unaccepted deliveries
		// to the consumer BackOff policy, including during a generation swap.
		if len(msg.Data) > maxEventBytes || size > c.options.pendingBytes || !c.admission.TryAcquire(size) {
			finish()
			return
		}
		select {
		case c.held <- struct{}{}:
		default:
			c.admission.Release(size)
			finish()
			return
		}
		stopProgress := c.keepDeliveryAlive(msg, min(backoff[0], 30*time.Minute), generation)
		releaseDelivery := func() { stopProgress(); <-c.held; c.admission.Release(size); finish() }
		job := func() {
			defer releaseDelivery()

			if !c.isGenerationActive(generation) {
				// Retired generation.
				return
			}
			payload, envelope, handleErr := UnwrapEvent(msg.Data)
			eventID := msg.Header.Get("MCMods-Event-ID")
			if envelope != nil {
				eventID = envelope.EventID
			}
			if handleErr == nil {
				handleErr = c.RunTask(eventContext(c.workCtx, envelope), task.Code, func(work context.Context) error {
					if !c.isGenerationActive(generation) {
						return errDeliveryModeChanged
					}
					c.mu.RLock()
					handler := c.subscriptions[task.Code].handler
					c.mu.RUnlock()
					return c.handleOperation(work, task.Code, envelope, payload, handler)
				})
			}
			if errors.Is(handleErr, ErrTaskDisabled) || errors.Is(handleErr, errDeliveryModeChanged) {
				// Broker owns redelivery timing.
				return
			}
			if c.workCtx.Err() != nil {
				return // unfinished work stays unacknowledged during shutdown
			}
			if handleErr != nil {
				c.setGenerationError(generation, handleErr)
				metadata, _ := msg.Metadata()
				if metadata != nil && int(metadata.NumDelivered) >= cfg.JetStream.MaxDeliver {
					if eventID == "" {
						eventID = cfg.JetStream.Stream + ":" + strconv.FormatUint(metadata.Sequence.Stream, 10)
					}
					eventType := definition.taskCode + ".failed"
					if envelope != nil && envelope.EventType != "" {
						eventType = envelope.EventType
					}
					aggregateType, aggregateID := "", ""
					if envelope != nil {
						aggregateType, aggregateID = envelope.AggregateType, envelope.AggregateID
					}
					letter := DeadLetter{
						EventID: eventID, EventType: eventType, TaskCode: definition.taskCode,
						FailureStage: "consumer:" + definition.taskCode, LastError: deliveryFailure(handleErr),
						AggregateType: aggregateType, AggregateID: aggregateID,
						Payload: msg.Data, Attempts: int(metadata.NumDelivered),
					}
					if envelope != nil {
						letter.OperationID = envelope.OperationID
						letter.DeliveryID = envelope.DeliveryID
					}
					// Persist to JetStream before terminating the exhausted task.
					// Database recovery has its own consumer and never reruns the
					// task handler (which may already have incurred provider fees).
					if err := c.publishDeadLetter(js, cfg, letter); err != nil {
						c.setGenerationError(generation, err)
						if err = c.persistExhausted(letter); err != nil {
							c.setGenerationError(generation, err)
							return
						}
					}
					if err := msg.Term(); err != nil {
						c.setGenerationError(generation, err)
					}
				}
				return
			}
			ack, cancel := context.WithTimeout(c.workCtx, 3*time.Second)
			defer cancel()
			if err := msg.AckSync(nats.Context(ack)); err != nil {
				c.setGenerationError(generation, err)
			}
		}
		inbox.enqueue(limit, job)
	}
	err := c.bindPush(js, cfg.JetStream.Stream, durablePolicy(cfg, task), handle, gate)
	if err != nil {
		return err
	}
	if err := conn.FlushTimeout(3 * time.Second); err != nil {
		return err
	}
	return conn.LastError()
}

// InProgress extends the broker ACK deadline during healthy work and local slot
// waits. A stopped instance sends no further progress and permits redelivery.
func (c *Client) keepDeliveryAlive(msg *nats.Msg, ackWait time.Duration, generation uint64) func() {
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		ticker := time.NewTicker(max(ackWait/3, time.Nanosecond))
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-c.workCtx.Done():
				return
			case <-ticker.C:
				if err := msg.InProgress(); err != nil {
					if !errors.Is(err, nats.ErrMsgAlreadyAckd) {
						c.setGenerationError(generation, err)
					}
					return
				}
			}
		}
	}()
	return func() { close(stop); <-stopped }
}

func durablePolicy(cfg config.NATSConfig, task config.NATSTaskConfig) nats.ConsumerConfig {
	backoff := jetStreamBackoff(cfg.JetStream.AckWait, cfg.JetStream.MaxDeliver)
	return nats.ConsumerConfig{Durable: cleanDurable(task.QueueGroup), DeliverGroup: task.QueueGroup, FilterSubject: fullSubject(cfg.SubjectPrefix, task.Subject),
		MaxAckPending: min(64, max(2, task.MaxConcurrent*2)), AckPolicy: nats.AckExplicitPolicy, AckWait: backoff[0], MaxDeliver: cfg.JetStream.MaxDeliver, BackOff: backoff}
}

func jetStreamBackoff(initial time.Duration, maxDeliver int) []time.Duration {
	if initial <= 0 {
		initial = time.Second
	}
	if maxDeliver < 1 {
		maxDeliver = 1
	}
	const maximum = 30 * time.Minute
	result := make([]time.Duration, maxDeliver)
	delay := initial
	for index := range result {
		result[index] = delay
		if delay >= maximum {
			delay = maximum
		} else if delay > maximum/2 {
			delay = maximum
		} else {
			delay *= 2
		}
	}
	return result
}

// Spread simultaneous retries across up to a tenth of the interval, keeping
// the existing upper bound for both NAKs and database retry scheduling.
func jitteredRetryDelay(delay time.Duration) time.Duration {
	spread := int64(delay / 10)
	if spread <= 0 {
		return delay
	}
	return delay - time.Duration(rand.Int64N(spread+1))
}
