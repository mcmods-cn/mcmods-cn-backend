package app

import (
	"context"
	cryptorand "crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"math/rand/v2"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"mcmods-cn-backend/internal/activity"
	"mcmods-cn-backend/internal/config"
	"mcmods-cn-backend/internal/database"
	"mcmods-cn-backend/internal/httpapi"
	"mcmods-cn-backend/internal/lifecycle"
	"mcmods-cn-backend/internal/progression"
	"mcmods-cn-backend/internal/querycache"
	"mcmods-cn-backend/internal/queue"
	"mcmods-cn-backend/internal/searchindex"
)

type applicationRuntime struct {
	db, workerDB, activityDB      *pgxpool.Pool
	queue                         *queue.Client
	activity                      *activity.Monitor
	api                           *httpapi.Server
	cache                         *querycache.Cache
	workers                       *lifecycle.Group
	accepting                     atomic.Bool
	cancelWorkers, cancelServices context.CancelFunc
}

func (r *applicationRuntime) canClaim() bool {
	return r.accepting.Load() && r.api.DependenciesReady() && !r.api.Draining()
}

type runtimeInitializationError struct {
	Stage         string
	Component     string
	Code          string
	PublicMessage string
	Err           error
}

func (e *runtimeInitializationError) Error() string {
	return e.Code + ": " + e.Err.Error()
}

func (e *runtimeInitializationError) Unwrap() error {
	return e.Err
}

func waitForApplicationRuntime(ctx context.Context, cfg config.Config, availability *availabilityHandler) (*applicationRuntime, int, bool) {
	startedAt := time.Now()
	failedAttempts := 0
	for {
		runtime, err := initializeApplicationRuntime(ctx, cfg)
		if err == nil {
			if failedAttempts > 0 {
				duration := time.Since(startedAt)
				log.Printf("backend dependencies recovered after %d failed initialization attempt(s) in %s", failedAttempts, duration.Round(time.Millisecond))
				recordRuntimeEvent(ctx, runtime.db, "warning", "backend_initialization_recovered", map[string]any{
					"failedAttempts": failedAttempts,
					"durationMs":     duration.Milliseconds(),
				})
			}
			return runtime, failedAttempts, true
		}
		failedAttempts++
		failure := runtimeInitializationFailure(err)
		availability.replaceStartupIssue(failure.Component, failure.Code, failure.PublicMessage)
		delay := jitterRetry(runtimeRetryDelay(failedAttempts))
		slog.Error("backend initialization failed", "component", failure.Component, "stage", failure.Stage, "class", database.RedactedError("startup", failure.Err).Error(), "error_code", failure.Code, "attempt", failedAttempts, "retry", delay)
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			return nil, failedAttempts, false
		case <-timer.C:
		}
	}
}

func runtimeInitializationFailure(err error) *runtimeInitializationError {
	var failure *runtimeInitializationError
	if errors.As(err, &failure) {
		return failure
	}
	return &runtimeInitializationError{
		Component: "backend", Code: "backend_initialization_failed",
		PublicMessage: "backend initialization failed", Err: err,
	}
}

