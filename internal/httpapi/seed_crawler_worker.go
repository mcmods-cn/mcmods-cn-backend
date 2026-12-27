package httpapi

import (
	"bytes"
	"context"
	cryptorand "crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"math/big"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"mcmods-cn-backend/internal/config"
	"mcmods-cn-backend/internal/lifecycle"
	"mcmods-cn-backend/internal/security"
)

type SeedCrawlerWorker struct {
	server            *Server
	leaseDuration     time.Duration
	heartbeatInterval time.Duration
}

func NewSeedCrawlerWorker(cfg config.Config, db *pgxpool.Pool) *SeedCrawlerWorker {
	return &SeedCrawlerWorker{
		server:            &Server{cfg: cfg, db: db},
		leaseDuration:     5 * time.Minute,
		heartbeatInterval: time.Minute,
	}
}

var errSeedCrawlerLeaseOwnershipLost = errors.New("seed crawler lease ownership lost")
var errSeedCrawlerHeartbeatStopped = errors.New("seed crawler heartbeat stopped")
var errSeedSlotUnavailable = errors.New("candidate occupied or already drafted")
var errSeedCrawlerDailyImportLimit = errors.New("seed crawler daily import limit reached")

type seedCrawlerRunLease struct {
	ID    int64
	Owner string
}

type seedCrawlerRunLeaseContextKey struct{}

func withSeedCrawlerRunLease(ctx context.Context, runID int64, owner string) context.Context {
	return context.WithValue(ctx, seedCrawlerRunLeaseContextKey{}, seedCrawlerRunLease{ID: runID, Owner: owner})
}

// Keep the run row locked until the same transaction commits its draft or
// publication. Heartbeat cancellation and a final run-status update alone do
// not stop a worker which lost its lease while waiting for a provider.
func lockSeedCrawlerRunLeaseTx(ctx context.Context, tx pgx.Tx, actorID int64) error {
	lease, ok := ctx.Value(seedCrawlerRunLeaseContextKey{}).(seedCrawlerRunLease)
	if !ok || lease.ID <= 0 || lease.Owner == "" || actorID <= 0 {
		return errSeedCrawlerLeaseOwnershipLost
	}
	var lockedID int64
	err := tx.QueryRow(ctx, `select id from seed_crawler_runs where id=$1 for update`, lease.ID).Scan(&lockedID)
	if errors.Is(err, pgx.ErrNoRows) {
		return errSeedCrawlerLeaseOwnershipLost
	}
	if err != nil {
		return err
	}
	return checkLockedSeedLease(ctx, tx, lease, actorID)
}
func checkLockedSeedLease(ctx context.Context, tx pgx.Tx, lease seedCrawlerRunLease, actorID int64) error {
	if actorID <= 0 {
		return errSeedCrawlerLeaseOwnershipLost
	}
	// LockRows may evaluate a SELECT target list before it waits for an
	// unchanged tuple's lock. Read the clock in a new statement after the lock
	// has actually been acquired, rather than accepting that earlier boolean.
	var valid bool
	err := tx.QueryRow(ctx, `select status='running' and lease_owner=$2
		and lease_expires_at>clock_timestamp() and actor_id=$3
		from seed_crawler_runs where id=$1`, lease.ID, lease.Owner, actorID).Scan(&valid)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && !valid) {
		return errSeedCrawlerLeaseOwnershipLost
	}
	return err
}

func seedRunActorTx(ctx context.Context, tx pgx.Tx) (int64, error) {
	lease, ok := ctx.Value(seedCrawlerRunLeaseContextKey{}).(seedCrawlerRunLease)
	if !ok {
		return 0, errSeedCrawlerLeaseOwnershipLost
	}
	var actorID int64
	err := tx.QueryRow(ctx, `select coalesce(actor_id,0) from seed_crawler_runs where id=$1 for update`, lease.ID).Scan(&actorID)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, errSeedCrawlerLeaseOwnershipLost
	}
	if err != nil {
		return 0, err
	}
	return actorID, checkLockedSeedLease(ctx, tx, lease, actorID)
}

func (worker *SeedCrawlerWorker) withOwnedRun(ctx context.Context, action func(pgx.Tx) error) error {
	return pgx.BeginFunc(ctx, worker.server.db, func(tx pgx.Tx) error {
		if _, err := seedRunActorTx(ctx, tx); err != nil {
			return err
		}
		return action(tx)
	})
}

func (worker *SeedCrawlerWorker) Start(ctx context.Context) {
	if worker == nil || worker.server == nil || worker.server.db == nil {
		return
	}
	lifecycle.Go(ctx, func() { worker.run(ctx) })
}

func (worker *SeedCrawlerWorker) run(ctx context.Context) {
	lifecycle.Run(ctx, func() {
		if err := worker.schedule(ctx); err != nil {
			log.Printf("seed crawler schedule: %v", err)
		}
	})
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-lifecycle.Stopping(ctx):
			return
		case <-ticker.C:
			lifecycle.Run(ctx, func() {
				if err := worker.schedule(ctx); err != nil {
					log.Printf("seed crawler schedule: %v", err)
				}
			})
		}
	}
}

func (worker *SeedCrawlerWorker) schedule(ctx context.Context) error {
	if _, err := worker.server.db.Exec(ctx, `update seed_crawler_runs set
		status=case when attempts>=5 then 'failed' else 'pending' end,lease_owner='',lease_expires_at=null,
		next_attempt_at=greatest(now()+make_interval(secs=>least(3600,(30*power(2,least(attempts,6)))::integer)),
 (select max((value->>'nextRetryAt')::timestamptz) from jsonb_each(type_results))),
		last_error=case when attempts>=5 then 'worker lease expired; attempt limit exhausted' else 'worker lease expired' end,
		finished_at=case when attempts>=5 then now() else null end
		where (status='running' and (lease_expires_at is null or lease_expires_at<=now()))
			or (status='pending' and attempts>=5)`); err != nil {
		return fmt.Errorf("recover expired seed crawler leases: %w", err)
	}
	if err := worker.scheduleDueRun(ctx); err != nil {
		return err
	}
	maxConcurrency, err := worker.maxConcurrency(ctx)
	if err != nil {
		return err
	}
	batchSize := max(4, maxConcurrency)
	jobs := make(chan struct{}, batchSize)
	for range batchSize {
		jobs <- struct{}{}
	}
	close(jobs)
	results := make(chan error, maxConcurrency)
	for range maxConcurrency {
		go func() {
			for range jobs {
				if !lifecycle.CanClaim(ctx) {
					break
				}
				processed, processErr := worker.processOne(ctx)
				if processErr != nil || !processed {
					results <- processErr
					return
				}
			}
			results <- nil
		}()
	}
	processErrors := make([]error, 0, maxConcurrency)
	for range maxConcurrency {
		if processErr := <-results; processErr != nil {
			processErrors = append(processErrors, fmt.Errorf("process seed crawler run: %w", processErr))
		}
	}
	return errors.Join(processErrors...)
}

func (worker *SeedCrawlerWorker) maxConcurrency(ctx context.Context) (int, error) {
	var value int
	if err := worker.server.db.QueryRow(ctx, `select max_concurrency from seed_crawler_configs where id`).Scan(&value); err != nil {
		return 0, fmt.Errorf("read seed crawler concurrency: %w", err)
	}
	if value < 1 || value > 16 {
		return 0, fmt.Errorf("seed crawler concurrency %d is outside the supported range", value)
	}
	return value, nil
}

func (worker *SeedCrawlerWorker) scheduleDueRun(ctx context.Context) error {
	tx, err := worker.server.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin seed crawler schedule: %w", err)
	}
	defer tx.Rollback(ctx)
	var locked bool
	if err = tx.QueryRow(ctx, `select pg_try_advisory_xact_lock(hashtext('mcmods.seed_crawler.schedule'))`).Scan(&locked); err != nil {
		return fmt.Errorf("lock seed crawler schedule: %w", err)
	}
	if !locked {
		return nil
	}
	var enabled bool
	var intervalSeconds int
	var nextRunAt *time.Time
	if err = tx.QueryRow(ctx, `select enabled,interval_seconds,next_run_at from seed_crawler_configs where id for update`).Scan(&enabled, &intervalSeconds, &nextRunAt); err != nil {
		return fmt.Errorf("read seed crawler schedule config: %w", err)
	}
	if !enabled {
		return nil
	}
	now := time.Now().UTC()
	if nextRunAt != nil && nextRunAt.After(now) {
		return nil
	}
	var active bool
	if err = tx.QueryRow(ctx, `select exists(select 1 from seed_crawler_runs where not dry_run and retry_types is null and status in ('pending','running'))`).Scan(&active); err != nil {
		return fmt.Errorf("check active seed crawler run: %w", err)
	}
	if !active {
		if _, err = tx.Exec(ctx, `insert into seed_crawler_runs(dry_run) values(false)`); err != nil {
			return fmt.Errorf("schedule seed crawler run: %w", err)
		}
	}
	if _, err = tx.Exec(ctx, `update seed_crawler_configs set next_run_at=$1 where id`, now.Add(time.Duration(intervalSeconds)*time.Second)); err != nil {
		return fmt.Errorf("advance seed crawler schedule: %w", err)
	}
	if err = tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit seed crawler schedule: %w", err)
	}
	return nil
}

type seedCrawlerRuntimeConfig struct {
	ProjectTypes       []string
	BatchSize          int
	DailyLimit         int
	MinimumDownloads   int64
	AIDailyTokenBudget int64
	AutoSubmitReview   bool
}

