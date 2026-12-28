package queue

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"golang.org/x/sync/semaphore"
	"io"
	"mcmods-cn-backend/internal/lifecycle"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats.go"

	"mcmods-cn-backend/internal/config"
)

var (
	errPublishUnconfirmed  = errors.New("JetStream publication unconfirmed")
	errDeliveryModeChanged = fmt.Errorf("%w: delivery mode changed", ErrUnavailable)
	ErrUnavailable         = errors.New("nats queue is unavailable")
	ErrTaskDisabled        = errors.New("nats task is disabled")
)

const subscriptionFlushTimeout = 3 * time.Second

type Status struct {
	ExpectedTasks     int                     `json:"expectedTasks"`
	BoundTasks        int                     `json:"boundTasks"`
	LocalReady        bool                    `json:"localReady"`
	DeliveryReady     bool                    `json:"deliveryReady"`
	PendingACKs       int                     `json:"pendingACKs"`
	BroadcastRejected uint64                  `json:"broadcastRejected"`
	BroadcastLate     uint64                  `json:"broadcastLate"`
	Generation        uint64                  `json:"generation"`
	DispatchPaused    bool                    `json:"dispatchPaused"`
	Enabled           bool                    `json:"enabled"`
	Connected         bool                    `json:"connected"`
	Realtime          bool                    `json:"realtime"`
	RealtimeReady     bool                    `json:"realtimeReady"`
	Recovering        bool                    `json:"recovering"`
	URL               string                  `json:"url"`
	SubjectPrefix     string                  `json:"subjectPrefix"`
	Tasks             []config.NATSTaskConfig `json:"tasks"`
	LastError         string                  `json:"lastError,omitempty"`
	JetStream         bool                    `json:"jetStream"`
}

type taskHandler func(context.Context, []byte) error

type subscriptionDefinition struct {
	taskCode string
	handler  taskHandler
}

type broadcastSubscriptionDefinition struct {
	subject string
	handler broadcastHandler
}

// A connection can report CONNECTED while its replayed SUB commands are still
// in transit. Keep the broker response tied to the physical connection epoch.
type broadcastReplay struct {
	result atomic.Pointer[broadcastReplayResult]
}

type broadcastReplayResult struct {
	reconnects uint64
	failed     bool
}

func (replay *broadcastReplay) confirmedOn(conn *nats.Conn) bool {
	result := replay.result.Load()
	if result == nil {
		return conn.Stats().Reconnects == 0
	}
	return !result.failed && result.reconnects == conn.Stats().Reconnects
}

func (replay *broadcastReplay) failedOn(conn *nats.Conn) bool {
	result := replay.result.Load()
	return result != nil && result.failed && result.reconnects == conn.Stats().Reconnects
}

type activationGate struct {
	filesBlocked bool
	push         []*nats.Subscription
	ready        chan struct{}
	canceled     chan struct{}
}

func newActivationGate() *activationGate {
	return &activationGate{ready: make(chan struct{}), canceled: make(chan struct{})}
}

func (gate *activationGate) wait() bool {
	if gate == nil {
		return true
	}
	select {
	case <-gate.ready:
		return true
	case <-gate.canceled:
		return false
	}
}

type DeadLetter struct {
	OperationID, DeliveryID                                                           string
	EventID, EventType, TaskCode, FailureStage, LastError, AggregateType, AggregateID string
	Payload                                                                           []byte
	Attempts                                                                          int
}

type DeadLetterSink func(context.Context, DeadLetter) error

type Client struct {
	onBroadcastRecovery              func()
	admission                        *semaphore.Weighted
	held                             chan struct{}
	broadcasts                       chan struct{}
	rejected, late                   atomic.Uint64
	pendingACKs                      int
	lastConsumerCheck                time.Time
	receipts                         *pgxpool.Pool
	filesBlocked                     bool
	frozen                           bool
	startupErr                       error
	workCtx                          context.Context
	cancelWork                       context.CancelFunc
	reevaluate                       chan struct{}
	push                             []*nats.Subscription // protected by reconfigureMu
	options                          Options
	active                           int
	stopping                         bool
	stopClaim, settled, recoveryDone chan struct{}
	deliveries                       *sync.WaitGroup
	running, retired                 sync.WaitGroup
	mu                               sync.RWMutex
	reconfigureMu                    sync.Mutex
	cfg                              config.NATSConfig
	conn                             *nats.Conn
	replay                           *broadcastReplay
	jetStream                        nats.JetStreamContext
	generation                       uint64
	lastError                        string
	ctx                              context.Context
	cancel                           context.CancelFunc
	done                             chan struct{}
	closed                           bool
	subscriptionsPending             bool
	liveTasks                        map[string]struct{}
	liveBroadcasts                   map[string]struct{}
	subscriptions                    map[string]subscriptionDefinition
	broadcastSubscriptions           map[string]broadcastSubscriptionDefinition
	deadLetterSink                   DeadLetterSink
	taskRuns                         map[string]*taskRunCounters
	capacityChanged                  chan struct{}
}

