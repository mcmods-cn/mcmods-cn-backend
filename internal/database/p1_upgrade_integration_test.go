package database

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func TestGeneration172UpgradeSourceDefinition(t *testing.T) {
	if got := definitionFingerprint(generation172Statements()); got != generation172Definition {
		t.Fatalf("prior generation fingerprint %s, want %s", got, generation172Definition)
	}
}

func TestGeneration174UpgradesWithoutLosingRootInvariantsIntegration(t *testing.T) {
	if got := definitionFingerprint(generation174Statements()); got != generation174Definition {
		t.Fatalf("released generation changed: %s", got)
	}
	ctx := t.Context()
	pool := newBaselineTestDatabase(t, ctx)
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	installPriorSchema(t, ctx, tx, 174, generation174Definition, generation174Statements())
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	// Generation 174 allowed the two root rows because their parent IDs are null.
	var modID, versionID, templateID int64
	if err = pool.QueryRow(ctx, `insert into mods(project_code,slug,primary_name,review_status)
		values(new_public_id(),'pr4-root-upgrade','Root upgrade','approved') returning id`).Scan(&modID); err != nil {
		t.Fatal(err)
	}
	if err = pool.QueryRow(ctx, `insert into mod_content_versions(mod_id,label) values($1,'root upgrade') returning id`, modID).Scan(&versionID); err != nil {
		t.Fatal(err)
	}
	if err = pool.QueryRow(ctx, `select id from mod_content_templates where builtin and status='active' limit 1`).Scan(&templateID); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `insert into mod_content_sections(mod_id,version_id,template_id,display_mode,ordinal,status,system_key)
		select $1,$2,$3,'compact',4,'active','test-root' from generate_series(1,2)`, modID, versionID, templateID); err != nil {
		t.Fatal(err)
	}
	if err = InitializeOrUpgrade(ctx, pool); err == nil || !strings.Contains(err.Error(), "1 ordinal groups, 1 active system key groups") {
		t.Fatalf("dirty schema preflight: %v", err)
	}
	var generation, duplicates int
	if err = pool.QueryRow(ctx, `select generation,(select count(*) from mod_content_sections where version_id=$1) from schema_metadata`, versionID).Scan(&generation, &duplicates); err != nil || generation != 174 || duplicates != 2 {
		t.Fatalf("failed upgrade changed source: generation=%d rows=%d error=%v", generation, duplicates, err)
	}
	if _, err = pool.Exec(ctx, `delete from mod_content_sections where id=(select max(id) from mod_content_sections where version_id=$1)`, versionID); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err = InitializeOrUpgrade(ctx, pool); err != nil {
			t.Fatal(err)
		}
	}
	var indexes int
	if err = pool.QueryRow(ctx, `select count(*) from pg_indexes where schemaname='public' and indexname in ('idx_mod_content_sections_root_ordinal','idx_mod_content_sections_root_key') and indexdef like 'CREATE UNIQUE INDEX%'`).Scan(&indexes); err != nil || indexes != 2 {
		t.Fatalf("root indexes %d: %v", indexes, err)
	}
}

func TestGeneration173UpgradeSourceDefinition(t *testing.T) {
	if got := definitionFingerprint(generation173Statements()); got != generation173Definition {
		t.Fatalf("prior generation fingerprint %s, want %s", got, generation173Definition)
	}
}