func (worker *SeedCrawlerWorker) processOne(ctx context.Context) (bool, error) {
	tx, err := worker.server.db.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)
	if _, err = tx.Exec(ctx, `select pg_advisory_xact_lock(hashtext('mcmods.seed_crawler.claim'))`); err != nil {
		return false, fmt.Errorf("lock seed crawler claim: %w", err)
	}
	var maxConcurrency, activeRuns int
	if err = tx.QueryRow(ctx, `select max_concurrency from seed_crawler_configs where id`).Scan(&maxConcurrency); err != nil {
		return false, fmt.Errorf("read seed crawler claim concurrency: %w", err)
	}
	if maxConcurrency < 1 || maxConcurrency > 16 {
		return false, fmt.Errorf("seed crawler concurrency %d is outside the supported range", maxConcurrency)
	}
	if err = tx.QueryRow(ctx, `select count(*)::int from seed_crawler_runs
		where status='running' and lease_expires_at>now()`).Scan(&activeRuns); err != nil {
		return false, fmt.Errorf("count active seed crawler runs: %w", err)
	}
	if activeRuns >= maxConcurrency {
		return false, nil
	}
	var runID int64
	var dryRun bool
	err = tx.QueryRow(ctx, `select id,dry_run from seed_crawler_runs
		where status='pending' and attempts<5 and next_attempt_at<=now() order by created_at,id for update skip locked limit 1`).Scan(&runID, &dryRun)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	suffix, randomErr := secureHex(16)
	if randomErr != nil {
		return false, randomErr
	}
	leaseOwner := "seed-worker:" + suffix
	if _, err = tx.Exec(ctx, `update seed_crawler_runs set status='running',lease_owner=$2,
		lease_expires_at=now()+$3::interval,attempts=attempts+1,started_at=coalesce(started_at,now()) where id=$1`,
		runID, leaseOwner, worker.effectiveLeaseDuration().String()); err != nil {
		return false, err
	}
	if err = tx.Commit(ctx); err != nil {
		return false, err
	}
	runContext, stopHeartbeat := worker.startLeaseHeartbeat(ctx, runID, leaseOwner)
	runContext = withSeedCrawlerRunLease(runContext, runID, leaseOwner)
	actor, actorErr := authorizeAutomationProject(runContext, worker.server.db, 0, "", true, false)
	if actorErr != nil {
		heartbeatErr := stopHeartbeat()
		if heartbeatErr != nil {
			actorErr = errors.Join(actorErr, heartbeatErr)
		}
		if errors.Is(actorErr, errSeedCrawlerLeaseOwnershipLost) {
			return true, actorErr
		}
		return true, worker.failRun(ctx, runID, leaseOwner, actorErr)
	}
	command, actorErr := worker.server.db.Exec(runContext, `update seed_crawler_runs set actor_id=$2
		where id=$1 and status='running' and lease_owner=$3 and lease_expires_at>clock_timestamp()`, runID, actor.Subject, leaseOwner)
	if actorErr == nil && command.RowsAffected() != 1 {
		actorErr = errSeedCrawlerLeaseOwnershipLost
	}
	if actorErr != nil {
		heartbeatErr := stopHeartbeat()
		if heartbeatErr != nil {
			actorErr = errors.Join(actorErr, heartbeatErr)
		}
		if errors.Is(actorErr, errSeedCrawlerLeaseOwnershipLost) {
			return true, actorErr
		}
		return true, worker.failRun(ctx, runID, leaseOwner, actorErr)
	}
	stats, runErr := worker.executeRun(runContext, runID, actor, dryRun)
	statsRaw, _ := json.Marshal(stats)
	if heartbeatErr := stopHeartbeat(); heartbeatErr != nil {
		if errors.Is(heartbeatErr, errSeedCrawlerLeaseOwnershipLost) {
			return true, heartbeatErr
		}
		runErr = errors.Join(runErr, heartbeatErr)
	}
	if errors.Is(runErr, errSeedCrawlerLeaseOwnershipLost) {
		return true, runErr
	}
	if runErr != nil {
		return true, worker.failRunWithStats(ctx, runID, leaseOwner, runErr, statsRaw)
	}
	tx, err = worker.server.db.Begin(ctx)
	if err != nil {
		return true, err
	}
	defer tx.Rollback(ctx)
	command, err = tx.Exec(ctx, `update seed_crawler_runs set status='completed',stats=$2::jsonb,last_error=case when ($2::jsonb->>'providerFailed')::int>0 then 'partial provider failure' else '' end,
		lease_owner='',lease_expires_at=null,finished_at=now()
		where id=$1 and status='running' and lease_owner=$3 and lease_expires_at>clock_timestamp()`, runID, statsRaw, leaseOwner)
	if err != nil {
		return true, err
	}
	if command.RowsAffected() != 1 {
		return true, errSeedCrawlerLeaseOwnershipLost
	}
	// Queue only failed types, atomically with completion. Each partial
	// retry has strictly fewer categories than its parent.
	if !dryRun && stats["providerFailed"] > 0 {
		if _, err = tx.Exec(ctx, `insert into seed_crawler_runs(dry_run,requested_by,request_receipt,retry_types,next_attempt_at)
 select false,r.requested_by,r.request_receipt,array_agg(t.key order by t.key),max((t.value->>'nextRetryAt')::timestamptz)
 from seed_crawler_runs r cross join lateral jsonb_each(r.type_results) t where r.id=$1 and t.value ? 'failure' group by r.id`, runID); err != nil {
			return true, err
		}
	}
	if _, err = tx.Exec(ctx, `update seed_crawler_configs set last_run_at=now(),
		next_run_at=case when enabled then now()+make_interval(secs=>interval_seconds) else null end where id and exists(select from seed_crawler_runs where id=$1 and not dry_run and retry_types is null)`, runID); err != nil {
		return true, err
	}
	err = tx.Commit(ctx)
	return true, err
}

func (worker *SeedCrawlerWorker) effectiveLeaseDuration() time.Duration {
	if worker.leaseDuration <= 0 {
		return 5 * time.Minute
	}
	return worker.leaseDuration
}

func (worker *SeedCrawlerWorker) effectiveHeartbeatInterval() time.Duration {
	if worker.heartbeatInterval <= 0 {
		return time.Minute
	}
	return worker.heartbeatInterval
}

func (worker *SeedCrawlerWorker) startLeaseHeartbeat(ctx context.Context, runID int64, leaseOwner string) (context.Context, func() error) {
	runContext, cancelRun := context.WithCancel(ctx)
	heartbeatContext, cancelHeartbeat := context.WithCancelCause(ctx)
	done := make(chan error, 1)
	go func() {
		ticker := time.NewTicker(worker.effectiveHeartbeatInterval())
		defer ticker.Stop()
		for {
			select {
			case <-heartbeatContext.Done():
				done <- ctx.Err()
				return
			case <-ticker.C:
				command, err := worker.server.db.Exec(heartbeatContext, `update seed_crawler_runs
					set lease_expires_at=now()+$3::interval
					where id=$1 and status='running' and lease_owner=$2 and lease_expires_at>clock_timestamp()`,
					runID, leaseOwner, worker.effectiveLeaseDuration().String())
				if err == nil && command.RowsAffected() != 1 {
					err = errSeedCrawlerLeaseOwnershipLost
				}
				if err != nil {
					if errors.Is(err, context.Canceled) &&
						errors.Is(context.Cause(heartbeatContext), errSeedCrawlerHeartbeatStopped) && ctx.Err() == nil {
						done <- nil
						return
					}
					cancelRun()
					done <- fmt.Errorf("renew seed crawler lease: %w", err)
					return
				}
			}
		}
	}()
	return runContext, func() error {
		cancelHeartbeat(errSeedCrawlerHeartbeatStopped)
		err := <-done
		cancelRun()
		return err
	}
}

func (worker *SeedCrawlerWorker) failRun(ctx context.Context, runID int64, leaseOwner string, err error) error {
	return worker.failRunWithStats(ctx, runID, leaseOwner, err, []byte(`{}`))
}

func (worker *SeedCrawlerWorker) failRunWithStats(ctx context.Context, runID int64, leaseOwner string, runErr error, stats []byte) error {
	command, err := worker.server.db.Exec(ctx, `with retry as (
 select id,case when coalesce(($2::jsonb->>'providerDeferred')::int,0)>0 and ($2::jsonb->>'providerDeferred')=($2::jsonb->>'providerFailed')
 then greatest(0,attempts-1) else attempts end charged,
 (select max((value->>'nextRetryAt')::timestamptz) from jsonb_each(type_results)) deadline from seed_crawler_runs where id=$1)
 update seed_crawler_runs r set attempts=retry.charged,status=case when retry.charged>=5 then 'failed' else 'pending' end,
 stats=$2::jsonb,last_error=$3,lease_owner='',lease_expires_at=null,next_attempt_at=greatest(retry.deadline,now()+make_interval(secs=>least(3600,(30*power(2,least(retry.charged,6)))::integer))),
 finished_at=case when retry.charged>=5 then now() else null end
 from retry where r.id=retry.id and r.status='running' and r.lease_owner=$4 and r.lease_expires_at>clock_timestamp()`, runID, stats, truncateRunes(runErr.Error(), 2000), leaseOwner)
	if err == nil && command.RowsAffected() != 1 {
		return errSeedCrawlerLeaseOwnershipLost
	}
	return err
}