func New(ctx context.Context, cfg config.NATSConfig) *Client {
	return NewWithOptions(ctx, cfg, Options{})
}

func NewWithOptions(ctx context.Context, cfg config.NATSConfig, options Options) *Client {
	clientCtx, cancel := context.WithCancel(ctx)
	workCtx, cancelWork := context.WithCancel(clientCtx)
	if options.pendingBytes <= 0 {
		options.pendingBytes = 64 << 20
	}
	client := &Client{
		admission: semaphore.NewWeighted(options.pendingBytes), held: make(chan struct{}, 64), broadcasts: make(chan struct{}, 16),
		options:      options,
		workCtx:      workCtx,
		cancelWork:   cancelWork,
		reevaluate:   make(chan struct{}, 1),
		stopClaim:    make(chan struct{}),
		settled:      make(chan struct{}),
		recoveryDone: make(chan struct{}),
		deliveries:   &sync.WaitGroup{},
		cfg:          NormalizeConfig(cfg),
		ctx:          clientCtx,
		cancel:       cancel,
		done:         make(chan struct{}),
		taskRuns:     make(map[string]*taskRunCounters),

		liveTasks:              make(map[string]struct{}),
		liveBroadcasts:         make(map[string]struct{}),
		subscriptions:          make(map[string]subscriptionDefinition),
		broadcastSubscriptions: make(map[string]broadcastSubscriptionDefinition),
	}
	if err := client.Reconfigure(cfg); err != nil {
		// Startup has no previous live connection to preserve. Keep the desired
		// normalized configuration so the PostgreSQL dispatcher can continue to
		// use registered local handlers while status exposes the connection error.
		client.startupErr = err
		client.setLastError(err)
	}
	go client.runRecovery(clientCtx)
	return client
}

// Once connected, nats.go owns reconnect and subscription replay. This loop
// handles the missing initial/terminal connection and failed registrations,
// using the same staged runtime swap as an explicit configuration change.
func (c *Client) runRecovery(ctx context.Context) {
	defer close(c.recoveryDone)
	delay := 2 * time.Second
	timer := time.NewTimer(jitteredRetryDelay(delay))
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			c.Close()
			return
		case <-c.stopClaim:
			return
		case <-c.done:
			return
		case <-c.reevaluate:
			timer.Reset(0)
		case <-timer.C:
			err := c.recoverRuntime()
			if err != nil {
				delay = min(delay*2, 30*time.Second)
			} else {
				delay = 2 * time.Second
			}
			timer.Reset(jitteredRetryDelay(delay))
		}
	}
}

// RecheckClaims wakes recovery on a health transition. Admission itself
// always checks the current snapshot synchronously at the claim boundary.
func (c *Client) RecheckClaims() {
	if c == nil || c.options.BroadcastOnly {
		return
	}
	select {
	case c.reevaluate <- struct{}{}:
	default:
	}
}

func (c *Client) recoverRuntime() error {
	c.reconfigureMu.Lock()
	defer c.reconfigureMu.Unlock()
	c.mu.RLock()
	cfg, conn, replay, closed, pending := c.cfg, c.conn, c.replay, c.closed || c.stopping, c.subscriptionsPending
	paused := c.jetStream != nil && !c.canClaimLocked()
	c.mu.RUnlock()
	if closed || !cfg.Enabled || c.ctx.Err() != nil {
		return nil
	}
	if paused {
		// A push consumer would otherwise spend delivery attempts on a Pod
		// which cannot claim. Keep Core broadcast and in-flight ACKs alive.
		if len(c.push) > 0 {
			stopPush(c.push)
			c.push = nil
			c.mu.Lock()
			clear(c.liveTasks)
			c.subscriptionsPending = true
			c.mu.Unlock()
		}
		return nil
	}
	if c.taskBlocked("mod_export_import") != c.filesBlocked {
		pending = true
	}
	if conn != nil && conn.IsConnected() && !pending && c.jetStream != nil && time.Since(c.lastConsumerCheck) > 10*time.Second {
		c.lastConsumerCheck = time.Now()
		if err := c.auditConsumers(); err != nil {
			c.mu.Lock()
			c.subscriptionsPending = true
			c.mu.Unlock()
			pending = true
		}
	}
	if conn != nil && !conn.IsClosed() && (!conn.IsConnected() || !pending && !replay.failedOn(conn)) {
		return nil // Do not compete with the library's active reconnect loop.
	}
	err := c.reconfigureLocked(cfg, nil)
	if err != nil {
		c.setLastError(err) // Still serialized with any explicit configuration swap.
	}
	return err
}

func (c *Client) SetDeadLetterSink(sink DeadLetterSink) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.deadLetterSink = sink
	c.mu.Unlock()
}

