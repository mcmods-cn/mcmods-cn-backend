package httpapi

import (
	"errors"
	"mcmods-cn-backend/internal/config"
	"testing"
)

func TestSeedSlotsLeaseAndLiveBudgetBeforeExternalWorkIntegration(t *testing.T) {
	ctx := t.Context()
	db := newOCT02IsolatedDatabase(t, ctx)
	id := configureSeededAutomationFixture(t, ctx, db, "project.create", "project.edit")
	worker := NewSeedCrawlerWorker(config.Load(), db)
	if _, err := db.Exec(ctx, "update seed_crawler_configs set enabled=true,daily_limit=1,ai_daily_token_budget=100 where id"); err != nil {
		t.Fatal(err)
	}
	var run1, run2, c1, c2 int64
	for i, v := range []*int64{&run1, &run2} {
		if err := db.QueryRow(ctx, `insert into seed_crawler_runs(dry_run,status,actor_id,lease_owner,lease_expires_at) values(false,'running',$1,'owner',now()+interval '2 minutes') returning id`, id).Scan(v); err != nil {
			t.Fatal(err)
		}
		state, err := worker.upsertSeedCrawlerCandidate(withSeedCrawlerRunLease(ctx, *v, "owner"), *v, "mod", seedModrinthHit{ProjectID: []string{"slot-alpha", "slot-beta"}[i]}, true)
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			c1 = state.ID
		} else {
			c2 = state.ID
		}
	}
	first, second := withSeedCrawlerRunLease(ctx, run1, "owner"), withSeedCrawlerRunLease(ctx, run2, "owner")
	if err := worker.reserveSeedDraftSlot(first, c1, id); err != nil {
		t.Fatal(err)
	}
	if err := worker.reserveSeedDraftSlot(second, c2, id); !errors.Is(err, errSeedCrawlerDailyImportLimit) {
		t.Fatalf("other candidate spent daily slot: %v", err)
	}
	if _, err := db.Exec(ctx, "update seed_crawler_configs set ai_daily_token_budget=5 where id"); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := worker.reserveSeedTranslationBudget(first, c1, "fr-FR", "frozen", 100, 10); err != nil || ok {
		t.Fatalf("stale run budget admitted: %v %v", ok, err)
	}
	if _, err := db.Exec(ctx, "update seed_crawler_configs set enabled=false where id"); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := worker.reserveSeedTranslationBudget(first, c1, "fr-FR", "frozen", 100, 1); !errors.Is(err, errAIExecutionPolicy) || ok {
		t.Fatalf("disabled crawler admitted: %v %v", ok, err)
	}
	if _, err := db.Exec(ctx, "update seed_crawler_runs set lease_expires_at=now()-interval '1 second' where id=$1", run1); err != nil {
		t.Fatal(err)
	}
	if _, err := worker.upsertSeedCrawlerCandidate(first, run1, "mod", seedModrinthHit{ProjectID: "lost"}, true); !errors.Is(err, errSeedCrawlerLeaseOwnershipLost) {
		t.Fatalf("stale observation: %v", err)
	}
	if err := worker.failRun(first, run1, "owner", errors.New("old owner")); !errors.Is(err, errSeedCrawlerLeaseOwnershipLost) {
		t.Fatalf("stale failure write: %v", err)
	}
	if err := worker.reserveSeedDraftSlot(second, c2, id); err != nil {
		t.Fatalf("expired daily slot not reusable: %v", err)
	}
}
