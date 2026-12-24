package queue

import (
	"context"
	"errors"
	"math/rand/v2"
	"strconv"
	"sync"
	"time"

	"github.com/nats-io/nats.go"
	"golang.org/x/sync/semaphore"

	"mcmods-cn-backend/internal/config"
)

// A push subscription hands off work in arrival order. Settled workers exit
// when the queue empties, including after a configuration swap.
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
			job()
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
	window := min(64, max(2, task.MaxConcurrent*2))
	pending := make(chan struct{}, window)
	bytes := int64(nats.DefaultSubPendingBytesLimit)
	if c.options.pendingBytes > 0 {
		bytes = c.options.pendingBytes
	}
	byteBudget := semaphore.NewWeighted(bytes)
	backoff := jetStreamBackoff(cfg.JetStream.AckWait, cfg.JetStream.MaxDeliver)
	handle := func(msg *nats.Msg) {
		if !gate.wait() {
			_ = msg.NakWithDelay(jitteredRetryDelay(backoff[0]))
			return
		}
		finish := c.beginDelivery(generation)
		if finish == nil {
			// Leave unaccepted deliveries unacknowledged for another worker.
			return
		}
		select {
		case pending <- struct{}{}:
		default:
			finish()
			_ = msg.NakWithDelay(jitteredRetryDelay(backoff[0]))
			return
		}
		stopProgress := c.keepDeliveryAlive(msg, min(backoff[0], 30*time.Minute), generation)
		size := min(int64(msg.Size()), bytes)
		releaseDelivery := func() {
			stopProgress()
			<-pending
			finish()
		}
		job := func() {
			defer releaseDelivery()
			defer byteBudget.Release(size)
			if !c.isGenerationActive(generation) {
				_ = msg.Nak()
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
				_ = msg.NakWithDelay(jitteredRetryDelay(backoff[0]))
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
						FailureStage: "consumer:" + definition.taskCode, LastError: redactDiagnostic(handleErr.Error(), cfg),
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
				} else {
					attempt := 1
					if metadata != nil {
						attempt = int(metadata.NumDelivered)
					}
					if err := msg.NakWithDelay(jitteredRetryDelay(backoff[max(0, min(attempt-1, len(backoff)-1))])); err != nil {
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
		// Never block nats.go's serial callback. Reserve before entering the
		// handler FIFO so the byte deadline also fires while all slots are busy.
		if byteBudget.TryAcquire(size) {
			inbox.enqueue(limit, job)
			return
		}
		wait, cancel := context.WithTimeout(c.workCtx, min(2*backoff[0], 30*time.Second))
		go func() {
			defer cancel()
			if err := byteBudget.Acquire(wait, size); err != nil {
				defer releaseDelivery()
				if err := msg.NakWithDelay(jitteredRetryDelay(backoff[0])); err != nil {
					c.setGenerationError(generation, err)
				}
				return
			}
			inbox.enqueue(limit, job)
		}()
	}
	durable := cleanDurable(task.QueueGroup)
	err := c.bindPush(js, cfg.JetStream.Stream, nats.ConsumerConfig{
		Durable: durable, DeliverGroup: task.QueueGroup, FilterSubject: fullSubject(cfg.SubjectPrefix, task.Subject),
		MaxAckPending: window, AckPolicy: nats.AckExplicitPolicy, AckWait: backoff[0], MaxDeliver: cfg.JetStream.MaxDeliver, BackOff: backoff,
	}, handle, gate)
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