func DefaultTaskConfigs() []config.NATSTaskConfig {
	return []config.NATSTaskConfig{
		{
			Code:           "ai",
			Enabled:        true,
			Subject:        "ai.tasks",
			QueueGroup:     "mcmods-ai-workers",
			MaxConcurrent:  2,
			TimeoutSeconds: 300,
		},
		{
			Code:           "notifications",
			Enabled:        true,
			Subject:        "notifications.events",
			QueueGroup:     "mcmods-notification-workers",
			MaxConcurrent:  8,
			TimeoutSeconds: 300,
		},
		{Code: "favorite_modpack_export", Enabled: true, Subject: "favorite.modpack-export.tasks", QueueGroup: "mcmods-favorite-export-workers", MaxConcurrent: 2, TimeoutSeconds: 600},
		{Code: "project_update_notifications", Enabled: true, Subject: "project.update.notifications", QueueGroup: "mcmods-project-update-workers", MaxConcurrent: 4, TimeoutSeconds: 300},
		{
			Code:           "mod_export_import",
			Enabled:        true,
			Subject:        "export.import.requested",
			QueueGroup:     "mcmods-export-import-workers",
			MaxConcurrent:  2,
			TimeoutSeconds: 3600,
		},
		{
			Code:           "mod_metadata_import",
			Enabled:        true,
			Subject:        "mods.metadata.import",
			QueueGroup:     "mcmods-mod-metadata-import-workers",
			MaxConcurrent:  4,
			TimeoutSeconds: 180,
		},
		{
			Code:           "blueprint_convert",
			Enabled:        true,
			Subject:        "blueprints.convert",
			QueueGroup:     "mcmods-blueprint-workers",
			MaxConcurrent:  4,
			TimeoutSeconds: 1800,
		},
		{
			Code:           "comment_log_attachment",
			Enabled:        true,
			Subject:        "comments.log-attachments",
			QueueGroup:     "mcmods-comment-log-workers",
			MaxConcurrent:  2,
			TimeoutSeconds: 300,
		},
	}
}

func NormalizeConfig(cfg config.NATSConfig) config.NATSConfig {
	// All business producers commit their dispatch intent in PostgreSQL.
	// Older settings and clients may still supply this formerly editable field.
	cfg.OutboxEnabled = true
	cfg.URL = strings.TrimSpace(cfg.URL)
	if cfg.URL == "" {
		cfg.URL = nats.DefaultURL
	}
	cfg.Username = strings.TrimSpace(cfg.Username)
	cfg.SubjectPrefix = cleanSubjectToken(cfg.SubjectPrefix, "mcmods")
	if strings.TrimSpace(cfg.JetStream.Stream) == "" {
		cfg.JetStream.Stream = "MCMODS_TASKS"
	}
	j := &cfg.JetStream
	if j.MaxBytes == 0 {
		j.MaxBytes = j.NewStreamMaxBytes
	}
	if j.MaxBytes == 0 {
		j.MaxBytes = config.DefaultNewStreamMaxBytes
	}
	j.NewStreamMaxBytes = j.MaxBytes
	if j.MaxAge == 0 {
		j.MaxAge = config.DefaultStreamMaxAge
	}
	if j.DeadLetterMaxAge == 0 {
		j.DeadLetterMaxAge = config.DefaultDeadLetterMaxAge
	}
	if j.DeadLetterMaxBytes == 0 {
		j.DeadLetterMaxBytes = config.DefaultDeadLetterMaxBytes
	}
	if j.Replicas == 0 {
		j.Replicas = 1
	}
	if cfg.JetStream.MaxDeliver <= 0 {
		cfg.JetStream.MaxDeliver = 8
	}
	if cfg.JetStream.AckWait <= 0 {
		cfg.JetStream.AckWait = 5 * time.Minute
	}
	if cfg.JetStream.PublishTimeout <= 0 {
		cfg.JetStream.PublishTimeout = 5 * time.Second
	}
	useDefaultTasks := cfg.Tasks == nil
	if useDefaultTasks {
		cfg.Tasks = DefaultTaskConfigs()
	}

	seen := make(map[string]struct{}, len(cfg.Tasks))
	tasks := make([]config.NATSTaskConfig, 0, len(cfg.Tasks))
	for _, task := range cfg.Tasks {
		task.Code = cleanTaskCode(task.Code)
		if task.Code == "" {
			continue
		}
		if _, exists := seen[task.Code]; exists {
			continue
		}
		seen[task.Code] = struct{}{}
		task.Subject = cleanSubjectToken(task.Subject, task.Code+".tasks")
		task.QueueGroup = strings.TrimSpace(task.QueueGroup)
		if task.QueueGroup == "" {
			task.QueueGroup = "mcmods-" + strings.ReplaceAll(task.Code, ".", "-") + "-workers"
		}
		if task.MaxConcurrent <= 0 {
			task.MaxConcurrent = 1
		}
		if task.MaxConcurrent > 1000 {
			task.MaxConcurrent = 1000
		}
		if task.TimeoutSeconds <= 0 {
			task.TimeoutSeconds = 300
		}
		if task.TimeoutSeconds > 86400 {
			task.TimeoutSeconds = 86400
		}
		tasks = append(tasks, task)
	}
	for _, required := range DefaultTaskConfigs() {
		if _, exists := seen[required.Code]; exists {
			continue
		}
		seen[required.Code] = struct{}{}
		tasks = append(tasks, required)
	}
	cfg.Tasks = tasks
	return cfg
}

