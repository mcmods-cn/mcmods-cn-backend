package queue

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/nats-io/nats.go"

	"mcmods-cn-backend/internal/config"
)

var ErrStreamDrift = errors.New("JetStream configuration drift")

func advisorySubject(stream string) string {
	return "$JS.EVENT.ADVISORY.CONSUMER.MAX_DELIVERIES." + stream + ".>"
}

// DefaultStreamPolicies returns the same validated pair used to provision a fresh installation.
func DefaultStreamPolicies(prefix, stream string) ([]nats.StreamConfig, error) {
	return streamPolicies(NormalizeConfig(config.NATSConfig{SubjectPrefix: prefix, JetStream: config.JetStreamConfig{Stream: stream, Enabled: true}}))
}

func streamPolicies(cfg config.NATSConfig) ([]nats.StreamConfig, error) {
	j := cfg.JetStream
	if err := j.ValidateLimits(); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrStreamDrift, err)
	}
	if j.AckWait > 30*time.Minute || j.MaxDeliver > 100 {
		return nil, fmt.Errorf("%w: invalid retry budget", ErrStreamDrift)
	}
	var schedule time.Duration
	for _, delay := range jetStreamBackoff(j.AckWait, j.MaxDeliver) {
		schedule += delay
	}
	if j.MaxAge < schedule {
		return nil, fmt.Errorf("%w: retention shorter than retry schedule", ErrStreamDrift)
	}
	main := nats.StreamConfig{Name: j.Stream, Retention: nats.LimitsPolicy, Storage: nats.FileStorage,
		MaxMsgs: 4_000_000, MaxMsgSize: 1 << 20, MaxBytes: j.MaxBytes, MaxAge: j.MaxAge, Replicas: j.Replicas, Discard: nats.DiscardNew, Duplicates: 10 * time.Minute}
	groups := map[string]bool{}
	for _, task := range cfg.Tasks {
		subject := fullSubject(cfg.SubjectPrefix, task.Subject)
		group := cleanDurable(task.QueueGroup)
		if strings.ContainsAny(subject, "*>") || strings.HasPrefix(task.Subject, "dead-letter.") || strings.HasPrefix(task.Subject, "realtime.") || slices.Contains(main.Subjects, subject) || groups[group] {
			return nil, fmt.Errorf("%w: conflicting task subject or durable for %s", ErrStreamDrift, task.Code)
		}
		main.Subjects = append(main.Subjects, subject)
		groups[group] = true
	}
	dead := main
	dead.Name += "_DLQ"
	dead.Subjects = []string{fullSubject(cfg.SubjectPrefix, "dead-letter.>"), advisorySubject(j.Stream)}
	dead.MaxMsgs = 500_000
	dead.MaxAge = j.DeadLetterMaxAge
	dead.MaxBytes = j.DeadLetterMaxBytes
	return []nats.StreamConfig{main, dead}, nil
}

func validateStream(info *nats.StreamInfo, w nats.StreamConfig) error {
	a := info.Config
	got, want := slices.Clone(a.Subjects), slices.Clone(w.Subjects)
	slices.Sort(got)
	slices.Sort(want)
	var drift []string
	for _, pair := range []struct {
		name             string
		actual, expected any
	}{
		{"storage", a.Storage, w.Storage}, {"replicas", a.Replicas, w.Replicas}, {"retention", a.Retention, w.Retention}, {"discard", a.Discard, w.Discard},
		{"maxBytes", a.MaxBytes, w.MaxBytes}, {"maxAge", a.MaxAge, w.MaxAge}, {"duplicates", a.Duplicates, w.Duplicates},
		{"maxMsgs", a.MaxMsgs, w.MaxMsgs}, {"maxMsgsPerSubject", a.MaxMsgsPerSubject, int64(-1)}, {"maxMsgSize", a.MaxMsgSize, w.MaxMsgSize},
		{"noAck", a.NoAck, false}, {"sealed", a.Sealed, false}, {"discardNewPerSubject", a.DiscardNewPerSubject, false},
	} {
		if pair.actual != pair.expected {
			drift = append(drift, fmt.Sprintf("%s=%v expected %v", pair.name, pair.actual, pair.expected))
		}
	}
	if !slices.Equal(got, want) {
		drift = append(drift, "subjects")
	}
	if a.Mirror != nil || len(a.Sources) != 0 || a.SubjectTransform != nil || a.RePublish != nil {
		drift = append(drift, "sources or transforms")
	}
	if w.Replicas > 1 && (info.Cluster == nil || info.Cluster.Leader == "" || len(info.Cluster.Replicas) != w.Replicas-1) {
		drift = append(drift, "missing leader or replicas")
	}
	if len(drift) > 0 {
		return fmt.Errorf("%w: %s: %s", ErrStreamDrift, w.Name, strings.Join(drift, ", "))
	}
	return nil
}

func initializeJetStream(conn *nats.Conn, cfg config.NATSConfig) (nats.JetStreamContext, error) {
	return preflightJetStream(conn, NormalizeConfig(cfg), true)
}