func initializeApplicationRuntime(ctx context.Context, cfg config.Config) (*applicationRuntime, error) {
	// While initializing, signals can cancel blocking setup. Detach that link
	// before publishing the runtime. Only the drain coordinator cancels live work.
	services, cancelServices := context.WithCancel(context.WithoutCancel(ctx))
	work, cancelWorkers := context.WithCancel(services)
	stopStartup := context.AfterFunc(ctx, cancelServices)
	r := &applicationRuntime{cancelWorkers: cancelWorkers, cancelServices: cancelServices}
	initialized := false
	defer func() {
		stopStartup()
		if !initialized {
			r.stopClaim()
			cancelWorkers()
			cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := r.close(cleanup); err != nil {
				log.Printf("failed initialization cleanup: %v", err)
			}
		}
	}()

	var err error
	if r.db, err = database.ConnectRuntime(ctx, cfg); err != nil {
		return nil, &runtimeInitializationError{Stage: "connect", Component: "database", Code: "database_unavailable", PublicMessage: "database is unavailable", Err: err}
	}
	if err = database.PrepareSchema(ctx, r.db, cfg.DB.SchemaMode); err != nil {
		return nil, databaseInitializationError("check application database baseline", err)
	}
	cfg.OSSGate = &config.OSSAvailability{}
	if err = httpapi.NewOSSMultipartCleanupWorker(cfg, r.db).ValidateBucketLifecycle(ctx); err != nil && cfg.OSSStartupPolicy != "capability" {
		return nil, ossLifecycleError(err)
	}
	if cfg.SharedMode() {
		if err := database.CheckSettingsKeys(ctx, r.db, cfg); err != nil {
			return nil, &runtimeInitializationError{Component: "settings", Code: "settings_key_mismatch", PublicMessage: "encrypted settings cannot be opened", Err: err}
		}
	}
	natsSetting, err := database.ReadNATSConfig(ctx, r.db, cfg.NATS, cfg.SettingsEncryptionKey, cfg.SettingsEncryptionKeyPrevious)
	if err == nil {
		err = cfg.ValidateNATSTransport(natsSetting.Config)
	}
	if err != nil {
		return nil, &runtimeInitializationError{Component: "nats", Code: "nats_configuration_unavailable", PublicMessage: "queue settings are unavailable", Err: err}
	}
	if r.activityDB, err = database.ConnectActivity(ctx, cfg); err != nil {
		return nil, databaseInitializationError("connect activity database", err)
	}
	if cfg.HasWorkers() {
		if r.workerDB, err = database.ConnectWorkers(ctx, cfg); err != nil {
			return nil, databaseInitializationError("connect worker database", err)
		}
	}
	r.cache, err = querycache.NewChecked(cfg.Redis)
	if err != nil {
		return nil, err
	}
	if cfg.RequiresRedis() {
		check, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
		err = r.cache.CheckRateLimit(check)
		cancel()
		if err != nil {
			return nil, &runtimeInitializationError{Component: "redis", Code: "redis_required_unavailable", PublicMessage: "required cache service is unavailable", Err: err}
		}
	}
	r.activity = activity.NewMonitor(r.activityDB, progression.NewService(r.db, r.cache), activity.Options{
		CanDrain: r.canClaim, BatchSize: cfg.Activity.BatchSize, QueueCapacity: cfg.Activity.QueueCapacity,
		FlushInterval: cfg.Activity.FlushInterval, RetryMinDelay: cfg.Activity.RetryMinDelay,
		RetryMaxDelay: cfg.Activity.RetryMaxDelay, WriteTimeout: cfg.Activity.WriteTimeout,
		DurableEnqueueTimeout: cfg.Activity.DurableEnqueueTimeout,
	})
	r.queue = queue.NewWithOptions(services, natsSetting.Config, queue.Options{BroadcastOnly: !cfg.HasWorkers(), MaxConcurrent: cfg.Workers.Tasks, CanClaim: r.canClaim, FileBlocked: cfg.OSSGate.Blocked})
	if err = r.queue.StartupError(); errors.Is(err, queue.ErrStreamDrift) {
		return nil, &runtimeInitializationError{Component: "nats", Code: "stream_drift", PublicMessage: "JetStream configuration drift", Err: err}
	}
	search := searchindex.New(cfg.Typesense)
	if cfg.HasAPI() {
		r.api = httpapi.NewServer(services, cfg, r.db, r.queue, r.cache, r.activity, search)
	} else {
		r.api = httpapi.NewWorkerServices(cfg, r.db, r.queue, r.cache, r.activity, search)
		r.api.StartMonitoring(services)
	}
	var identity [16]byte
	if _, err = io.ReadFull(cryptorand.Reader, identity[:]); err != nil {
		return nil, err
	}
	if err = r.api.InitNATSInstance(hex.EncodeToString(identity[:]), natsSetting); err != nil {
		return nil, err
	}
	r.workers = r.registerWorkers(cfg, search)
	if err = r.workers.Start(work); err != nil {
		return nil, err
	}
	if !stopStartup() || ctx.Err() != nil {
		return nil, ctx.Err()
	}
	r.accepting.Store(cfg.HasWorkers())
	r.queue.RecheckClaims()
	initialized = true
	return r, nil
}

func ossLifecycleError(err error) error {
	return &runtimeInitializationError{Component: "oss", Code: httpapi.OSSFailureState(err), PublicMessage: "OSS multipart lifecycle policy is unavailable", Err: err}
}