func (c *Client) Reconfigure(cfg config.NATSConfig) error {
	return c.ReconfigureWithPersistence(cfg, nil)
}

// ReconfigureWithPersistence prepares a complete candidate runtime before the
// persistence callback is invoked. The active connection, JetStream context,
// task subscriptions, broadcast subscriptions, and configuration are swapped
// only after both preparation and persistence succeed. The callback receives
// the exact normalized configuration that will become active.
func (c *Client) ReconfigureWithPersistence(cfg config.NATSConfig, persist func(config.NATSConfig) error) error {
	if c == nil {
		return ErrUnavailable
	}
	c.reconfigureMu.Lock()
	defer c.reconfigureMu.Unlock()
	if persist != nil && (c.cfg.JetStream.Enabled || cfg.JetStream.Enabled) {
		if err := c.CheckTopology(cfg); err != nil {
			return err
		}
	}
	return c.reconfigureLocked(cfg, persist)
}

// Caller holds reconfigureMu, including while reading the desired recovery
// configuration, so retries cannot restore a stale configuration after a PUT.
func (c *Client) reconfigureLocked(cfg config.NATSConfig, persist func(config.NATSConfig) error) error {
	c.mu.RLock()
	closed := c.closed || c.stopping
	c.mu.RUnlock()
	if closed {
		return ErrUnavailable
	}
	if err := c.ctx.Err(); err != nil {
		return err
	}

	cfg = NormalizeConfig(cfg)
	next := &candidate{cfg: cfg, gate: newActivationGate()}
	if err := c.prepare(next); err != nil {
		next.discard()
		return err
	}
	if err := c.ctx.Err(); err != nil {
		next.discard()
		return err
	}
	if persist != nil {
		if err := persist(cfg); err != nil {
			next.discard()
			return err
		}
	}
	c.activate(next)
	return nil
}

type candidate struct {
	cfg               config.NATSConfig
	gate              *activationGate
	conn              *nats.Conn
	replay            *broadcastReplay
	js                nats.JetStreamContext
	generation        uint64
	paused            bool
	tasks, broadcasts map[string]struct{}
}

func (next *candidate) discard() {
	close(next.gate.canceled)
	if next.conn != nil {
		next.conn.Close()
	}
}

func (c *Client) prepare(next *candidate) error {
	cfg := next.cfg
	next.gate.filesBlocked = c.taskBlocked("mod_export_import")
	if cfg.Enabled {
		var err error
		next.conn, next.replay, err = c.connect(cfg)
		if err != nil {
			return err
		}
		if cfg.JetStream.Enabled {
			if c.options.BroadcastOnly {
				_, err = preflightJetStream(next.conn, cfg, false)
			} else {
				next.js, err = initializeJetStream(next.conn, cfg)
			}
			if err != nil {
				return err
			}
		}
	}
	return c.prepareSubscriptions(next)
}

func (c *Client) prepareSubscriptions(next *candidate) error {
	cfg, nextConn, nextJetStream := next.cfg, next.conn, next.js
	c.mu.RLock()
	definitions := make([]subscriptionDefinition, 0, len(c.subscriptions))
	for _, definition := range c.subscriptions {
		definitions = append(definitions, definition)
	}
	broadcastDefinitions := make([]broadcastSubscriptionDefinition, 0, len(c.broadcastSubscriptions))
	for _, definition := range c.broadcastSubscriptions {
		broadcastDefinitions = append(broadcastDefinitions, definition)
	}
	nextGeneration := c.generation + 1
	next.generation = nextGeneration
	paused := nextJetStream != nil && !c.canClaimLocked()
	next.paused = paused
	c.mu.RUnlock()

	gate := next.gate
	next.tasks = make(map[string]struct{}, len(definitions))
	next.broadcasts = make(map[string]struct{}, len(broadcastDefinitions))
	if nextConn != nil {
		if nextJetStream != nil && !paused {
			if err := c.subscribeDeadLettersOn(nextConn, nextJetStream, cfg, nextGeneration, gate); err != nil {
				return err
			}
		}
		for _, definition := range definitions {
			if paused {
				break
			}
			err := c.subscribeTaskOn(nextConn, nextJetStream, cfg, definition, nextGeneration, gate)
			if err != nil && !errors.Is(err, ErrTaskDisabled) {
				return err
			}
			if err == nil {
				next.tasks[definition.taskCode] = struct{}{}
			}
		}
		for _, definition := range broadcastDefinitions {
			err := c.subscribeBroadcastOn(nextConn, cfg, definition, nextGeneration, gate)
			if err != nil && !errors.Is(err, ErrTaskDisabled) {
				return err
			}
			if err == nil {
				next.broadcasts[definition.subject] = struct{}{}
			}
		}
	}
	if nextConn != nil {
		if err := nextConn.FlushTimeout(subscriptionFlushTimeout); err != nil {
			return err
		}
		if err := nextConn.LastError(); err != nil {
			return err
		}
	}

	return nil
}