func (worker *SeedCrawlerWorker) executeRun(ctx context.Context, runID int64, actor security.Claims, dryRun bool) (map[string]int, error) {
	var cfg seedCrawlerRuntimeConfig
	var retryTypes []string
	var enabled, allowPayment bool
	var targets []string
	var balance int64
	err := worker.server.db.QueryRow(ctx, `select c.project_types,c.batch_size,c.daily_limit,c.minimum_downloads,c.ai_daily_token_budget,c.auto_submit_review,
		r.retry_types,c.enabled,c.target_locales,greatest(0,c.ai_daily_token_budget-coalesce(u.used+u.reserved,0)),
		r.request_receipt is null or r.request_receipt->>'paidAllowed'='true'
		from seed_crawler_configs c join seed_crawler_runs r on r.id=$1 left join seed_daily_usage u on u.usage_date=current_date where c.id`, runID).Scan(
		&cfg.ProjectTypes, &cfg.BatchSize, &cfg.DailyLimit, &cfg.MinimumDownloads, &cfg.AIDailyTokenBudget, &cfg.AutoSubmitReview, &retryTypes, &enabled, &targets, &balance, &allowPayment)
	if err != nil {
		return nil, err
	}
	importedToday, _, err := seedCrawlerDraftsToday(ctx, worker.server.db)
	if err != nil {
		return nil, fmt.Errorf("count today's seed crawler imports: %w", err)
	}
	remaining := max(0, cfg.DailyLimit-importedToday)
	stats := map[string]int{
		"discovered": 0, "eligible": 0, "duplicates": 0, "drafts": 0, "submitted": 0, "failed": 0,
		"providerSucceeded": 0, "providerFailed": 0,
	}
	if retryTypes != nil {
		cfg.ProjectTypes = slices.DeleteFunc(cfg.ProjectTypes, func(t string) bool { return !slices.Contains(retryTypes, t) })
		if len(cfg.ProjectTypes) == 0 {
			return stats, nil
		}
	}
	if !dryRun && retryTypes == nil {
		if err = worker.recoverSeedSubmissions(ctx, actor, cfg, stats); err != nil {
			return stats, err
		}
	}
	ai, err := readAIConfigFromSettings(ctx, worker.server.db, worker.server.cfg.SettingsEncryptionKey, worker.server.cfg.SettingsEncryptionKeyPrevious)
	if err != nil {
		return stats, fmt.Errorf("read seed translation policy: %w", err)
	}
	binding, bound := findAITaskModel(ai.TaskModels, aiTaskContentTranslation)
	if !dryRun {
		if (!enabled || !allowPayment) && bound && binding.ModelKey != "" && len(targets) > 0 && cfg.AIDailyTokenBudget > 0 {
			return stats, errAIExecutionPolicy
		}
		if retryTypes == nil {
			if err = worker.recoverLegacySeedTranslations(ctx, actor, cfg, stats); err != nil {
				return stats, err
			}
		}
		if remaining <= 0 {
			return stats, nil
		}
	}
	report := seedDiscoveryReport{Preview: []seedPreview{}, Types: map[string]seedTypeResult{}}
	importCfg, err := worker.server.modImportConfigFromSettings(ctx)
	if err != nil {
		return stats, err
	}
	if err = ensureModImportProviderAvailable(importCfg, "modrinth"); err != nil {
		return stats, err
	}
	client, err := newProviderHTTPClient(time.Duration(importCfg.RequestTimeoutSeconds)*time.Second, importCfg.Modrinth.BaseURL)
	if err != nil {
		return stats, err
	}
	fetchErrors := make([]error, 0, len(cfg.ProjectTypes))
	for _, projectType := range cfg.ProjectTypes {
		if remaining <= 0 && !dryRun {
			break
		}
		var hits []seedModrinthHit
		// Retry work has its own bounded allowance. Deferred languages cannot consume the discovery window.
		if !dryRun && retryTypes == nil {
			rows, e := worker.server.db.Query(ctx, `select payload from seed_crawler_candidates
 where project_type=$1 and downloads>$2 and translation_source is not null and drafted_at is null
 and status in ('candidate','failed') and translation_retry_at<=now()
 order by translation_retry_at,id limit $3`, projectType, cfg.MinimumDownloads, min(max(1, cfg.BatchSize/2), remaining))
			if e != nil {
				return stats, e
			}
			hits, err = pgx.CollectRows(rows, pgx.RowTo[seedModrinthHit])
			if err != nil {
				return stats, err
			}
		}
		fresh, fetchErr := fetchSeedModrinthProjects(ctx, client, importCfg, projectType, cfg.BatchSize, worker.server.db)
		if fetchErr != nil {
			stats["failed"]++
			stats["providerFailed"]++
			result := seedFailureResult(fetchErr)
			if result.Failure == "local_cooldown" {
				stats["providerDeferred"]++
			}
			report.Types[projectType] = result
			fetchErrors = append(fetchErrors, fmt.Errorf("%s: %s", projectType, result.Failure))
		} else {
			stats["providerSucceeded"]++
			stats["discovered"] += len(fresh)
			report.Types[projectType] = seedTypeResult{Count: len(fresh)}
			hits = append(hits, fresh...)
		}
		var preview map[string]seedPreviewInput
		if dryRun {
			preview, err = worker.previewInputs(ctx, hits)
			if err != nil {
				return stats, err
			}
		}
		seen := map[string]bool{}
		for _, hit := range hits {
			if !seedCrawlerDownloadEligible(hit.Downloads, cfg.MinimumDownloads) {
				continue
			}
			if seen[hit.ProjectID] {
				continue
			}
			seen[hit.ProjectID] = true
			stats["eligible"]++
			if dryRun {
				entry, e := worker.previewSeed(preview[hit.ProjectID], hit, projectType, ai, binding, targets, balance, enabled)
				if e != nil {
					return stats, e
				}
				report.Preview = append(report.Preview, entry)
				continue
			}
			if remaining <= 0 {
				break
			}
			candidate, err := worker.upsertSeedCrawlerCandidate(ctx, runID, projectType, hit, remaining > 0)
			if errors.Is(err, errSeedCrawlerLeaseOwnershipLost) {
				return stats, err
			}
			if errors.Is(err, pgx.ErrNoRows) {
				continue
			}
			if err != nil {
				stats["failed"]++
				continue
			}
			if candidate.Status == "draft" || candidate.Status == "submitted" || candidate.Status == "existing" || !candidate.Due {
				stats["duplicates"]++
				continue
			}
			if candidate.Drafted {
				stats["duplicates"]++
				continue
			}
			status, processErr := worker.createSeedDraft(ctx, candidate.ID, actor, projectType, hit, cfg)
			if processErr != nil {
				if errors.Is(processErr, errSeedSlotUnavailable) {
					stats["duplicates"]++
					continue
				}
				if errors.Is(processErr, errSeedCrawlerDailyImportLimit) {
					remaining = 0
					continue
				}
				if errors.Is(processErr, errSeedCrawlerLeaseOwnershipLost) {
					return stats, processErr
				}
				stats["failed"]++
				if updateErr := worker.withOwnedRun(ctx, func(tx pgx.Tx) error {
					_, err := tx.Exec(ctx, `update seed_crawler_candidates set status='failed',last_error=$2,updated_at=now(),
					submission_retry_at=now()+interval '5 minutes',translation_retry_at=`+seedNextLanguageSQL+` where id=$1 and status not in ('draft','submitted','existing','draft_unavailable')`, candidate.ID, truncateRunes(processErr.Error(), 2000))
					return err
				}); updateErr != nil {
					return stats, errors.Join(processErr, fmt.Errorf("record failed seed crawler candidate %d: %w", candidate.ID, updateErr))
				}
				continue
			}
			switch status {
			case "draft":
				stats["drafts"]++
			case "submitted":
				stats["submitted"]++
			case "duplicates":
				stats["duplicates"]++
			case "draft_unavailable":
				stats["unavailableDrafts"]++
			}
			if !candidate.Drafted && (status == "draft" || status == "submitted") {
				remaining--
			}
		}
	}
	if err = worker.saveSeedReport(ctx, runID, report); err != nil {
		return stats, err
	}
	if stats["providerSucceeded"] == 0 && stats["providerFailed"] > 0 {
		return stats, fmt.Errorf("all seed crawler provider categories failed: %w", errors.Join(fetchErrors...))
	}
	return stats, nil
}

type seedCrawlerCandidateState struct {
	ID      int64
	Status  string
	Drafted bool
	Due     bool
}

func (worker *SeedCrawlerWorker) upsertSeedCrawlerCandidate(ctx context.Context, runID int64, projectType string, hit seedModrinthHit, allowNew bool) (seedCrawlerCandidateState, error) {
	var candidate seedCrawlerCandidateState
	payload, err := json.Marshal(hit)
	if err != nil {
		return candidate, fmt.Errorf("encode seed crawler candidate: %w", err)
	}
	lease, _ := ctx.Value(seedCrawlerRunLeaseContextKey{}).(seedCrawlerRunLease)
	if runID != lease.ID {
		return candidate, errSeedCrawlerLeaseOwnershipLost
	}
	err = worker.withOwnedRun(ctx, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `insert into seed_crawler_candidates(first_seen_run_id,last_seen_run_id,external_project_id,project_type,downloads,payload)
		select $1,$1,$2,$3,$4,$5::jsonb where $6 or exists (
			select 1 from seed_crawler_candidates where external_project_id=$2 and project_type=$3
			and drafted_at is not null and status in ('failed','submitting','draft_unavailable'))
		on conflict(external_project_id) do update set last_seen_run_id=excluded.last_seen_run_id,
		downloads=excluded.downloads,payload=case when seed_crawler_candidates.translation_source is null and seed_crawler_candidates.drafted_at is null then excluded.payload else seed_crawler_candidates.payload end,updated_at=now()
 where seed_crawler_candidates.project_type=excluded.project_type
		returning id,status,drafted_at is not null,translation_source is null or (drafted_at is null and translation_retry_at<=now())`,
			runID, hit.ProjectID, projectType, hit.Downloads, payload, allowNew).Scan(&candidate.ID, &candidate.Status, &candidate.Drafted, &candidate.Due)
	})
	return candidate, err
}