func (r *applicationRuntime) registerWorkers(cfg config.Config, search *searchindex.Client) *lifecycle.Group {
	ready := r.api.DependenciesReady
	if cfg.HasWorkers() {
		ready = r.canClaim
	}
	group := lifecycle.New(cfg.Workers.Schedules, cfg.Workers.ServerProbes, ready)
	db, queueClient := r.workerDB, r.queue
	schedule := func(name string, start func(context.Context)) {
		group.Register(name, func(ctx context.Context) error { start(ctx); return nil })
	}
	schedule("oss-health", func(ctx context.Context) {
		w := httpapi.NewOSSMultipartCleanupWorker(cfg, r.db)
		lifecycle.Go(ctx, func() {
			ticker := time.NewTicker(15 * time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-lifecycle.Stopping(ctx):
					return
				case <-ticker.C:
					if err := w.ValidateBucketLifecycle(ctx); err != nil {
						log.Printf("OSS capability unavailable: %s", httpapi.OSSFailureState(err))
					}
					r.queue.RecheckClaims()
				}
			}
		})
	})
	schedule("nats-reload", r.startNATSReload)
	if cfg.HasWorkers() {
		group.Register("multipart", func(ctx context.Context) error {
			if err := httpapi.NewOSSMultipartCleanupWorker(cfg, db).Start(ctx); err != nil {
				return ossLifecycleError(err)
			}
			return nil
		})
	}
	if cfg.HasAPI() {
		schedule("unread", func(ctx context.Context) {
			httpapi.StartUnreadReconciliation(ctx, r.db, r.cache, cfg.Redis.UnreadCounterEnabled, cfg.Redis.UnreadReconcileInterval, cfg.Redis.UnreadReconcileBatchSize)
		})
	}
	if !cfg.HasWorkers() {
		schedule("search-reader", func(ctx context.Context) { searchindex.StartReader(ctx, r.db, search) })
		return group
	}
	apiServer := httpapi.NewWorkerServices(cfg, db, queueClient, r.cache, r.activity, search)
	schedule("minecraft-versions", func(ctx context.Context) { httpapi.StartMinecraftVersionSyncScheduler(ctx, db) })
	schedule("server-probes", func(ctx context.Context) { httpapi.StartMinecraftServerProbeScheduler(ctx, db) })
	schedule("popularity", func(ctx context.Context) { httpapi.StartPopularityRefreshScheduler(ctx, db) })
	schedule("oss-deletion", func(ctx context.Context) { httpapi.NewOSSDeletionWorker(cfg, db).Start(ctx) })
	schedule("oss-rehome", func(ctx context.Context) { httpapi.NewOSSRehomeWorker(cfg, db).Start(ctx) })
	schedule("log-retention", func(ctx context.Context) { httpapi.NewLogRetentionWorker(db).Start(ctx) })
	schedule("levels", func(ctx context.Context) { httpapi.NewLevelRecalculationWorker(db).Start(ctx) })
	schedule("crawler", func(ctx context.Context) { httpapi.NewSeedCrawlerWorker(cfg, db).Start(ctx) })
	schedule("automation", func(ctx context.Context) { httpapi.NewProjectAutomationWorker(cfg, db).Start(ctx) })
	schedule("activity-retention", func(ctx context.Context) { httpapi.NewActivityRetentionWorker(db).Start(ctx) })
	schedule("dead-letters", func(context.Context) {
		queueClient.SetReceiptStore(db)
		queueClient.SetDeadLetterSink(queue.NewPostgresDeadLetterSink(db))
	})

	// SubscribeTask retains the definition on broker failure. Preserve local
	// outbox delivery and DB recovery while the connection is being rebuilt.
	consumer := func(name string, start func(context.Context) error) {
		schedule(name, func(ctx context.Context) {
			if err := start(ctx); err != nil && !errors.Is(err, queue.ErrTaskDisabled) {
				log.Printf("queue worker %s registration or recovery degraded: %v", name, err)
			}
		})
	}
	consumer("ai", httpapi.NewAIWorker(db, queueClient, cfg.SettingsEncryptionKey, cfg.SettingsEncryptionKeyPrevious).Start)
	consumer("notifications", func(context.Context) error {
		worker := httpapi.NewNotificationWorker(db, queueClient, r.cache, cfg.SMTP, cfg.SettingsEncryptionKey, cfg.SettingsEncryptionKeyPrevious)
		worker.FrontendOrigin = cfg.FrontendOrigin
		return worker.Start()
	})
	consumer("mod_export_import", httpapi.NewModExportWorker(cfg, db, queueClient).StartContext)
	consumer("mod_metadata_import", httpapi.NewModMetadataImportWorker(cfg, db, queueClient).Start)
	consumer("blueprint_convert", httpapi.NewBlueprintWorker(cfg, db, queueClient).Start)
	commentLogWorker := httpapi.NewCommentLogAttachmentWorker(apiServer)
	consumer("comment_log_attachment", func(ctx context.Context) error { return commentLogWorker.Start(ctx) })
	consumer("favorite_modpack_export", httpapi.NewFavoriteModpackExportWorker(cfg, db, queueClient).Start)
	consumer("project_update_notifications", httpapi.NewProjectUpdateNotificationWorker(db, queueClient, r.cache).Start)
	schedule("outbox", func(ctx context.Context) { queue.NewOutboxDispatcher(db, queueClient).Start(ctx) })
	schedule("search-index", searchindex.NewWorker(db, search).Start)
	schedule("retention", func(ctx context.Context) { apiServer.StartRetention(ctx) })
	schedule("maintenance", func(ctx context.Context) { httpapi.NewMaintenanceWorker(apiServer).Start(ctx) })
	return group
}

func databaseInitializationError(action string, err error) error {
	return &runtimeInitializationError{
		Stage: action, Component: "database", Code: "database_initialization_failed",
		PublicMessage: "database initialization failed", Err: fmt.Errorf("%s: %w", action, err),
	}
}

func runtimeRetryDelay(attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	delay := 2 * time.Second
	for current := 1; current < attempt && delay < 30*time.Second; current++ {
		delay *= 2
	}
	if delay > 30*time.Second {
		return 30 * time.Second
	}
	return delay
}

func jitterRetry(limit time.Duration) time.Duration {
	return limit/2 + rand.N(limit/2+1)
}

func recordRuntimeEvent(ctx context.Context, db *pgxpool.Pool, level, action string, payload any) {
	raw, err := json.Marshal(payload)
	if err != nil {
		log.Printf("encode runtime event %s: %v", action, err)
		return
	}
	writeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if _, err := db.Exec(writeCtx, `insert into app_logs(category,level,action,target,payload)
		values('system',$1,$2,'backend_runtime',$3::jsonb)`, level, action, string(raw)); err != nil {
		log.Printf("record runtime event %s: %v", action, err)
	}
}