func (c *Client) activate(next *candidate) {
	c.mu.Lock()
	previousConn, previousPush, previousDeliveries := c.conn, c.push, c.deliveries
	c.push = next.gate.push
	c.deliveries = &sync.WaitGroup{}
	c.filesBlocked = next.gate.filesBlocked
	c.cfg = next.cfg
	c.notifyCapacityLocked()
	c.conn, c.replay, c.jetStream = next.conn, next.replay, next.js
	c.generation = next.generation
	c.lastError = ""
	// Persistence may itself have changed admission. Retain the actual bound
	// snapshot and immediately rebuild if either gate moved during preparation.
	changed := c.filesBlocked != c.taskBlocked("mod_export_import") || next.js != nil && next.paused == c.canClaimLocked()
	c.subscriptionsPending = next.paused || changed
	c.liveTasks, c.liveBroadcasts = next.tasks, next.broadcasts
	recovered := c.onBroadcastRecovery
	hasBroadcasts := len(next.broadcasts) > 0
	c.mu.Unlock()
	close(next.gate.ready)
	if hasBroadcasts && recovered != nil {
		recovered()
	}
	if changed {
		c.RecheckClaims()
	}
	if previousConn != nil {
		stopPush(previousPush)
		c.retire(previousConn, previousDeliveries)
	}
}

func (c *Client) connect(cfg config.NATSConfig) (*nats.Conn, *broadcastReplay, error) {
	replay := &broadcastReplay{}
	options := []nats.Option{
		nats.Name("mcmods-cn-backend"),
		nats.Timeout(3 * time.Second), nats.FlusherTimeout(2 * time.Second), nats.ReconnectBufSize(1 << 20),
		nats.ReconnectWait(2 * time.Second),
		nats.MaxReconnects(-1),
		nats.ErrorHandler(func(conn *nats.Conn, _ *nats.Subscription, err error) { c.setAsyncConnectionError(conn, err) }),
		nats.DisconnectErrHandler(func(conn *nats.Conn, err error) {
			if err != nil {
				c.setConnectionError(conn, err)
			}
		}),
		nats.ReconnectHandler(func(conn *nats.Conn) {
			if cfg.Realtime {
				c.confirmBroadcastReplay(conn, replay)
				return
			}
			c.setConnectionError(conn, nil)
		}),
		nats.ClosedHandler(func(conn *nats.Conn) {
			if err := conn.LastError(); err != nil {
				c.setConnectionError(conn, err)
			}
		}),
	}
	if cfg.Token != "" {
		options = append(options, nats.Token(cfg.Token))
	} else if cfg.Username != "" || cfg.Password != "" {
		options = append(options, nats.UserInfo(cfg.Username, cfg.Password))
	}
	conn, err := nats.Connect(cfg.URL, options...)
	return conn, replay, err
}

// OnBroadcastRecovery registers a nonblocking local catch-up hint. Live
// subscriptions cannot replay messages published while disconnected.
func (c *Client) OnBroadcastRecovery(callback func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.onBroadcastRecovery = callback
}
func (c *Client) confirmBroadcastReplay(conn *nats.Conn, replay *broadcastReplay) {
	if !conn.IsConnected() {
		return
	}
	reconnects := conn.Stats().Reconnects
	ctx, cancel := context.WithTimeout(c.ctx, subscriptionFlushTimeout)
	defer cancel()
	err := conn.FlushWithContext(ctx)
	// The broker processes the replayed SUB commands before replying to this
	// PING. A rejection can already be in LastError while the asynchronous
	// error callback is waiting for this reconnect callback to finish.
	if lastErr := conn.LastError(); err == nil && isSubscriptionRejection(lastErr) {
		err = lastErr
	}
	if c.ctx.Err() != nil || !conn.IsConnected() || reconnects != conn.Stats().Reconnects {
		return
	}
	replay.result.Store(&broadcastReplayResult{reconnects: reconnects, failed: err != nil})
	c.setConnectionError(conn, err)
	c.mu.RLock()
	recovered := c.onBroadcastRecovery
	active := !c.closed && conn == c.conn && len(c.liveBroadcasts) > 0
	c.mu.RUnlock()
	if err == nil && active && recovered != nil {
		recovered()
	}
}