type seedModrinthHit struct {
	ProjectID   string `json:"projectId"`
	Slug        string `json:"slug"`
	Title       string `json:"title"`
	Description string `json:"description"`
	Downloads   int64  `json:"downloads"`
}

type seedModrinthSearchResponse struct {
	Hits []struct {
		ProjectID   string `json:"project_id"`
		Slug        string `json:"slug"`
		Title       string `json:"title"`
		Description string `json:"description"`
		Downloads   int64  `json:"downloads"`
	} `json:"hits"`
	TotalHits int `json:"total_hits"`
}

func fetchSeedModrinthProjects(ctx context.Context, client *http.Client, cfg modImportConfig, projectType string, limit int, pools ...*pgxpool.Pool) ([]seedModrinthHit, error) {
	providerType := map[string]string{"mod": "mod", "plugin": "plugin", "shader_pack": "shader", "resource_pack": "resourcepack"}[projectType]
	if providerType == "" {
		return nil, errors.New("unsupported seed project type")
	}
	if limit < 1 {
		return nil, nil
	}
	headers := providerCredentialHeaders(cfg.UserAgent, "modrinth", cfg.Modrinth.BaseURL, bearerAuthorization(cfg.Modrinth.Token), "")
	var db *pgxpool.Pool
	if len(pools) > 0 {
		db = pools[0]
	}
	probe, err := seedSearchProbe(ctx, db, client, cfg, providerType, headers)
	if err != nil {
		return nil, err
	}
	if probe.TotalHits < 1 {
		return nil, nil
	}
	limit = min(limit, probe.TotalHits)
	offset, err := randomSeedCrawlerOffset(probe.TotalHits, limit)
	if err != nil {
		return nil, fmt.Errorf("select random Modrinth candidates: %w", err)
	}
	response := probe
	if limit != 1 || offset != 0 || len(probe.Hits) == 0 {
		response = seedModrinthSearchResponse{}
		if err = seedSearchPage(ctx, db, client, cfg, providerType, limit, offset, headers, &response); err != nil {
			return nil, err
		}
	}
	hits := response.Hits[:min(limit, len(response.Hits))]
	result := make([]seedModrinthHit, 0, len(hits))
	for _, hit := range hits {
		if !seedIdentifier.MatchString(hit.ProjectID) || !seedIdentifier.MatchString(hit.Slug) {
			return nil, errors.New("invalid provider project identity")
		}
		result = append(result, seedModrinthHit{ProjectID: hit.ProjectID, Slug: hit.Slug, Title: hit.Title, Description: hit.Description, Downloads: hit.Downloads})
	}
	return result, nil
}

func seedModrinthSearchURL(baseURL, providerType string, limit, offset int) string {
	endpoint, _ := url.Parse(strings.TrimRight(baseURL, "/") + "/search")
	query := endpoint.Query()
	query.Set("limit", fmt.Sprint(limit))
	query.Set("offset", fmt.Sprint(offset))
	query.Set("index", "downloads")
	facets, _ := json.Marshal([][]string{{"project_type:" + providerType}})
	query.Set("facets", string(facets))
	endpoint.RawQuery = query.Encode()
	return endpoint.String()
}

func seedCrawlerDownloadEligible(downloads, minimum int64) bool {
	return downloads > minimum
}

func randomSeedCrawlerOffset(total, limit int) (int, error) {
	maximum := total - limit
	if maximum <= 0 {
		return 0, nil
	}
	value, err := cryptorand.Int(cryptorand.Reader, big.NewInt(int64(maximum+1)))
	if err != nil {
		return 0, err
	}
	return int(value.Int64()), nil
}

func seedModrinthURL(projectType, slug string) string {
	section := map[string]string{"mod": "mod", "plugin": "plugin", "shader_pack": "shader", "resource_pack": "resourcepack"}[projectType]
	return "https://modrinth.com/" + section + "/" + slug
}

func seedCrawlerProjectExists(ctx context.Context, query databaseQuery, projectType, externalID string) (bool, error) {
	var exists bool
	err := query.QueryRow(ctx, `select exists (
		select 1 from project_external_sources source join public_routes route on route.id=source.project_route_id
		where source.source_type='modrinth' and source.external_project_id=$2 and route.entity_type=$1)
		or case when $1='mod' then exists(select 1 from mods where modrinth_project_id=$2)
		else exists(select 1 from simple_projects where project_type=$1 and modrinth_project_id=$2) end`,
		projectType, externalID).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("check existing seed crawler project: %w", err)
	}
	return exists, nil
}

func (worker *SeedCrawlerWorker) createSeedDraft(ctx context.Context, candidateID int64, actor security.Claims, projectType string, hit seedModrinthHit, cfg seedCrawlerRuntimeConfig) (status string, resultErr error) {
	exists, err := seedCrawlerProjectExists(ctx, worker.server.db, projectType, hit.ProjectID)
	if err != nil {
		return "", err
	}
	if exists {
		if err = worker.withOwnedRun(ctx, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `update seed_crawler_candidates set status='existing',last_error='',updated_at=now() where id=$1 and status not in ('draft','submitted')`, candidateID)
			return err
		}); err != nil {
			return "", fmt.Errorf("record existing seed crawler candidate: %w", err)
		}
		return "duplicates", nil
	}
	lease, _ := ctx.Value(seedCrawlerRunLeaseContextKey{}).(seedCrawlerRunLease)
	if err = worker.reserveSeedDraftSlot(ctx, candidateID, actor.Subject); err != nil {
		return "", err
	}
	defer func() {
		release, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_, releaseErr := worker.server.db.Exec(release, `update seed_crawler_candidates set processing_run_id=null,processing_owner=null,processing_day=null
			where id=$1 and processing_run_id=$2 and processing_owner=$3`, candidateID, lease.ID, lease.Owner)
		if releaseErr != nil {
			resultErr = errors.Join(resultErr, fmt.Errorf("release seed draft slot: %w", releaseErr))
		}
	}()
	sourceURL := seedModrinthURL(projectType, hit.Slug)
	result, err := worker.seedDraftImportSource(ctx, candidateID, actor.Subject, projectType, sourceURL)
	if errors.Is(err, pgx.ErrNoRows) {
		return "duplicates", nil
	}
	if err != nil {
		return "", err
	}
	return worker.stageTranslatedSeedDraft(ctx, candidateID, actor, projectType, hit, cfg, sourceURL, result)
}

func (worker *SeedCrawlerWorker) reserveSeedDraftSlot(ctx context.Context, id, actorID int64) error {
	lease, _ := ctx.Value(seedCrawlerRunLeaseContextKey{}).(seedCrawlerRunLease)
	return pgx.BeginFunc(ctx, worker.server.db, func(tx pgx.Tx) error {
		if err := authorizeSeedDraftStageTx(ctx, tx, actorID); err != nil {
			return err
		}
		var limit, used int
		if err := tx.QueryRow(ctx, `select daily_limit from seed_crawler_configs where id for no key update`).Scan(&limit); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `select count(*) from seed_crawler_candidates c left join seed_crawler_runs r on r.id=c.processing_run_id
			where c.drafted_at>=current_date or (c.drafted_at is null and c.id<>$1 and c.processing_day=current_date
			and r.status='running' and r.lease_owner=c.processing_owner and r.lease_expires_at>clock_timestamp())`, id).Scan(&used); err != nil {
			return err
		}
		if used >= limit {
			return errSeedCrawlerDailyImportLimit
		}
		tag, err := tx.Exec(ctx, `update seed_crawler_candidates c set processing_run_id=$2,processing_owner=$3,processing_day=current_date
			where c.id=$1 and c.drafted_at is null and not exists(select 1 from seed_crawler_runs r where r.id=c.processing_run_id
			and r.status='running' and r.lease_owner=c.processing_owner and c.processing_day=current_date and r.lease_expires_at>clock_timestamp())`, id, lease.ID, lease.Owner)
		if err == nil && tag.RowsAffected() == 0 {
			return errSeedSlotUnavailable
		}
		return err
	})
}