func preflightJetStream(conn *nats.Conn, cfg config.NATSConfig, create bool) (nats.JetStreamContext, error) {
	js, err := conn.JetStream(nats.MaxWait(3 * time.Second))
	if err != nil {
		return nil, err
	}
	policies, err := streamPolicies(cfg)
	if err != nil {
		return nil, err
	}
	// Inspect both streams before provisioning either. Never update a peer's stream.
	var missing []nats.StreamConfig
	for _, policy := range policies {
		info, err := js.StreamInfo(policy.Name)
		if errors.Is(err, nats.ErrStreamNotFound) {
			missing = append(missing, policy)
			continue
		}
		if err != nil {
			return nil, err
		}
		if err = validateStream(info, policy); err != nil {
			return nil, err
		}
	}
	if create {
		for _, policy := range missing {
			info, addErr := js.AddStream(&policy)
			if addErr != nil {
				info, err = js.StreamInfo(policy.Name)
				if err != nil {
					return nil, errors.Join(addErr, err)
				}
			}
			if err = validateStream(info, policy); err != nil {
				return nil, err
			}
		}
	}
	return js, nil
}

type StreamUsage struct {
	Replicas      int          `json:"replicas"`
	DeadLetter    *StreamUsage `json:"deadLetter,omitempty"`
	Name          string       `json:"name"`
	CapacityState string       `json:"capacityState"`
	Messages      uint64       `json:"messages"`
	Bytes         uint64       `json:"bytes"`
	MaxBytes      int64        `json:"maxBytes"`
	MaxMessages   int64        `json:"maxMessages"`
	MaxAgeSeconds int64        `json:"maxAgeSeconds"`
	Consumers     int          `json:"consumers"`
	Retention     string       `json:"retention"`
	Discard       string       `json:"discard"`
}

// StreamUsage is an on-demand administrator probe. A failed or disabled
// broker returns a missing sample and does not hide database-backed metrics.
func (c *Client) StreamUsage(ctx context.Context) *StreamUsage {
	main, dead := c.StreamSamples(ctx)
	if main != nil {
		main.DeadLetter = dead
	}
	return main
}

// StreamMonitoringEnabled follows configured intent, including broadcast-only replicas.
func (c *Client) StreamMonitoringEnabled() bool {
	if c == nil {
		return false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.cfg.Enabled && c.cfg.JetStream.Enabled
}

// StreamSamples probes both independent streams even if the first lookup fails.
func (c *Client) StreamSamples(ctx context.Context) (*StreamUsage, *StreamUsage) {
	if c == nil {
		return nil, nil
	}
	c.mu.RLock()
	js, cfg, conn := c.jetStream, c.cfg.JetStream, c.conn
	c.mu.RUnlock()
	// API-only replicas may serve the dashboard or lead global collection.
	// Obtain a read-only sample without provisioning a stream or subscribing.
	if js == nil && c.options.BroadcastOnly && cfg.Enabled && conn != nil && conn.IsConnected() {
		var err error
		js, err = conn.JetStream()
		if err != nil {
			return nil, nil
		}
	}
	if js == nil {
		return nil, nil
	}
	sample := func(name string) *StreamUsage {
		probe, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		info, err := js.StreamInfo(name, nats.Context(probe))
		if err != nil {
			return nil
		}
		return streamSample(info)
	}
	return sample(cfg.Stream), sample(cfg.Stream + "_DLQ")
}

func streamSample(info *nats.StreamInfo) *StreamUsage {
	return &StreamUsage{Replicas: info.Config.Replicas, Name: info.Config.Name, CapacityState: streamCapacityState(info), Messages: info.State.Msgs, Bytes: info.State.Bytes,
		MaxBytes: info.Config.MaxBytes, MaxMessages: info.Config.MaxMsgs, MaxAgeSeconds: int64(info.Config.MaxAge / time.Second),
		Consumers: info.State.Consumers, Retention: info.Config.Retention.String(), Discard: info.Config.Discard.String()}
}

func streamCapacityState(info *nats.StreamInfo) string {
	var used float64
	if info.Config.MaxBytes > 0 {
		used = float64(info.State.Bytes) / float64(info.Config.MaxBytes)
	}
	if info.Config.MaxMsgs > 0 {
		used = max(used, float64(info.State.Msgs)/float64(info.Config.MaxMsgs))
	}
	switch {
	case used >= 1:
		return "full"
	case used >= 0.95:
		return "critical"
	case used >= 0.80:
		return "warning"
	case info.Config.MaxBytes <= 0:
		return "no_byte_limit"
	default:
		return "ok"
	}
}

// NATS wraps stream store rejections under a generic API code. Size errors
// for individual messages must still exhaust their own retry budget.
func streamCapacityExceeded(err error) bool {
	var api *nats.APIError
	if !errors.As(err, &api) {
		return false
	}
	switch api.ErrorCode {
	case 10002, 10047: // account resource limit or insufficient storage
		return true
	case 10053, 10077: // stream limit or store failure, refined by the broker
		switch api.Description {
		case "maximum bytes exceeded", "maximum messages exceeded", "maximum messages per subject exceeded":
			return true
		}
	}
	return false
}