func (c *Client) Close() {
	if c == nil {
		return
	}
	c.reconfigureMu.Lock()
	defer c.reconfigureMu.Unlock()
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed = true
	if c.cancel != nil {
		c.cancel()
	}
	if c.done != nil {
		close(c.done)
	}
	conn := c.conn
	c.conn = nil
	c.replay = nil
	c.jetStream = nil
	c.liveTasks = nil
	c.liveBroadcasts = nil
	c.generation++
	c.mu.Unlock()
	if conn != nil {
		// Explicit Close is the forced-cancellation path; graceful callers
		// have already waited for Drain.
		conn.Close()
	}
}

func (c *Client) Status() Status {
	if c == nil {
		return Status{}
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	connected := c.conn != nil && c.conn.IsConnected()
	broadcastsConfigured := c.cfg.Realtime && len(c.broadcastSubscriptions) > 0
	awaitingBroadcastReplay := connected && broadcastsConfigured && !c.replay.confirmedOn(c.conn)
	expected, bound, registered := 0, 0, 0
	for _, t := range c.cfg.Tasks {
		if !t.Enabled || c.taskBlocked(t.Code) {
			continue
		}
		expected++
		if _, ok := c.subscriptions[t.Code]; ok {
			registered++
		}
		if _, ok := c.liveTasks[t.Code]; ok {
			bound++
		}
	}
	eligible := c.canClaimLocked() && expected > 0 && registered == expected
	local := eligible && (!c.cfg.Enabled || !c.cfg.JetStream.Enabled)
	delivery := local || eligible && connected && c.jetStream != nil && !c.subscriptionsPending && bound == expected
	return Status{ExpectedTasks: expected, BoundTasks: bound, LocalReady: local, DeliveryReady: delivery, PendingACKs: c.pendingACKs, BroadcastRejected: c.rejected.Load(), BroadcastLate: c.late.Load(), Generation: c.generation, DispatchPaused: c.frozen || c.options.BroadcastOnly,
		Enabled:       c.cfg.Enabled,
		Connected:     connected,
		Realtime:      c.cfg.Realtime,
		RealtimeReady: connected && c.cfg.Enabled && broadcastsConfigured && !awaitingBroadcastReplay && len(c.liveBroadcasts) == len(c.broadcastSubscriptions),
		Recovering:    c.cfg.Enabled && !c.closed && (!connected || c.subscriptionsPending || awaitingBroadcastReplay),
		URL:           RedactURL(c.cfg.URL),
		SubjectPrefix: c.cfg.SubjectPrefix,
		Tasks:         append([]config.NATSTaskConfig(nil), c.cfg.Tasks...),
		LastError:     redactDiagnostic(c.lastError, c.cfg),
		JetStream:     c.jetStream != nil,
	}
}

type broadcastHandler func(context.Context, string, []byte)

// PublishEvent publishes an already-encoded event envelope. JetStream's
// acknowledgement is required before the caller may mark an outbox row sent.
func (c *Client) PublishEvent(ctx context.Context, taskCode, eventID string, raw []byte) error {
	if c == nil {
		return ErrUnavailable
	}
	c.mu.RLock()
	conn, cfg, js := c.conn, c.cfg, c.jetStream
	task, exists := findTask(cfg.Tasks, taskCode)
	c.mu.RUnlock()
	if c.DispatchFrozen() {
		return errDeliveryModeChanged
	}
	if !exists {
		return errors.New("unknown outbox task code")
	}
	if !task.Enabled {
		return ErrTaskDisabled
	}
	if js == nil {
		return errDeliveryModeChanged
	}
	if conn == nil || !conn.IsConnected() {
		return ErrUnavailable
	}
	if strings.TrimSpace(eventID) == "" {
		return errors.New("event ID is required")
	}
	message := nats.NewMsg(fullSubject(cfg.SubjectPrefix, task.Subject))
	if len(raw) > maxEventBytes {
		return ErrInvalidEventEnvelope
	}
	message.Data = raw
	_, e, decodeErr := UnwrapEvent(raw)
	if decodeErr != nil || e.EventID != eventID {
		return ErrInvalidEventEnvelope
	}
	message.Header.Set(nats.MsgIdHdr, e.DeliveryID)
	message.Header.Set("MCMods-Operation-ID", e.OperationID)
	message.Header.Set("MCMods-Delivery-ID", e.DeliveryID)
	message.Header.Set("MCMods-Event-ID", eventID)
	publishCtx, cancel := context.WithTimeout(ctx, cfg.JetStream.PublishTimeout)
	defer cancel()
	_, err := js.PublishMsg(message, nats.Context(publishCtx))
	// A transport failure after handing the request to nats.go is ambiguous.
	// Preserve the original cause and the delivery identity for reconciliation.
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, nats.ErrTimeout) || errors.Is(err, nats.ErrDisconnected) ||
		errors.Is(err, nats.ErrConnectionClosed) || errors.Is(err, nats.ErrNoStreamResponse) ||
		errors.Is(err, nats.ErrInvalidJSAck) || errors.Is(err, nats.ErrNoResponders) {
		err = fmt.Errorf("%w: %w", errPublishUnconfirmed, err)
	}
	c.setLastError(err)
	return err
}