func (worker *SeedCrawlerWorker) seedDraftImportSource(ctx context.Context, candidateID, actorID int64, projectType, sourceURL string) ([]byte, error) {
	var result []byte
	if err := worker.server.db.QueryRow(ctx, `select translation_source from seed_crawler_candidates where id=$1 and drafted_at is null and status in ('candidate','failed')`, candidateID).Scan(&result); err != nil {
		return nil, err
	}
	if len(result) != 0 {
		return result, nil
	}
	var jobID string
	err := worker.withOwnedRun(ctx, func(tx pgx.Tx) error {
		job, _, err := reserveMetadataImport(ctx, tx, actorID, projectType, "modrinth", sourceURL)
		jobID = job.ID
		return err
	})
	if err != nil {
		return nil, err
	}
	if err = worker.server.runModMetadataImport(context.WithValue(ctx, seedProviderPoolKey{}, worker.server.db), jobID); err != nil {
		return nil, err
	}
	var status string
	var importError string
	err = worker.server.db.QueryRow(ctx, `select status,coalesce(result,'{}'::jsonb),error from mod_metadata_import_jobs where public_id=$1`, jobID).Scan(&status, &result, &importError)
	if err != nil {
		return nil, fmt.Errorf("read seed crawler import result: %w", err)
	}
	if status != "completed" {
		if importError == "" {
			importError = "metadata import did not complete"
		}
		return nil, errors.New(importError)
	}
	// Pin the source snapshot before incurring translation costs. A new owner
	// resumes the same work even if upstream metadata has since changed.
	err = worker.withOwnedRun(ctx, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `update seed_crawler_candidates
		set translation_source=coalesce(translation_source,$2::jsonb),translation_retry_at=now()+interval '5 minutes'
		where id=$1 and drafted_at is null and status in ('candidate','failed') returning translation_source`, candidateID, result).Scan(&result)
	})
	return result, err
}

func (worker *SeedCrawlerWorker) stageTranslatedSeedDraft(ctx context.Context, candidateID int64, actor security.Claims,
	projectType string, hit seedModrinthHit, cfg seedCrawlerRuntimeConfig, sourceURL string, result []byte) (string, error) {
	var payload map[string]any
	if json.Unmarshal(result, &payload) != nil {
		return "", errors.New("metadata importer returned invalid draft JSON")
	}
	translations, translateErr := worker.translateSeedDraft(ctx, candidateID, result, cfg.AIDailyTokenBudget)
	if translateErr != nil {
		return "", translateErr
	}
	localizedResult, err := applySeedDraftTranslations(projectType, result, translations)
	if err != nil {
		return "", fmt.Errorf("apply seed crawler translations: %w", err)
	}
	if err = json.Unmarshal(localizedResult, &payload); err != nil {
		return "", fmt.Errorf("decode localized seed crawler draft: %w", err)
	}
	payload["importOrigin"] = "seed_crawler_import"
	payload["externalProjectId"] = hit.ProjectID
	finalPayload, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("encode seed crawler draft: %w", err)
	}
	editURL := "/" + strings.ReplaceAll(projectType, "_pack", "s") + "/new"
	if projectType == "mod" {
		editURL = "/mods/new"
	} else if projectType == "plugin" {
		editURL = "/plugins/new"
	} else if projectType == "shader_pack" {
		editURL = "/shaders/new"
	} else if projectType == "resource_pack" {
		editURL = "/resource-packs/new"
	}
	tx, err := worker.server.db.Begin(ctx)
	if err != nil {
		return "", fmt.Errorf("begin seed crawler draft stage: %w", err)
	}
	defer tx.Rollback(ctx)
	nextStatus, err := prepareSeedDraftStageTx(ctx, tx, candidateID, actor.Subject, cfg.AutoSubmitReview)
	if err != nil || nextStatus == "duplicates" {
		return nextStatus, err
	}
	var draftID string
	err = tx.QueryRow(ctx, `insert into user_drafts(user_id,draft_key,project_key,project_title,kind,title,edit_url,payload,expires_at)
		values($1,$2,$3,$4,'seed_crawler_import',$4,$5,$6::jsonb,now()+interval '3 years')
		on conflict(user_id,draft_key) where submitted_at is null do nothing returning public_id`,
		actor.Subject, "seed-crawler:"+hit.ProjectID, projectType+":"+hit.ProjectID, hit.Title, editURL, finalPayload).Scan(&draftID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", errors.New("existing draft is not bound to this seed candidate")
	}
	if err != nil {
		return "", fmt.Errorf("save seed crawler draft stage: %w", err)
	}
	sourceLocale, _, err := seedDraftTranslationSource(result)
	if err != nil {
		return "", err
	}
	generated := generatedSeedTranslations(translations)
	if _, err = tx.Exec(ctx, `update seed_crawler_candidates set bound_draft_id=$2,generated_source_locale=$3,generated_translations=$4,payload=$5 where id=$1`, candidateID, draftID, sourceLocale, generated, hit); err != nil {
		return "", err
	}
	if err = tx.Commit(ctx); err != nil {
		return "", fmt.Errorf("commit seed crawler draft stage: %w", err)
	}
	if !cfg.AutoSubmitReview {
		return nextStatus, nil
	}
	if _, err = worker.submitSeedDraft(ctx, candidateID, draftID, actor, projectType, hit.ProjectID, sourceURL, localizedResult); err != nil {
		return "", err
	}
	return "submitted", nil
}

// A submitted project's source binding and its saved draft are finalized in
// submitSeedDraft. Retrying that boundary needs neither fresh metadata nor AI.
func (worker *SeedCrawlerWorker) resumeSeedDraft(ctx context.Context, candidateID int64, actor security.Claims, projectType string, hit seedModrinthHit, autoSubmit bool) (string, error) {
	tx, err := worker.server.db.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback(ctx)
	if err = authorizeSeedDraftStageTx(ctx, tx, actor.Subject); err != nil {
		return "", err
	}
	var currentStatus string
	err = tx.QueryRow(ctx, `select status from seed_crawler_candidates where id=$1 and drafted_at is not null for update`,
		candidateID).Scan(&currentStatus)
	if err != nil {
		return "", fmt.Errorf("lock previously drafted candidate: %w", err)
	}
	switch currentStatus {
	case "draft", "submitted", "existing":
		return "duplicates", nil
	}
	exists, err := seedCrawlerProjectExists(ctx, tx, projectType, hit.ProjectID)
	if err != nil {
		return "", err
	}
	var draftID string
	var payload []byte
	nextStatus := seedDraftStatus(autoSubmit)
	message := ""
	if exists {
		nextStatus = "existing"
	} else {
		err = tx.QueryRow(ctx, `select public_id,payload-'importOrigin'-'externalProjectId' from user_drafts
			where user_id=$1 and draft_key=$2 and kind='seed_crawler_import' and public_id=(select bound_draft_id from seed_crawler_candidates where id=$3)
			and project_key=$4 and payload->>'externalProjectId'=$5 and payload->>'importOrigin'='seed_crawler_import' and submitted_at is null and expires_at>now() for update`, actor.Subject, "seed-crawler:"+hit.ProjectID, candidateID, projectType+":"+hit.ProjectID, hit.ProjectID).Scan(&draftID, &payload)
		if errors.Is(err, pgx.ErrNoRows) {
			if currentStatus == "draft_unavailable" {
				return "duplicates", nil
			}
			nextStatus = "draft_unavailable"
			message = "saved draft is no longer active; restore it or link the project before retrying"
		} else if err != nil {
			return "", fmt.Errorf("read staged crawler draft: %w", err)
		}
	}
	if _, err = tx.Exec(ctx, `update seed_crawler_candidates set status=$2,last_error=$3,updated_at=now() where id=$1`,
		candidateID, nextStatus, message); err != nil {
		return "", err
	}
	if err = tx.Commit(ctx); err != nil {
		return "", err
	}
	switch nextStatus {
	case "existing":
		return "duplicates", nil
	case "draft_unavailable", "draft":
		return nextStatus, nil
	}
	if _, err = worker.submitSeedDraft(ctx, candidateID, draftID, actor, projectType, hit.ProjectID, seedModrinthURL(projectType, hit.Slug), payload); err != nil {
		return "", err
	}
	return "submitted", nil
}

const seedCrawlerDraftsTodaySQL = `select count(*),statement_timestamp() from seed_crawler_candidates
	where drafted_at>=date_trunc('day',statement_timestamp()) and drafted_at<date_trunc('day',statement_timestamp())+interval '1 day'`

func seedCrawlerDraftsToday(ctx context.Context, query databaseQuery) (int, time.Time, error) {
	var count int
	var at time.Time
	err := query.QueryRow(ctx, seedCrawlerDraftsTodaySQL).Scan(&count, &at)
	return count, at, err
}

func authorizeSeedDraftStageTx(ctx context.Context, tx pgx.Tx, actorID int64) error {
	if err := lockSeedCrawlerRunLeaseTx(ctx, tx, actorID); err != nil {
		return err
	}
	_, err := authorizeAutomationProject(ctx, tx, actorID, "", true, false)
	return err
}

func seedDraftStatus(autoSubmit bool) string {
	if autoSubmit {
		return "submitting"
	}
	return "draft"
}

func prepareSeedDraftStageTx(ctx context.Context, tx pgx.Tx, candidateID, actorID int64, autoSubmit bool) (string, error) {
	if err := authorizeSeedDraftStageTx(ctx, tx, actorID); err != nil {
		return "", err
	}
	nextStatus := seedDraftStatus(autoSubmit)
	staged, err := stageSeedCrawlerCandidateTx(ctx, tx, candidateID, nextStatus)
	if err != nil {
		return "", err
	}
	if !staged {
		return "duplicates", nil
	}
	return nextStatus, nil
}

