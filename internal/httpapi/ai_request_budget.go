package httpapi

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

const aiRequestBudgetEvent = "provider_request_usage"

var errAIConcurrencyBusy = errors.New("AI task type at capacity")

const aiConcurrentRequestsPerType = 2

type aiRequestBudget struct {
	Started            *time.Time   `json:"executionStarted,omitempty"`
	Reported           *aiTaskUsage `json:"reportedUsage,omitempty"`
	Anomaly            string       `json:"anomaly,omitempty"`
	SeedCandidateID    int64        `json:"seedCandidateId,omitempty"`
	SeedLocale         string       `json:"seedLocale,omitempty"`
	SeedAttempt        int          `json:"seedAttempt,omitempty"`
	TaskType           string       `json:"taskType"`
	LeaseUntil         time.Time    `json:"leaseUntil"`
	TaskID             int64        `json:"taskId"`
	Provider           string       `json:"provider"`
	Model              string       `json:"model"`
	User               string       `json:"user"`
	ReservedTokens     int64        `json:"reservedTokens"`
	ReservedCostMicros int64        `json:"reservedCostMicros"`
	InputTokens        int64        `json:"inputTokens"`
	OutputTokens       int64        `json:"outputTokens"`
	CostMicros         int64        `json:"costMicros"`
	State              string       `json:"state"`
}

func validateAIQuotas(quotas []aiQuotaConfig) error {
	for _, quota := range quotas {
		if quota.Period != "hour" && quota.Period != "day" && quota.Period != "month" {
			return errors.New("AI quota period must be hour, day, or month")
		}
		switch quota.Scope {
		case "site":
			if quota.Subject != "" && quota.Subject != "default" {
				return errors.New("site AI quota subject must be default")
			}
		case "provider", "model", "user":
			if strings.TrimSpace(quota.Subject) == "" {
				return errors.New("AI quota subject is required")
			}
		default:
			return errors.New("unsupported AI quota scope")
		}
		if quota.RequestLimit < 0 || quota.TokenLimit < 0 || quota.CostLimitCNY < 0 || quota.CostLimitCNY > math.MaxInt64/1000000 {
			return errors.New("AI quota limits are invalid")
		}
	}
	return nil
}

func priceAIRequest(prepared preparedAITask) (aiRequestBudget, error) {
	if err := validateAIQuotas(prepared.quotas); err != nil {
		return aiRequestBudget{}, err
	}
	budget := aiRequestBudget{TaskType: prepared.taskType, Provider: prepared.provider.Code, Model: prepared.provider.Code + "/" + prepared.model.Model,
		ReservedTokens: prepared.reservationTokens, State: "reserved"}
	// Reserve the most expensive possible split of the conservative token cap.
	price := math.Max(prepared.model.InputPricePerMillion, prepared.model.OutputPricePerMillion)
	if budget.ReservedTokens <= 0 || prepared.model.InputPricePerMillion < 0 || prepared.model.OutputPricePerMillion < 0 ||
		math.IsNaN(prepared.model.InputPricePerMillion) || math.IsNaN(prepared.model.OutputPricePerMillion) ||
		math.IsInf(price, 0) || price*float64(budget.ReservedTokens) >= float64(math.MaxInt64) {
		return budget, errors.New("AI model prices are invalid")
	}
	budget.ReservedCostMicros = int64(math.Ceil(float64(budget.ReservedTokens) * price))
	return budget, nil
}