func TestGeneration172UpgradeAndCreatorRenameIntegration(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	pool := newBaselineTestDatabase(t, ctx)
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	installPriorSchema(t, ctx, tx, 172, generation172Definition, generation172Statements())
	if _, err = tx.Exec(ctx, `insert into creators(kind,name,normalized_name) values('author','old name','old name');
		insert into mods(project_code,slug,primary_name) values('mod000001','upgrade-mod','Mod');
		insert into modpacks(slug,primary_name) values('upgrade-pack','Pack');
		insert into content_creator_bindings(subject_type,subject_id,creator_id)
		select route.entity_type,route.internal_id,creator.id from public_routes route cross join creators creator
		where route.entity_type in ('mod','modpack') and creator.name='old name';
		delete from search_index_queue`); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err = Initialize(ctx, pool); err == nil {
		t.Fatal("API startup accepted an unmigrated database")
	}
	if err = InitializeOrUpgrade(ctx, pool); err != nil {
		t.Fatal(err)
	}
	assertProjectQueue := func(want int) {
		t.Helper()
		var count int
		if err := pool.QueryRow(ctx, `select count(*) from search_index_queue where document_type in ('mod','modpack') and operation='upsert'`).Scan(&count); err != nil || count != want {
			t.Fatalf("queued projects=%d want=%d err=%v", count, want, err)
		}
	}
	assertProjectQueue(2)
	if _, err = pool.Exec(ctx, `delete from search_index_queue; update creators set name=name where name='old name'`); err != nil {
		t.Fatal(err)
	}
	assertProjectQueue(0)
	if _, err = pool.Exec(ctx, `update creators set name='new name' where name='old name'`); err != nil {
		t.Fatal(err)
	}
	assertProjectQueue(2)
	if _, err = pool.Exec(ctx, "delete from search_index_queue"); err != nil {
		t.Fatal(err)
	}
	if err = InitializeOrUpgrade(ctx, pool); err != nil {
		t.Fatal(err)
	}
	assertProjectQueue(0)
	fresh := newBaselineTestDatabase(t, ctx)
	if err = Initialize(ctx, fresh); err != nil {
		t.Fatal(err)
	}
	var upgradedFP, newFP string
	if err = pool.QueryRow(ctx, "select catalog_fingerprint from schema_metadata where generation=$1", schemaGeneration).Scan(&upgradedFP); err != nil {
		t.Fatal(err)
	}
	if err = fresh.QueryRow(ctx, "select catalog_fingerprint from schema_metadata").Scan(&newFP); err != nil || newFP != upgradedFP {
		t.Fatalf("fresh and upgraded catalogs differ: %s %s %v", newFP, upgradedFP, err)
	}
}

func installPriorSchema(t *testing.T, ctx context.Context, tx pgx.Tx, generation int, definition string, statements []string) {
	t.Helper()
	if _, err := tx.Exec(ctx, "set local search_path=public,pg_temp"); err != nil {
		t.Fatal(err)
	}
	for _, ddl := range statements {
		if _, err := tx.Exec(ctx, ddl); err != nil {
			t.Fatal(err)
		}
	}
	if err := seedNewDatabase(ctx, tx); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, schemaMetadataDDL); err != nil {
		t.Fatal(err)
	}
	prior, err := fingerprintColumns(ctx, tx, "public", generation >= 177, false, generation >= 180)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `insert into schema_metadata(generation,definition_fingerprint,catalog_fingerprint,admin_bootstrapped)
		values($1,$2,$3,false)`, generation, definition, prior); err != nil {
		t.Fatal(err)
	}
}

func TestGeneration173UpgradeAddsReportIndexesAndEmailFanoutsIntegration(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	pool := newBaselineTestDatabase(t, ctx)
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	installPriorSchema(t, ctx, tx, 173, generation173Definition, generation173Statements())
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err = Initialize(ctx, pool); err == nil {
		t.Fatal("startup accepted the previous schema")
	}
	for range 2 {
		if err = InitializeOrUpgrade(ctx, pool); err != nil {
			t.Fatal(err)
		}
	}
	var installed bool
	if err = pool.QueryRow(ctx, `select generation=$1 and definition_fingerprint=$2 and
		to_regclass('idx_comments_report_context_before') is not null and to_regclass('idx_comments_report_context_after') is not null
		and to_regclass('broadcast_email_fanouts') is not null from schema_metadata`,
		schemaGeneration, definitionFingerprint(schemaInstallationStatements())).Scan(&installed); err != nil || !installed {
		t.Fatalf("installation complete=%t err=%v", installed, err)
	}
}

func TestFrozenInstallInputs(t *testing.T) {
	for _, item := range []struct {
		gen        int
		statements []string
		expected   string
	}{
		{172, generation172Statements(), generation172Definition},
		{173, generation173Statements(), generation173Definition},
		{174, generation174Statements(), generation174Definition},
		{175, append(generation174Statements(), generation175UpgradeStatements()...), "0abc51409db422697e4e350450e4293c6dcdaf84c3d04eda1d6791515471c988"},
		{176, generation176Baseline(), generation176Definition},
	} {
		if fp := definitionFingerprint(item.statements); fp != item.expected {
			t.Errorf("changed definition %d: %s", item.gen, fp)
		}
	}
}