// The singleton config lock serializes the daily limit across instances. The
// caller commits the first-draft date and the corresponding draft together.
func stageSeedCrawlerCandidateTx(ctx context.Context, tx pgx.Tx, candidateID int64, nextStatus string) (bool, error) {
	var limit int
	if err := tx.QueryRow(ctx, `select daily_limit from seed_crawler_configs where id for no key update`).Scan(&limit); err != nil {
		return false, fmt.Errorf("lock seed crawler daily limit: %w", err)
	}
	var status string
	var previouslyDrafted bool
	if err := tx.QueryRow(ctx, `select status,drafted_at is not null from seed_crawler_candidates where id=$1 for update`, candidateID).Scan(&status, &previouslyDrafted); err != nil {
		return false, fmt.Errorf("lock seed crawler candidate: %w", err)
	}
	switch status {
	case "draft", "submitted", "existing":
		return false, nil
	}
	// A peer may have staged the draft while this instance fetched metadata.
	// Only the resume path can use a previously charged candidate's saved input.
	if previouslyDrafted {
		return false, nil
	}
	used, at, err := seedCrawlerDraftsToday(ctx, tx)
	if err != nil {
		return false, fmt.Errorf("count daily seed crawler drafts: %w", err)
	}
	if used >= limit {
		return false, errSeedCrawlerDailyImportLimit
	}
	_, err = tx.Exec(ctx, `update seed_crawler_candidates set status=$2,last_error='',updated_at=now(),
		drafted_at=$3,translation_source=null where id=$1`, candidateID, nextStatus, at)
	if err != nil {
		return false, fmt.Errorf("record seed crawler draft stage: %w", err)
	}
	return true, nil
}

func (worker *SeedCrawlerWorker) translateSeedDraft(ctx context.Context, candidateID int64, raw []byte, budget int64) (map[string]any, error) {
	sourceLocale, items, err := seedDraftTranslationSource(raw)
	if err != nil {
		return nil, err
	}
	translations := map[string]any{sourceLocale: map[string]any{"source": true}}
	var draft struct {
		Localizations []seedDraftLocalizationSource `json:"localizations"`
	}
	if err = json.Unmarshal(raw, &draft); err != nil {
		return nil, err
	}
	for _, saved := range draft.Localizations {
		if locale := normalizeContentLocale(saved.Locale); locale != "" && strings.TrimSpace(saved.Name) != "" {
			translations[locale] = map[string]any{"source": true}
		}
	}
	encoded, err := json.Marshal(struct {
		Locale string
		Items  []map[string]string
	}{sourceLocale, items})
	if err != nil {
		return nil, err
	}
	aiCfg, err := readAIConfigFromSettings(ctx, worker.server.db, worker.server.cfg.SettingsEncryptionKey, worker.server.cfg.SettingsEncryptionKeyPrevious)
	if err != nil {
		return nil, fmt.Errorf("read translation policy: %w", err)
	}
	var targets []string
	if err = worker.server.db.QueryRow(ctx, `select target_locales from seed_crawler_configs where id`).Scan(&targets); err != nil {
		return nil, err
	}
	if aiCfg.Translation.Glossary != "" {
		encoded = append(encoded, []byte(glossaryFingerprint(aiCfg.Translation.Glossary))...)
	}
	hash := fmt.Sprintf("%x", sha256.Sum256(encoded))
	rows, err := worker.server.db.Query(ctx, `select locale,case when source_hash=$2 then translation_result end from seed_crawler_translation_tasks
		where candidate_id=$1`, candidateID, hash)
	if err != nil {
		return nil, err
	}
	priorWork := false
	for rows.Next() {
		priorWork = true
		var locale string
		var result map[string]string
		if err = rows.Scan(&locale, &result); err != nil {
			rows.Close()
			return nil, err
		}
		if result != nil && translations[locale] == nil && slices.Contains(targets, locale) {
			translations[locale] = result
		}
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return nil, err
	}
	locales := make([]string, 0, len(supportedEditableContentLocales)-1)
	for _, locale := range targets {
		if _, done := translations[locale]; !done {
			locales = append(locales, locale)
		}
	}
	if len(locales) == 0 {
		return translations, nil
	}
	binding, ok := findAITaskModel(aiCfg.TaskModels, aiTaskContentTranslation)
	if budget <= 0 || !ok || strings.TrimSpace(binding.ModelKey) == "" {
		if priorWork {
			return nil, errors.New("seed crawler translation is waiting for a configured model and budget")
		}
		return translations, nil
	}
	providerCode, modelID, ok := strings.Cut(binding.ModelKey, "/")
	if !ok {
		return nil, errors.New("seed crawler translation model binding is invalid")
	}
	aiWorker := NewAIWorker(worker.server.db, nil, worker.server.cfg.SettingsEncryptionKey, worker.server.cfg.SettingsEncryptionKeyPrevious)
	for _, locale := range locales {
		data := map[string]any{"sourceLocale": sourceLocale, "targetLocale": locale, "items": items}
		freezeTranslationGlossary(data, aiCfg.Translation.Glossary)
		payload, err := json.Marshal(data)
		if err != nil {
			return nil, fmt.Errorf("encode seed crawler translation %s: %w", locale, err)
		}
		prepared, err := aiWorker.prepareTask(ctx, aiTaskContentTranslation, providerCode, modelID, payload)
		if err != nil {
			return nil, fmt.Errorf("prepare seed crawler translation %s: %w", locale, err)
		}
		reservation, allowed, err := worker.reserveSeedTranslationBudget(
			ctx, candidateID, locale, hash, budget, prepared.reservationTokens,
		)
		if err != nil {
			return nil, fmt.Errorf("reserve seed crawler translation budget for %s: %w", locale, err)
		}
		if !allowed {
			if reservation.result != nil {
				translations[locale] = reservation.result
			}
			continue
		}
		result, usage, err := aiWorker.executePreparedTask(context.WithValue(ctx, seedPaidRequestKey{}, reservation), prepared)
		if err != nil {
			if settleErr := worker.settleSeedTranslationBudget(ctx, reservation, "failed", usage, err.Error(), nil); settleErr != nil {
				return nil, errors.Join(err, fmt.Errorf("settle failed seed crawler translation %s: %w", locale, settleErr))
			}
			continue
		}
		translated, validationErr := validateSeedDraftTranslationResult(result, items)
		if validationErr != nil {
			if settleErr := worker.settleSeedTranslationBudget(ctx, reservation, "failed", usage, validationErr.Error(), nil); settleErr != nil {
				return nil, errors.Join(validationErr, fmt.Errorf("settle invalid seed crawler translation %s: %w", locale, settleErr))
			}
			continue
		}
		if err = worker.settleSeedTranslationBudget(ctx, reservation, "completed", usage, "", translated); err != nil {
			return nil, fmt.Errorf("complete seed crawler translation %s: %w", locale, err)
		}
		translations[locale] = translated
	}
	for _, locale := range locales {
		if _, done := translations[locale]; !done {
			return nil, fmt.Errorf("seed crawler translation pending for %s", locale)
		}
	}
	return translations, nil
}

type seedPaidRequestKey struct{}

type seedTranslationBudgetReservation struct {
	candidateID    int64
	locale         string
	usageDate      time.Time
	reservedTokens int64
	sourceHash     string
	attempt        int
	result         map[string]string
}

