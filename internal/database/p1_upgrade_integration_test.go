package database

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func TestGeneration172UpgradeSourceDefinition(t *testing.T) {
	if got := definitionFingerprint(generation172Statements()); got != generation172Definition {
		t.Fatalf("prior generation fingerprint %s, want %s", got, generation172Definition)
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
	prior, err := catalogFingerprint(ctx, tx, "public")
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