// HandleLocally is the reliable no-JetStream fallback used by the PostgreSQL
// outbox dispatcher. Core NATS is reserved for realtime broadcasts.
func (c *Client) HandleLocally(ctx context.Context, taskCode, eventID string, raw []byte) error {
	if c == nil {
		return ErrUnavailable
	}
	c.mu.RLock()
	definition, ok := c.subscriptions[cleanTaskCode(taskCode)]
	closed, js := c.closed, c.jetStream
	task, exists := findTask(c.cfg.Tasks, taskCode)
	c.mu.RUnlock()
	if closed {
		return ErrUnavailable
	}
	if exists && !task.Enabled {
		return ErrTaskDisabled
	}
	if js != nil {
		return errDeliveryModeChanged
	}
	if !ok || !exists {
		return ErrUnavailable
	}
	payload, envelope, err := UnwrapEvent(raw)
	if err != nil {
		return err
	}
	return c.RunTask(eventContext(ctx, envelope), taskCode, func(work context.Context) error {
		return c.handleOperation(work, taskCode, envelope, payload, definition.handler)
	})
}

func (c *Client) PublishBroadcast(ctx context.Context, subject string, payload any) error {
	if c == nil {
		return ErrUnavailable
	}
	c.mu.RLock()
	conn, cfg := c.conn, c.cfg
	c.mu.RUnlock()
	if conn == nil || !conn.IsConnected() || !cfg.Realtime {
		return ErrUnavailable
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	if len(raw) > maxEventBytes {
		return ErrInvalidEventEnvelope
	}
	c.mu.Lock()
	if c.stopping || c.closed || c.conn != conn {
		c.mu.Unlock()
		return ErrUnavailable
	}
	select {
	case c.broadcasts <- struct{}{}:
	default:
		c.mu.Unlock()
		c.rejected.Add(1)
		return ErrUnavailable
	}
	group := c.deliveries
	group.Add(1)
	c.mu.Unlock()
	defer group.Done()
	defer func() { <-c.broadcasts }()
	if err = ctx.Err(); err != nil {
		return err
	}
	err = conn.Publish(fullSubject(cfg.SubjectPrefix, "realtime."+cleanSubjectToken(subject, "event")), raw)
	if ctx.Err() != nil {
		c.late.Add(1)
		return ctx.Err()
	}
	return err
}

func (c *Client) SubscribeBroadcast(subject string, handler broadcastHandler) error {
	if c == nil || handler == nil {
		return ErrUnavailable
	}
	subject = cleanSubjectToken(subject, ">")
	definition := broadcastSubscriptionDefinition{subject: subject, handler: handler}
	c.reconfigureMu.Lock()
	defer c.reconfigureMu.Unlock()
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return ErrUnavailable
	}
	_, alreadyRegistered := c.broadcastSubscriptions[subject]
	_, live := c.liveBroadcasts[subject]
	c.broadcastSubscriptions[subject] = definition
	conn, replay, cfg, generation := c.conn, c.replay, c.cfg, c.generation
	c.mu.Unlock()
	if alreadyRegistered {
		if !cfg.Enabled || !cfg.Realtime {
			return ErrTaskDisabled
		}
		if !live || conn == nil || !conn.IsConnected() || !replay.confirmedOn(conn) {
			return ErrUnavailable
		}
		return nil
	}
	err := c.subscribeBroadcastOn(conn, cfg, definition, generation, nil)
	c.mu.Lock()
	if err == nil {
		c.liveBroadcasts[subject] = struct{}{}
	} else if !errors.Is(err, ErrTaskDisabled) {
		c.subscriptionsPending = true
		c.lastError = err.Error()
	}
	c.mu.Unlock()
	return err
}