func (worker *SeedCrawlerWorker) reserveSeedTranslationBudget(
	ctx context.Context,
	candidateID int64,
	locale, sourceHash string,
	budget int64,
	requestedTokens int64,
) (seedTranslationBudgetReservation, bool, error) {
	if worker == nil || worker.server == nil || worker.server.db == nil {
		return seedTranslationBudgetReservation{}, false, errors.New("seed crawler translation budget database is unavailable")
	}
	if candidateID <= 0 || strings.TrimSpace(locale) == "" || budget <= 0 || requestedTokens <= 0 {
		return seedTranslationBudgetReservation{}, false, nil
	}
	tx, err := worker.server.db.Begin(ctx)
	if err != nil {
		return seedTranslationBudgetReservation{}, false, fmt.Errorf("begin seed crawler translation budget reservation: %w", err)
	}
	defer tx.Rollback(ctx)
	actorID, err := seedRunActorTx(ctx, tx)
	if err != nil {
		return seedTranslationBudgetReservation{}, false, err
	}
	if _, err = authorizeAutomationProject(ctx, tx, actorID, "", true, false); err != nil {
		return seedTranslationBudgetReservation{}, false, err
	}
	var enabled bool
	if err = tx.QueryRow(ctx, `select enabled and $1=any(target_locales),ai_daily_token_budget from seed_crawler_configs where id for share`, locale).Scan(&enabled, &budget); err != nil {
		return seedTranslationBudgetReservation{}, false, err
	}
	if !enabled || budget <= 0 {
		return seedTranslationBudgetReservation{}, false, errAIExecutionPolicy
	}
	var usageDate time.Time
	if err = tx.QueryRow(ctx, `select current_date`).Scan(&usageDate); err != nil {
		return seedTranslationBudgetReservation{}, false, fmt.Errorf("read seed crawler translation budget date: %w", err)
	}
	if _, err = tx.Exec(ctx, `select pg_advisory_xact_lock(hashtextextended('seed-crawler-ai-budget:'||$1::date::text,0))`, usageDate); err != nil {
		return seedTranslationBudgetReservation{}, false, fmt.Errorf("lock seed crawler translation budget: %w", err)
	}
	// The date lock serializes admission, settlement and the maintenance
	// reconciler. Only check expired reservations on pressure or same-key reuse.
	if _, err = tx.Exec(ctx, `insert into seed_daily_usage(usage_date) values($1) on conflict do nothing`, usageDate); err != nil {
		return seedTranslationBudgetReservation{}, false, err
	}
	var used int64
	if err = tx.QueryRow(ctx, `select used+reserved from seed_daily_usage where usage_date=$1 for update`, usageDate).Scan(&used); err != nil {
		return seedTranslationBudgetReservation{}, false, err
	}
	if used > budget-requestedTokens {
		released, e := releaseExpiredSeedReservations(ctx, tx, usageDate)
		if e != nil {
			return seedTranslationBudgetReservation{}, false, e
		}
		used -= released
	}
	reservation := seedTranslationBudgetReservation{
		candidateID: candidateID, locale: locale, sourceHash: sourceHash, usageDate: usageDate, reservedTokens: requestedTokens,
	}
	// Register pending work even when the daily budget is exhausted. The
	// candidate can resume on a later run without staging an incomplete draft.
	if _, err = tx.Exec(ctx, `insert into seed_crawler_translation_tasks(candidate_id,locale,source_hash)
		values($1,$2,$3) on conflict(candidate_id,locale) do nothing`, candidateID, locale, sourceHash); err != nil {
		return reservation, false, err
	}
	var existingHash string
	var running, due, paid bool
	var abandoned int64
	err = tx.QueryRow(ctx, `select source_hash,translation_result,status='running',retry_at<=now(),status in ('running','failed') and paid_attempt=attempts and paid_attempt>0,case when usage_date=current_date then attempt_reserved_tokens else 0 end
		from seed_crawler_translation_tasks where candidate_id=$1 and locale=$2 for update`, candidateID, locale).
		Scan(&existingHash, &reservation.result, &running, &due, &paid, &abandoned)
	if err != nil {
		return reservation, false, err
	}
	if existingHash == sourceHash && reservation.result != nil {
		return reservation, false, nil
	}
	reservation.result = nil
	if !due && (running || existingHash == sourceHash) {
		return reservation, false, nil
	}
	if paid {
		return reservation, false, tx.Commit(ctx)
	}
	if running && abandoned > 0 {
		if _, err = tx.Exec(ctx, `update seed_crawler_translation_tasks set status='pending',quota_reserved_tokens=quota_reserved_tokens-attempt_reserved_tokens,attempt_reserved_tokens=0 where candidate_id=$1 and locale=$2`, candidateID, locale); err != nil {
			return reservation, false, err
		}
		if _, err = tx.Exec(ctx, `update seed_daily_usage set reserved=reserved-$2 where usage_date=$1`, usageDate, abandoned); err != nil {
			return reservation, false, err
		}
		used -= abandoned
	}
	if requestedTokens > budget || used > budget-requestedTokens {
		if _, err = tx.Exec(ctx, `update seed_crawler_translation_tasks set status='pending',failure_kind='quota',estimated_tokens=$3 where candidate_id=$1 and locale=$2`, candidateID, locale, requestedTokens); err != nil {
			return reservation, false, err
		}
		return reservation, false, tx.Commit(ctx)
	}
	if _, err = tx.Exec(ctx, `update seed_daily_usage set reserved=reserved+$2 where usage_date=$1`, usageDate, requestedTokens); err != nil {
		return reservation, false, err
	}
	err = tx.QueryRow(ctx, `update seed_crawler_translation_tasks set status='running',attempts=attempts+1,
		input_tokens=case when usage_date=$3 then input_tokens else 0 end,
		output_tokens=case when usage_date=$3 then output_tokens else 0 end,
		usage_date=$3,quota_reserved_tokens=case when usage_date=$3 then quota_reserved_tokens else 0 end+$4,attempt_reserved_tokens=$4,
		source_hash=$5,translation_result=null,estimated_tokens=$4,failure_kind='',retry_at=now()+interval '15 minutes',last_error='',updated_at=now() where candidate_id=$1 and locale=$2 returning attempts`,
		candidateID, locale, usageDate, requestedTokens, sourceHash).Scan(&reservation.attempt)
	if err != nil {
		return reservation, false, fmt.Errorf("store seed crawler translation reservation: %w", err)
	}
	if err = tx.Commit(ctx); err != nil {
		return reservation, false, fmt.Errorf("commit seed crawler translation budget reservation: %w", err)
	}
	return reservation, true, nil
}

func (worker *SeedCrawlerWorker) settleSeedTranslationBudget(
	ctx context.Context,
	reservation seedTranslationBudgetReservation,
	status string,
	usage aiTaskUsage,
	lastError string,
	result map[string]string,
) error {
	if worker == nil || worker.server == nil || worker.server.db == nil {
		return errors.New("seed crawler translation budget database is unavailable")
	}
	if status != "completed" && status != "failed" || (status == "completed") != (result != nil) {
		return errors.New("seed crawler translation settlement status is invalid")
	}
	if reservation.candidateID <= 0 || reservation.locale == "" || reservation.usageDate.IsZero() || reservation.reservedTokens <= 0 {
		return errors.New("seed crawler translation reservation is invalid")
	}
	if usage.InputTokens < 0 || usage.OutputTokens < 0 || usage.InputTokens > math.MaxInt64-usage.OutputTokens {
		return errors.New("AI provider returned invalid token usage")
	}
	actualTokens := usage.InputTokens + usage.OutputTokens
	if actualTokens > reservation.reservedTokens {
		return fmt.Errorf("AI provider usage %d exceeded the reserved %d tokens", actualTokens, reservation.reservedTokens)
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	remainingReservation := int64(0)
	if !usage.complete() {
		// A response can omit usage, and a transport failure can occur after the
		// provider accepted and billed the request. Retaining the full bound is
		// the only settlement that keeps the configured daily limit hard.
		remainingReservation = reservation.reservedTokens
	}
	tx, err := worker.server.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin seed crawler translation budget settlement: %w", err)
	}
	defer tx.Rollback(ctx)
	if _, err = tx.Exec(ctx, `select pg_advisory_xact_lock(hashtextextended('seed-crawler-ai-budget:'||$1::date::text,0))`, reservation.usageDate); err != nil {
		return fmt.Errorf("lock seed crawler translation budget settlement: %w", err)
	}
	var paid bool
	err = tx.QueryRow(ctx, `update seed_crawler_translation_tasks set status=$5,input_tokens=input_tokens+$6,output_tokens=output_tokens+$7,
		quota_reserved_tokens=quota_reserved_tokens-$4+case when paid_attempt=attempts then $9 else 0 end,attempt_reserved_tokens=0,last_error=$8,translation_result=$10,
		failure_kind=case when $5='completed' then '' when paid_attempt=attempts and $9::bigint>0 then 'usage_unknown' when paid_attempt=attempts then 'paid_failure' else 'unsent' end,
 retry_at=case when $5='failed' and paid_attempt=attempts then 'infinity'::timestamptz when $5='failed' then now()+interval '5 minutes' else now() end,updated_at=now()
		where candidate_id=$1 and locale=$2 and usage_date=$3 and status='running'
			and attempt_reserved_tokens=$4 and quota_reserved_tokens>=$4 and source_hash=$11 and attempts=$12 returning paid_attempt=attempts`,
		reservation.candidateID, reservation.locale, reservation.usageDate, reservation.reservedTokens,
		status, usage.InputTokens, usage.OutputTokens, truncateRunes(lastError, 1000), remainingReservation,
		result, reservation.sourceHash, reservation.attempt).Scan(&paid)
	if err != nil {
		return fmt.Errorf("store seed crawler translation budget settlement: %w", err)
	}
	release := reservation.reservedTokens
	if paid {
		release -= remainingReservation
	}
	tag, err := tx.Exec(ctx, `update seed_daily_usage set used=used+$2,reserved=reserved-$3 where usage_date=$1`, reservation.usageDate, actualTokens, release)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return errors.New("seed crawler daily counter unavailable")
	}
	if err = tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit seed crawler translation budget settlement: %w", err)
	}
	return nil
}

type seedDraftLocalizationSource struct {
	Locale          string `json:"locale"`
	Name            string `json:"name"`
	Summary         string `json:"summary"`
	ContentMarkdown string `json:"contentMarkdown"`
	BodyMarkdown    string `json:"bodyMarkdown"`
}

func seedDraftTranslationSource(raw []byte) (string, []map[string]string, error) {
	var source struct {
		DefaultLocale string                        `json:"defaultLocale"`
		PrimaryName   string                        `json:"primaryName"`
		Summary       string                        `json:"summary"`
		BodyMarkdown  string                        `json:"bodyMarkdown"`
		Localizations []seedDraftLocalizationSource `json:"localizations"`
	}
	if err := json.Unmarshal(raw, &source); err != nil {
		return "", nil, fmt.Errorf("decode seed crawler translation source: %w", err)
	}
	sourceLocale := normalizeContentLocale(source.DefaultLocale)
	if sourceLocale == "" {
		return "", nil, errors.New("seed crawler translation source locale is invalid")
	}
	selected := seedDraftLocalizationSource{Locale: sourceLocale, Name: source.PrimaryName,
		Summary: source.Summary, BodyMarkdown: source.BodyMarkdown}
	for _, localization := range source.Localizations {
		if normalizeContentLocale(localization.Locale) == sourceLocale {
			selected = localization
			break
		}
	}
	body := selected.ContentMarkdown
	if strings.TrimSpace(body) == "" {
		body = selected.BodyMarkdown
	}
	items := make([]map[string]string, 0, 3)
	for _, item := range []struct{ key, text string }{
		{"name", selected.Name}, {"summary", selected.Summary}, {"bodyMarkdown", body},
	} {
		if text := strings.TrimSpace(item.text); text != "" {
			items = append(items, map[string]string{"key": item.key, "text": text})
		}
	}
	if len(items) == 0 || items[0]["key"] != "name" {
		return "", nil, errors.New("seed crawler translation source has no localized name")
	}
	return sourceLocale, items, nil
}

