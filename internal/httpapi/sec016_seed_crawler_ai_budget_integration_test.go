package httpapi

import (
	"context"

	"os"
	"strings"
	"testing"
	"time"

	"mcmods-cn-backend/internal/config"
)

func TestSEC016SeedCrawlerConcurrentBudgetReservationsIntegration(t *testing.T) {
	if os.Getenv("MCMODS_RUN_DB_INTEGRATION") != "1" {
		t.Skip("set MCMODS_RUN_DB_INTEGRATION=1 to verify concurrent seed crawler AI budget reservations")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	pool := newOCT02IsolatedDatabase(t, ctx)
	actor := configureSeededAutomationFixture(t, ctx, pool, "project.create", "project.edit")
	var runID int64
	if err := pool.QueryRow(ctx, `insert into seed_crawler_runs(dry_run,actor_id,status,lease_owner,lease_expires_at) values(false,$1,'running','budget',now()+interval '2 minutes') returning id`, actor).Scan(&runID); err != nil {
		t.Fatal(err)
	}
	ctx = withSeedCrawlerRunLease(ctx, runID, "budget")
	if _, err := pool.Exec(ctx, `update seed_crawler_configs set enabled=true,ai_daily_token_budget=100 where id`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `insert into seed_crawler_candidates(id,first_seen_run_id,last_seen_run_id,external_project_id,project_type,downloads,payload)
        select n,$1,$1,'budget-'||n,'mod',100,'{}'::jsonb from generate_series(1,5)n`, runID); err != nil {
		t.Fatal(err)
	}
	recoveryWorker := NewSeedCrawlerWorker(config.Load(), pool)
	if _, allowed, err := recoveryWorker.reserveSeedTranslationBudget(ctx, 5, "de-DE", "unsent", 100, 100); err != nil || !allowed {
		t.Fatalf("reserve unsent attempt: %v %v", allowed, err)
	}
	if _, err := pool.Exec(ctx, `update seed_crawler_translation_tasks set retry_at=now()-interval '1 minute' where candidate_id=5 and locale='de-DE'`); err != nil {
		t.Fatal(err)
	}
	next, allowed, err := recoveryWorker.reserveSeedTranslationBudget(ctx, 5, "fr-FR", "after-expiry", 100, 100)
	if err != nil || !allowed {
		t.Fatalf("expired unsent reservation blocked another locale: %v %v", allowed, err)
	}
	if err = recoveryWorker.settleSeedTranslationBudget(ctx, next, "failed", aiTaskUsage{}, "unsent", nil); err != nil {
		t.Fatal(err)
	}
	var held int64
	if err = pool.QueryRow(ctx, `select sum(quota_reserved_tokens) from seed_crawler_translation_tasks where candidate_id=5`).Scan(&held); err != nil || held != 0 {
		t.Fatalf("unsent reservations held %d: %v", held, err)
	}
	worker := NewSeedCrawlerWorker(config.Load(), pool)
	type result struct {
		candidateID int64
		reservation seedTranslationBudgetReservation
		allowed     bool
		err         error
	}
	results := make(chan result, 2)
	for candidateID := int64(1); candidateID <= 2; candidateID++ {
		candidateID := candidateID
		go func() {
			reservation, allowed, reserveErr := worker.reserveSeedTranslationBudget(ctx, candidateID, "en-US", "v1", 100, 60)
			results <- result{candidateID: candidateID, reservation: reservation, allowed: allowed, err: reserveErr}
		}()
	}
	var winner, loser int64
	var winnerReservation seedTranslationBudgetReservation
	for range 2 {
		item := <-results
		if item.err != nil {
			t.Fatalf("concurrent reservation: %v", item.err)
		}
		if item.allowed {
			if winner != 0 {
				t.Fatal("both concurrent requests reserved a budget that only fits one")
			}
			winner, winnerReservation = item.candidateID, item.reservation
		} else {
			loser = item.candidateID
		}
	}
	if winner == 0 || loser == 0 {
		t.Fatalf("winner/loser=%d/%d", winner, loser)
	}
	var reserved int64
	if err = pool.QueryRow(ctx, `select coalesce(sum(quota_reserved_tokens),0) from seed_crawler_translation_tasks where usage_date=current_date`).Scan(&reserved); err != nil {
		t.Fatal(err)
	}
	if reserved != 60 {
		t.Fatalf("reserved tokens=%d, want 60", reserved)
	}

	if err = worker.settleSeedTranslationBudget(ctx, winnerReservation, "completed", aiTaskUsage{InputTokens: 20, OutputTokens: 20}, "", map[string]string{"name": "translated"}); err != nil {
		t.Fatal(err)
	}
	retryReservation, allowed, err := worker.reserveSeedTranslationBudget(ctx, winner, "en-US", "v1", 100, 60)
	if err != nil || allowed || retryReservation.result["name"] != "translated" {
		t.Fatalf("completed work was not reused: allowed=%t result=%v err=%v", allowed, retryReservation.result, err)
	}
	retryReservation, allowed, err = worker.reserveSeedTranslationBudget(ctx, winner, "en-US", "v2", 100, 60)
	if err != nil || !allowed {
		t.Fatalf("new source version reservation allowed=%t err=%v", allowed, err)
	}
	if err = worker.settleSeedTranslationBudget(ctx, retryReservation, "completed", aiTaskUsage{InputTokens: 5, OutputTokens: 5}, "", map[string]string{"name": "translated"}); err != nil {
		t.Fatal(err)
	}
	var cumulative int64
	if err = pool.QueryRow(ctx, `select input_tokens+output_tokens from seed_crawler_translation_tasks where candidate_id=$1 and locale='en-US'`, winner).Scan(&cumulative); err != nil {
		t.Fatal(err)
	}
	if cumulative != 50 {
		t.Fatalf("same-day retry replaced earlier usage: cumulative=%d, want 50", cumulative)
	}
	secondReservation, allowed, err := worker.reserveSeedTranslationBudget(ctx, loser, "en-US", "v1", 100, 50)
	if err != nil || !allowed {
		t.Fatalf("reservation at exact remaining budget allowed=%t err=%v", allowed, err)
	}
	if _, allowed, err = worker.reserveSeedTranslationBudget(ctx, 3, "en-US", "v1", 100, 1); err != nil || allowed {
		t.Fatalf("over-budget reservation allowed=%t err=%v", allowed, err)
	}
	if err = worker.settleSeedTranslationBudget(ctx, secondReservation, "failed", aiTaskUsage{InputTokens: 5, OutputTokens: 5}, "invalid result", nil); err != nil {
		t.Fatal(err)
	}
	uncertainReservation, allowed, err := worker.reserveSeedTranslationBudget(ctx, 3, "en-US", "v1", 100, 40)
	if err != nil || !allowed {
		t.Fatalf("known usage did not release the unused reservation: allowed=%t err=%v", allowed, err)
	}
	if _, err = pool.Exec(ctx, `update seed_crawler_translation_tasks set paid_attempt=attempts where candidate_id=$1 and locale=$2`, uncertainReservation.candidateID, uncertainReservation.locale); err != nil {
		t.Fatal(err)
	}
	if err = worker.settleSeedTranslationBudget(ctx, uncertainReservation, "completed", aiTaskUsage{}, "", map[string]string{"name": "translated"}); err != nil {
		t.Fatal(err)
	}
	if _, allowed, err = worker.reserveSeedTranslationBudget(ctx, 4, "en-US", "v1", 100, 1); err != nil || allowed {
		t.Fatalf("successful response without usage reopened the hard budget: allowed=%t err=%v", allowed, err)
	}
	if _, err = pool.Exec(ctx, `insert into seed_crawler_translation_tasks(candidate_id,locale,status,input_tokens,output_tokens,usage_date)
		select 1,'plan-'||value,'completed',10,5,current_date-((value%30)+1)::int from generate_series(1,100000) value`); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `vacuum analyze seed_crawler_translation_tasks`); err != nil {
		t.Fatal(err)
	}
	rows, err := pool.Query(ctx, `explain (analyze,buffers,costs off) select coalesce(sum(input_tokens+output_tokens+quota_reserved_tokens),0)
		from seed_crawler_translation_tasks where usage_date=current_date`)
	if err != nil {
		t.Fatal(err)
	}
	planLines := make([]string, 0, 8)
	for rows.Next() {
		var line string
		if scanErr := rows.Scan(&line); scanErr != nil {
			rows.Close()
			t.Fatal(scanErr)
		}
		planLines = append(planLines, line)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		t.Fatal(err)
	}
	rows.Close()
	plan := strings.ToLower(strings.Join(planLines, "\n"))
	if !strings.Contains(plan, "idx_seed_crawler_translation_tasks_daily_budget") || strings.Contains(plan, "seq scan") {
		t.Fatalf("100k daily budget plan did not use the covering date index:\n%s", plan)
	}
	t.Logf("100k daily budget plan:\n%s", plan)

	if _, err = pool.Exec(ctx, `alter table seed_crawler_translation_tasks rename to sec016_broken_translation_tasks`); err != nil {
		t.Fatal(err)
	}
	if _, _, err = worker.reserveSeedTranslationBudget(ctx, 5, "en-US", "v1", 100, 1); err == nil {
		t.Fatal("budget reservation failed open when PostgreSQL usage state was unavailable")
	}
}