func admitSeedRequestTx(ctx context.Context, tx pgx.Tx, budget *aiRequestBudget) error {
	seed, ok := ctx.Value(seedPaidRequestKey{}).(seedTranslationBudgetReservation)
	if !ok {
		return nil
	}
	if seed.reservedTokens <= 0 || seed.reservedTokens != budget.ReservedTokens {
		return errAIExecutionPolicy
	}
	seedActor, err := seedRunActorTx(ctx, tx)
	if err != nil {
		return err
	}
	actor, err := authorizeAutomationProject(ctx, tx, seedActor, "", true, false)
	if err != nil {
		return err
	}
	budget.User = actor.PublicSubject
	budget.SeedCandidateID, budget.SeedLocale, budget.SeedAttempt = seed.candidateID, seed.locale, seed.attempt
	if err = verifySeedSourceForSpendTx(ctx, tx, seed.candidateID, seedActor, seed.locale); err != nil {
		return err
	}
	var enabled bool
	var limit int64
	if err = tx.QueryRow(ctx, `select enabled and $1=any(target_locales),ai_daily_token_budget from seed_crawler_configs where id for share`, seed.locale).Scan(&enabled, &limit); err != nil {
		return err
	}
	var used int64
	if err = tx.QueryRow(ctx, `select used+reserved from seed_daily_usage where usage_date=current_date for share`).Scan(&used); err != nil {
		return err
	}
	if !enabled || limit <= 0 || used > limit {
		return errAIExecutionPolicy
	}
	lease, _ := ctx.Value(seedCrawlerRunLeaseContextKey{}).(seedCrawlerRunLease)
	tag, err := tx.Exec(ctx, `update seed_crawler_translation_tasks set paid_attempt=attempts where candidate_id=$1 and locale=$2 and source_hash=$3
			and status='running' and attempts=$4 and paid_attempt<attempts and usage_date=current_date and retry_at>clock_timestamp()
			and attempt_reserved_tokens=$5 and exists(select from seed_crawler_runs where id=$6 and not dry_run
				and (request_receipt is null or request_receipt->>'paidAllowed'='true'))`, seed.candidateID, seed.locale, seed.sourceHash, seed.attempt, seed.reservedTokens, lease.ID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return errAIExecutionPolicy
	}

	return nil
}

// Populate all dimensions, even without current limits. Adding a quota mid-period
// must count earlier traffic. The ordered upsert also orders settlement locks.
const aiPeriodChangeSQL = `insert into ai_quota_periods(scope,subject,period,starts_at,requests,tokens,cost_micros)
select scope,subject,period,date_trunc(period,$4::timestamptz,'UTC'),$5, $6::bigint,$7::bigint
from (values ('site','default'),('provider',$1::text),('model',$2::text),('user',$3::text)) as subjects(scope,subject)
cross join (values ('hour'),('day'),('month')) as periods(period)
where subject<>'' order by scope,subject,period
on conflict(scope,subject,period,starts_at) do update set requests=ai_quota_periods.requests+excluded.requests,
 tokens=ai_quota_periods.tokens+excluded.tokens,cost_micros=ai_quota_periods.cost_micros+excluded.cost_micros
returning scope,subject,period,requests,least(tokens,9223372036854775807)::bigint,least(cost_micros,9223372036854775807)::bigint`

func reserveAIPeriods(ctx context.Context, tx pgx.Tx, p preparedAITask, b aiRequestBudget, at time.Time) error {
	rows, err := tx.Query(ctx, aiPeriodChangeSQL, b.Provider, b.Model, b.User, at, 1, b.ReservedTokens, b.ReservedCostMicros)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var scope, subject, period string
		var requests, tokens, cost int64
		if err := rows.Scan(&scope, &subject, &period, &requests, &tokens, &cost); err != nil {
			return err
		}
		for _, q := range p.quotas {
			if q.Scope != scope || q.Period != period || scope != "site" && subject != q.Subject {
				continue
			}
			if q.CostLimitCNY > 0 && (p.model.InputPricePerMillion <= 0 || p.model.OutputPricePerMillion <= 0) {
				return errors.New("AI cost quota requires positive input and output model prices")
			}
			if q.RequestLimit > 0 && requests > q.RequestLimit || q.TokenLimit > 0 && tokens > q.TokenLimit || q.CostLimitCNY > 0 && cost > q.CostLimitCNY*1000000 {
				return fmt.Errorf("AI %s %s request budget is exhausted", scope, period)
			}
		}
	}
	return rows.Err()
}

const aiCapacitySQL = `select count(*)<$2 from (select 1 from ai_task_logs where request_type=$1 and request_state='reserved' and lease_until>statement_timestamp() limit $2) active`

func aiAdmissionBackoff(attempt int) time.Duration {
	base := 500 * time.Millisecond << min(attempt, 4)
	return base + rand.N(base)
}

