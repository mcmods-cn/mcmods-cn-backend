package database

import (
	"context"
	"testing"
	"time"
)

func TestGeneration179CatalogAndServerUpgradeIntegration(t *testing.T) {
	prior := append(freshDefinitions(append(currentDomains(), projectWorkflowDDL()...)), currentForeignKeyIndexes())
	if got := definitionFingerprint(prior); got != generation179Definition {
		t.Fatalf("generation 179 definition changed: %s", got)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	db := newBaselineTestDatabase(t, ctx)
	tx, err := db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	installPriorSchema(t, ctx, tx, 179, generation179Definition, prior)
	if _, err = tx.Exec(ctx, `insert into catalog_entities(identity_key,entity_type,status)values('legacy-tag','tag','active');
 insert into catalog_tags(entity_id,registry,canonical_id) select id,'minecraft:item','before:旧标签' from catalog_entities where identity_key='legacy-tag'`); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err = InitializeOrUpgrade(ctx, db); err != nil {
		t.Fatal(err)
	}
	if err = Initialize(ctx, db); err != nil {
		t.Fatal(err)
	}
	var ok bool
	if err = db.QueryRow(ctx, `select exists(select from catalog_tags where catalog_search_grams(canonical_id) @> catalog_search_grams('旧标'))
 and to_regclass('minecraft_server_icons') is not null and to_regclass('minecraft_server_profile_revisions') is not null
 and exists(select from pg_constraint where conname='recipe_template_slots_template_id_ordinal_key' and condeferred)`).Scan(&ok); err != nil || !ok {
		t.Fatal("upgrade did not install searchable catalog and server schema", err)
	}
}