func validateSeedDraftTranslationResult(result map[string]any, items []map[string]string) (map[string]string, error) {
	allowed := make(map[string]bool, len(items))
	for _, item := range items {
		allowed[item["key"]] = true
	}
	translated, err := strictTranslationItemsToMap(result, allowed)
	if err != nil {
		return nil, fmt.Errorf("decode seed crawler translation result: %w", err)
	}
	if len(translated) != len(allowed) {
		return nil, errors.New("seed crawler translation result is incomplete")
	}
	for key := range allowed {
		if strings.TrimSpace(translated[key]) == "" {
			return nil, fmt.Errorf("seed crawler translation result has empty %s", key)
		}
	}
	return translated, nil
}

func applySeedDraftTranslations(projectType string, raw []byte, translations map[string]any) ([]byte, error) {
	if projectType == "mod" {
		var snapshot createModRequest
		if err := json.Unmarshal(raw, &snapshot); err != nil {
			return nil, fmt.Errorf("decode seed crawler mod draft: %w", err)
		}
		existing := make(map[string]bool, len(snapshot.Localizations))
		for _, localization := range snapshot.Localizations {
			existing[normalizeContentLocale(localization.Locale)] = true
		}
		for _, locale := range supportedContentLocaleList() {
			translated, ok, err := seedDraftTranslationValues(translations[locale])
			if err != nil {
				return nil, fmt.Errorf("decode seed crawler %s translation: %w", locale, err)
			}
			if !ok || existing[locale] {
				continue
			}
			snapshot.Localizations = append(snapshot.Localizations, catalogLocalizationEdit{Locale: locale,
				Name: translated["name"], Summary: translated["summary"], ContentMarkdown: translated["bodyMarkdown"]})
		}
		if err := normalizeAndValidateModRequest(&snapshot); err != nil {
			return nil, fmt.Errorf("validate localized seed crawler mod draft: %w", err)
		}
		return json.Marshal(snapshot)
	}
	if normalizeSimpleProjectType(projectType) == "" {
		return nil, fmt.Errorf("unsupported seed crawler project type %q", projectType)
	}
	var snapshot simpleProjectSnapshot
	if err := json.Unmarshal(raw, &snapshot); err != nil {
		return nil, fmt.Errorf("decode seed crawler project draft: %w", err)
	}
	existing := make(map[string]bool, len(snapshot.Localizations))
	for _, localization := range snapshot.Localizations {
		existing[normalizeContentLocale(localization.Locale)] = true
	}
	for _, locale := range supportedContentLocaleList() {
		translated, ok, err := seedDraftTranslationValues(translations[locale])
		if err != nil {
			return nil, fmt.Errorf("decode seed crawler %s translation: %w", locale, err)
		}
		if !ok || existing[locale] {
			continue
		}
		snapshot.Localizations = append(snapshot.Localizations, simpleProjectLocalization{Locale: locale,
			Name: translated["name"], Summary: translated["summary"], BodyMarkdown: translated["bodyMarkdown"]})
	}
	if err := normalizeAndValidateSimpleProjectDraft(&snapshot, true); err != nil {
		return nil, fmt.Errorf("validate localized seed crawler project draft: %w", err)
	}
	return json.Marshal(snapshot)
}

func seedDraftTranslationValues(raw any) (map[string]string, bool, error) {
	if raw == nil {
		return nil, false, nil
	}
	if values, ok := raw.(map[string]string); ok {
		if strings.TrimSpace(values["name"]) == "" {
			return nil, false, errors.New("translated name is empty")
		}
		return values, true, nil
	}
	values, ok := raw.(map[string]any)
	if !ok {
		return nil, false, errors.New("translation is not an object")
	}
	if source, _ := values["source"].(bool); source {
		return nil, false, nil
	}
	result := make(map[string]string, 3)
	for _, key := range []string{"name", "summary", "bodyMarkdown"} {
		if value, exists := values[key]; exists {
			text, valid := value.(string)
			if !valid {
				return nil, false, fmt.Errorf("translation field %s is not text", key)
			}
			result[key] = text
		}
	}
	if strings.TrimSpace(result["name"]) == "" {
		return nil, false, errors.New("translated name is empty")
	}
	return result, true, nil
}

func (worker *SeedCrawlerWorker) submitSeedDraft(ctx context.Context, candidateID int64, draftID string, actor security.Claims, projectType, externalProjectID, externalURL string, raw []byte) (string, error) {
	currentActor, actorErr := authorizeAutomationProject(ctx, worker.server.db, actor.Subject, "", true, false)
	if actorErr != nil {
		return "", actorErr
	}
	actor = currentActor

	loadActor := func(hookContext context.Context, tx pgx.Tx) (security.Claims, error) {
		return authorizeAutomationProject(hookContext, tx, actor.Subject, "", true, false)
	}
	finish := func(hookContext context.Context, tx pgx.Tx, result projectCreationTransactionResult) error {
		if eligibilityErr := lockSeedCrawlerRunLeaseTx(hookContext, tx, actor.Subject); eligibilityErr != nil {
			return eligibilityErr
		}
		if _, eligibilityErr := authorizeAutomationProject(hookContext, tx, actor.Subject, result.ProjectPublicID, true, result.ReviewStatus == "approved"); eligibilityErr != nil {
			return eligibilityErr
		}
		if result.ProjectType != projectType || result.ProjectID <= 0 || result.ProjectPublicID == "" || result.SiteID == "" ||
			result.ChangeRequestID <= 0 || result.ChangeRequestUID == "" ||
			(result.ReviewStatus != "approved" && result.ReviewStatus != "pending") {
			return errors.New("seed crawler project creation returned invalid transactional facts")
		}
		var routeID int64
		if err := tx.QueryRow(hookContext, `select id from public_routes where entity_type=$1 and internal_id=$2`,
			result.ProjectType, result.ProjectID).Scan(&routeID); err != nil {
			return fmt.Errorf("resolve submitted seed crawler project: %w", err)
		}
		if _, err := tx.Exec(hookContext, `insert into project_external_sources(project_route_id,source_type,external_project_id,external_project_url,verified_at,verified_by)
			values($1,'modrinth',$2,$3,now(),$4) on conflict(project_route_id,source_type) do update set
			external_project_id=excluded.external_project_id,external_project_url=excluded.external_project_url,verified_at=now(),verified_by=excluded.verified_by`,
			routeID, externalProjectID, externalURL, actor.Subject); err != nil {
			return fmt.Errorf("bind submitted seed crawler external source: %w", err)
		}
		draftUpdate, err := tx.Exec(hookContext, `update user_drafts set project_key=$2,project_title=$3,target_url=$4,
			change_request_id=$5,review_target_type='',review_target_id=null,submitted_status=$6,
			submitted_at=now(),updated_at=now() where public_id=$1 and user_id=$7 and submitted_at is null
 and kind='seed_crawler_import' and expires_at>clock_timestamp() and draft_key='seed-crawler:'||$8 and project_key=$10
 and payload-'importOrigin'-'externalProjectId'=$9::jsonb and payload->>'externalProjectId'=$8 and payload->>'importOrigin'='seed_crawler_import'`,
			draftID, result.ProjectType+":"+result.SiteID, result.ProjectTitle, result.TargetURL,
			result.ChangeRequestID, result.ReviewStatus, actor.Subject, externalProjectID, raw, projectType+":"+externalProjectID)
		if err != nil {
			return fmt.Errorf("complete submitted seed crawler draft: %w", err)
		}
		if draftUpdate.RowsAffected() != 1 {
			return errors.New("submitted seed crawler draft is missing or already completed")
		}
		candidateUpdate, err := tx.Exec(hookContext, `update seed_crawler_candidates set status='submitted',last_error='',updated_at=now()
			where id=$1 and status='submitting' and bound_draft_id=$2 and external_project_id=$3 and project_type=$4`, candidateID, draftID, externalProjectID, projectType)
		if err != nil {
			return fmt.Errorf("complete submitted seed crawler candidate: %w", err)
		}
		if candidateUpdate.RowsAffected() != 1 {
			return errors.New("seed crawler candidate is not in the submitting state")
		}
		if result.ProjectType == "mod" {
			var revisionID int64
			if err = tx.QueryRow(hookContext, `select proposed_revision_id from change_requests where id=$1`, result.ChangeRequestID).Scan(&revisionID); err != nil {
				return err
			}
			err = recordSeedTranslationsTx(hookContext, tx, revisionID, candidateID, draftID)
			if err != nil {
				return err
			}
			if result.ReviewStatus == "approved" {
				if err = markPublishedSeedTranslationsTx(hookContext, tx, result.ProjectID, revisionID); err != nil {
					return err
				}
			}
		}
		return nil
	}
	cmd := projectCreationCommand{claims: actor, hook: &projectCreationTransactionHook{actor: loadActor, finish: finish}}
	var result projectCreationTransactionResult
	var err error
	if projectType == "mod" {
		var q createModRequest
		if err = decodeSeedProject(raw, &q); err == nil {
			result, err = worker.server.executeModCreation(ctx, cmd, q)
		}
	} else {
		var q simpleProjectSnapshot
		if err = decodeSeedProject(raw, &q); err == nil {
			result, err = worker.server.executeSimpleProjectCreation(ctx, cmd, projectType, q)
		}
	}
	if err != nil {
		return "", err
	}
	if err = worker.server.refreshProjectACLVersion(ctx); err != nil {
		log.Printf("refresh committed seed project ACL version: %v", err)
	}
	return result.ReviewStatus, nil
}

func decodeSeedProject(raw []byte, dst any) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil {
		return err
	}
	return ensureJSONEOF(decoder)
}
