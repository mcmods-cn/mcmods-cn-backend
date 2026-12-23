package httpapi

import (
	"context"
	"github.com/jackc/pgx/v5"
	"log"
	"time"
)

// Only the currently running, demonstrably unsubmitted attempt can be
// reclaimed. Earlier paid attempts may still have unreported usage.
func releaseExpiredSeedReservations(ctx context.Context, tx pgx.Tx, date time.Time) (int64, error) {
	var released int64
	err := tx.QueryRow(ctx, `with due as materialized (
 select candidate_id,locale,attempt_reserved_tokens from seed_crawler_translation_tasks
 where usage_date=$1 and status='running' and retry_at<=statement_timestamp() and paid_attempt<attempts and attempt_reserved_tokens>0
 order by retry_at,candidate_id,locale limit 256 for update skip locked),
 cleared as (update seed_crawler_translation_tasks t set quota_reserved_tokens=t.quota_reserved_tokens-d.attempt_reserved_tokens,attempt_reserved_tokens=0,
 status='pending',failure_kind='unsent',updated_at=now() from due d where t.candidate_id=d.candidate_id and t.locale=d.locale returning d.attempt_reserved_tokens)
 update seed_daily_usage set reserved=reserved-(select coalesce(sum(attempt_reserved_tokens),0) from cleared)
 where usage_date=$1 returning (select coalesce(sum(attempt_reserved_tokens),0) from cleared)`, date).Scan(&released)
	return released, err
}

func (worker *MaintenanceWorker) reconcileSeedBudget(ctx context.Context) {
	err := pgx.BeginFunc(ctx, worker.server.db, func(tx pgx.Tx) error {
		var date time.Time
		if err := tx.QueryRow(ctx, `select current_date`).Scan(&date); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `select pg_advisory_xact_lock(hashtextextended('seed-crawler-ai-budget:'||$1::date::text,0))`, date); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `insert into seed_daily_usage(usage_date) values($1) on conflict do nothing`, date); err != nil {
			return err
		}
		if _, err := releaseExpiredSeedReservations(ctx, tx, date); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `with totals as (select coalesce(sum(input_tokens+output_tokens),0) as used,coalesce(sum(quota_reserved_tokens),0) as reserved
 from seed_crawler_translation_tasks where usage_date=$1)
 update seed_daily_usage u set used=t.used,reserved=t.reserved from totals t where u.usage_date=$1 and (u.used,u.reserved)<>(t.used,t.reserved)`, date)
		if err == nil && tag.RowsAffected() > 0 {
			log.Print("repaired seed crawler daily usage mismatch")
		}
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `delete from seed_probe_cache where valid_until<now()-interval '1 day'`)
		return err
	})
	if err != nil {
		log.Printf("reconcile seed crawler budget: %v", err)
	}
}
