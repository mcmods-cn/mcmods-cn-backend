package database

import (
	"context"
	"testing"
	"time"
)

func TestProjectPriorDefinition(t *testing.T) {
	got := definitionFingerprint(append(freshDefinitions(currentDomains()), currentForeignKeyIndexes()))
	if got != generation178Definition {
		t.Fatalf("generation 178 was changed: %s", got)
	}
}

func TestGeneration178ProjectWorkflowsUpgradeIntegration(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	pool := newBaselineTestDatabase(t, ctx)
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	installPriorSchema(t, ctx, tx, 178, generation178Definition, append(freshDefinitions(currentDomains()), currentForeignKeyIndexes()))
	if _, err = tx.Exec(ctx, `insert into mods(project_code,slug,primary_name,review_status) values('upgrd0178','upgrade-wave','upgrade','approved');
 insert into project_update_events(project_route_id,update_kind,changed_sections,publication_batch_id)
 select id,'published',array['name'],'first' from public_routes where public_id='upgrd0178'`); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err = InitializeOrUpgrade(ctx, pool); err != nil {
		t.Fatal(err)
	}
	var retained bool
	if err = pool.QueryRow(ctx, `select exists(select from project_update_batches b join project_update_events e on e.id=b.event_id where b.publication_batch_id='first')`).Scan(&retained); err != nil || !retained {
		t.Fatalf("lost batch identity: %v", err)
	}
	if err = Initialize(ctx, pool); err != nil {
		t.Fatal(err)
	}
}