// While busy only poll the small lease index, without a transaction or source
// locks. Racing for the last slot is resolved under the type lock below.
func (worker *AIWorker) waitForAIRequest(ctx context.Context, p preparedAITask, permit *aiProviderPermit) (int64, aiRequestBudget, error) {
	for attempt := 0; ; attempt++ {
		var available bool
		if err := worker.db.QueryRow(ctx, aiCapacitySQL, p.taskType, aiConcurrentRequestsPerType).Scan(&available); err != nil {
			return 0, aiRequestBudget{}, err
		}
		if available {
			if err := permit.acquire(); err != nil {
				return 0, aiRequestBudget{}, err
			}
			id, b, err := worker.reserveProviderRequestBudget(ctx, p)
			if !errors.Is(err, errAIConcurrencyBusy) {
				return id, b, err
			}
		}
		// Polling time must not count as a slow provider or monopolize
		// the only half-open trial. Reacquire just before the final transaction.
		permit.release()
		delay := aiAdmissionBackoff(attempt)
		if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < delay+p.timeout+5*time.Second {
			return 0, aiRequestBudget{}, errAIConcurrencyBusy
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return 0, aiRequestBudget{}, context.Cause(ctx)
		case <-timer.C:
		}
	}
}

func (worker *AIWorker) reserveProviderRequestBudget(ctx context.Context, prepared preparedAITask) (int64, aiRequestBudget, error) {
	budget, err := priceAIRequest(prepared)
	if err != nil {
		return 0, budget, err
	}
	tx, err := worker.db.Begin(ctx)
	if err != nil {
		return 0, budget, err
	}
	defer tx.Rollback(ctx)
	// Lock order: type slot, task/actor/source, settings, crawler, period rows.
	if _, err = tx.Exec(ctx, `select pg_advisory_xact_lock(hashtextextended('ai-type:'||$1,0))`, prepared.taskType); err != nil {
		return 0, budget, err
	}
	var available bool
	if err = tx.QueryRow(ctx, aiCapacitySQL, prepared.taskType, aiConcurrentRequestsPerType).Scan(&available); err != nil {
		return 0, budget, err
	}
	if !available {
		return 0, budget, errAIConcurrencyBusy
	}
	actor, err := authorizeAITaskExecutionTx(ctx, tx)
	if err != nil {
		return 0, budget, err
	}
	if run, claimed := ctx.Value(aiTaskExecutionKey{}).(aiTaskExecution); claimed {
		budget.TaskID, budget.User, budget.Started = run.ID, actor.PublicSubject, &run.Started
		if err = verifyClaimedTranslationSourceTx(ctx, tx, actor, prepared); err != nil {
			return 0, budget, err
		}
	}
	var currentSettings []byte
	err = tx.QueryRow(ctx, `select value from system_settings where key='ai.config' for share`).Scan(&currentSettings)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return 0, budget, err
	}
	if !bytes.Equal(prepared.settingsSnapshot, currentSettings) {
		return 0, budget, fmt.Errorf("AI provider settings changed before request admission: %w", errAIExecutionPolicy)
	}

	if err = admitSeedRequestTx(ctx, tx, &budget); err != nil {
		return 0, budget, err
	}
	if budget.TaskID != 0 {
		var exhausted bool
		if err = tx.QueryRow(ctx, `select exists(select 1 from ai_task_logs where request_task_id=$1 offset 2)`, budget.TaskID).Scan(&exhausted); err != nil {
			return 0, budget, err
		}
		if exhausted {
			return 0, budget, errors.New("AI task reached the provider request attempt limit")
		}
	}
	var at time.Time
	if err = tx.QueryRow(ctx, `select clock_timestamp()`).Scan(&at); err != nil {
		return 0, budget, err
	}
	if err = reserveAIPeriods(ctx, tx, prepared, budget, at); err != nil {
		return 0, budget, err
	}
	budget.LeaseUntil = at.Add(prepared.timeout + 10*time.Second)
	id, err := insertAIRequestTx(ctx, tx, budget, at)
	if err != nil {
		return 0, budget, err
	}
	return id, budget, tx.Commit(ctx)
}