func (c *Client) subscribeBroadcastOn(conn *nats.Conn, cfg config.NATSConfig, definition broadcastSubscriptionDefinition, generation uint64, gate *activationGate) error {
	if !cfg.Enabled || !cfg.Realtime {
		return ErrTaskDisabled
	}
	if conn == nil || !conn.IsConnected() {
		return ErrUnavailable
	}
	_, err := conn.Subscribe(fullSubject(cfg.SubjectPrefix, "realtime."+definition.subject), func(message *nats.Msg) {
		if !gate.wait() || !c.isGenerationActive(generation) {
			return
		}
		c.mu.RLock()
		handler := c.broadcastSubscriptions[definition.subject].handler
		c.mu.RUnlock()
		_ = lifecycle.Protect(func() error { handler(c.ctx, message.Subject, message.Data); return nil })
	})
	if err == nil {
		err = conn.FlushTimeout(subscriptionFlushTimeout)
	}
	if err == nil {
		// SUB permission errors are asynchronous and do not close the socket.
		// The server processes SUB before the Flush PONG, so inspect its error
		// before declaring the registration (or a candidate runtime) active.
		err = conn.LastError()
	}
	return err
}

func (c *Client) SubscribeTask(taskCode string, handler taskHandler) error {
	if c != nil && c.options.BroadcastOnly {
		return ErrTaskDisabled
	}
	if c == nil {
		return ErrUnavailable
	}
	taskCode = cleanTaskCode(taskCode)
	if taskCode == "" || handler == nil {
		return nil
	}
	definition := subscriptionDefinition{taskCode: taskCode, handler: handler}
	c.reconfigureMu.Lock()
	defer c.reconfigureMu.Unlock()
	c.mu.Lock()
	if c.closed || c.stopping {
		c.mu.Unlock()
		return ErrUnavailable
	}
	_, alreadyRegistered := c.subscriptions[taskCode]
	_, live := c.liveTasks[taskCode]
	c.subscriptions[taskCode] = definition
	if c.jetStream != nil && !c.canClaimLocked() {
		c.subscriptionsPending = true
		c.mu.Unlock()
		return nil
	}
	conn, js, cfg, generation := c.conn, c.jetStream, c.cfg, c.generation
	c.mu.Unlock()
	if alreadyRegistered {
		if task, exists := findTask(cfg.Tasks, taskCode); !exists || !task.Enabled {
			return ErrTaskDisabled
		}
		if !live || conn == nil || !conn.IsConnected() {
			return ErrUnavailable
		}
		return nil
	}
	err := c.subscribeTaskOn(conn, js, cfg, definition, generation, nil)
	c.mu.Lock()
	if err == nil {
		c.liveTasks[taskCode] = struct{}{}
	} else if !errors.Is(err, ErrTaskDisabled) {
		c.subscriptionsPending = true
		c.lastError = err.Error()
	}
	c.mu.Unlock()
	return err
}

func NewID() (string, error) {
	var buf [16]byte
	if _, err := io.ReadFull(rand.Reader, buf[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf[:]), nil
}

func cleanDurable(value string) string {
	value = strings.NewReplacer(".", "-", " ", "-").Replace(strings.TrimSpace(value))
	if value == "" {
		return "mcmods-workers"
	}
	return value
}

func (c *Client) setLastError(err error) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err == nil {
		c.lastError = ""
		return
	}
	c.lastError = err.Error()
}

func (c *Client) setConnectionError(conn *nats.Conn, err error) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.conn != conn {
		return
	}
	if err == nil {
		c.lastError = ""
		return
	}
	c.lastError = err.Error()
}

func (c *Client) setAsyncConnectionError(conn *nats.Conn, err error) {
	if c == nil || err == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.conn != conn {
		return
	}
	c.lastError = err.Error()
	if isSubscriptionRejection(err) {
		c.subscriptionsPending = true
		c.liveTasks = make(map[string]struct{})
		c.liveBroadcasts = make(map[string]struct{})
	}
}

func isSubscriptionRejection(err error) bool {
	return errors.Is(err, nats.ErrMaxSubscriptionsExceeded) ||
		errors.Is(err, nats.ErrPermissionViolation) && strings.Contains(err.Error(), `Subscription to "`)
}

func (c *Client) setGenerationError(generation uint64, err error) {
	if c == nil || err == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.generation == generation {
		c.lastError = deliveryFailure(err)
	}
}

func (c *Client) isGenerationActive(generation uint64) bool {
	if c == nil {
		return false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return !c.closed && c.generation == generation
}

func findTask(tasks []config.NATSTaskConfig, code string) (config.NATSTaskConfig, bool) {
	code = cleanTaskCode(code)
	for _, task := range tasks {
		if task.Code == code {
			return task, true
		}
	}
	return config.NATSTaskConfig{}, false
}

func fullSubject(prefix string, subject string) string {
	prefix = cleanSubjectToken(prefix, "")
	subject = cleanSubjectToken(subject, "")
	if prefix == "" {
		return subject
	}
	if subject == "" {
		return prefix
	}
	return prefix + "." + subject
}

func cleanTaskCode(value string) string {
	return strings.ToLower(cleanSubjectToken(value, ""))
}

func cleanSubjectToken(value string, fallback string) string {
	value = strings.Trim(strings.TrimSpace(value), ".")
	value = strings.ReplaceAll(value, " ", ".")
	if value == "" {
		return fallback
	}
	return value
}