func insertAIRequestTx(ctx context.Context, tx pgx.Tx, b aiRequestBudget, at time.Time) (int64, error) {
	var id int64
	err := tx.QueryRow(ctx, `insert into ai_task_logs(level,event,message,payload,created_at,lease_until,execution_started)
 values('info',$1,'AI provider request budget reserved',$2,$3,$4,$5) returning id`, aiRequestBudgetEvent, b, at, b.LeaseUntil, b.Started).Scan(&id)
	if err != nil {
		countAIAuditFailure(aiRequestBudgetEvent)
	}
	return id, err
}

func (worker *AIWorker) settleProviderRequestBudget(ctx context.Context, id int64, b aiRequestBudget, usage aiTaskUsage) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	err := pgx.BeginFunc(ctx, worker.db, func(tx pgx.Tx) error {
		var at time.Time
		var stored aiRequestBudget
		if err := tx.QueryRow(ctx, `select created_at,payload from ai_task_logs where id=$1 and event=$2 for update`, id, aiRequestBudgetEvent).Scan(&at, &stored); err != nil {
			return err
		}
		if stored.State != "reserved" {
			return nil
		}
		stored.Reported, stored.Anomaly = b.Reported, b.Anomaly
		b = stored
		b.State = "usage_unknown"
		if usage.Missing != "" {
			b.Reported = &usage
			b.Anomaly = "missing_" + usage.Missing
		}
		if usage.complete() {
			b.InputTokens, b.OutputTokens, b.CostMicros = usage.InputTokens, usage.OutputTokens, usage.CostMicros
			if err := settleAIPeriods(ctx, tx, b, at); err != nil {
				return err
			}
			b.ReservedTokens, b.ReservedCostMicros = 0, 0
			b.State = "settled"
			if b.TaskID > 0 {
				tag, err := tx.Exec(ctx, `update ai_tasks set input_tokens=input_tokens+$3,output_tokens=output_tokens+$4,cost_micros=cost_micros+$5,quota_reserved_tokens=0
 where id=$1 and started_at=$2`, b.TaskID, b.Started, b.InputTokens, b.OutputTokens, b.CostMicros)
				if err != nil {
					return err
				}
				if tag.RowsAffected() != 1 {
					b.State = "reconcile"
					b.Anomaly = "task_generation_missing"
				}
			}
		}
		if _, err := tx.Exec(ctx, `update ai_task_logs set payload=$2,message='AI provider request accounted' where id=$1`, id, b); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `insert into app_logs(category,level,action,target,payload) values('ai_call','info',$1,$2,$3)`, b.TaskType, b.Model, map[string]any{"ledgerId": id, "taskId": b.TaskID, "state": b.State, "anomaly": b.Anomaly})
		return err
	})
	if err != nil {
		countAIAuditFailure(aiRequestBudgetEvent)
	}
	return err
}

func settleAIPeriods(ctx context.Context, tx pgx.Tx, b aiRequestBudget, at time.Time) error {
	tag, err := tx.Exec(ctx, `with locked as materialized (
 select scope,subject,period,starts_at from ai_quota_periods
 where (scope,subject) in (('site','default'),('provider',$1),('model',$2),('user',$3))
 and (period,starts_at) in (('hour',date_trunc('hour',$4::timestamptz,'UTC')),('day',date_trunc('day',$4::timestamptz,'UTC')),('month',date_trunc('month',$4::timestamptz,'UTC')))
 order by scope,subject,period for update)
 update ai_quota_periods p set tokens=p.tokens+$5::bigint,cost_micros=p.cost_micros+$6::bigint
 from locked l where (p.scope,p.subject,p.period,p.starts_at)=(l.scope,l.subject,l.period,l.starts_at)`,
		b.Provider, b.Model, b.User, at, b.InputTokens+b.OutputTokens-b.ReservedTokens, b.CostMicros-b.ReservedCostMicros)
	if err != nil {
		return err
	}
	expected := int64(12)
	if b.User == "" {
		expected -= 3
	}
	if b.Provider == "" {
		expected -= 3
	}
	if tag.RowsAffected() != expected {
		return errors.New("AI quota period missing")
	}
	return nil
}
