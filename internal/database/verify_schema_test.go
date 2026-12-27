package database

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestRuntimeSchemaModeRejectsUnknownActions(t *testing.T) {
	for _, mode := range []string{"upgrade", "bootstrap", "verif", "verify "} {
		if err := PrepareSchema(t.Context(), nil, mode); err == nil || !strings.Contains(err.Error(), "DB_SCHEMA_MODE") {
			t.Fatalf("accepted %q as a startup action: %v", mode, err)
		}
	}
	if err := checkDefinition(schemaGeneration, definitionFingerprint(schemaInstallationStatements())); err != nil {
		t.Fatal(err)
	}
	if checkDefinition(schemaGeneration-1, compiledDefinition()) == nil || checkDefinition(schemaGeneration, strings.Repeat("0", 64)) == nil {
		t.Fatal("accepted stale generation or foreign definition")
	}
}

func TestVerifyOnlySchemaAndPrimarySamplingIntegration(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	pool := newBaselineTestDatabase(t, ctx)
	verify := func(want string) {
		t.Helper()
		err := PrepareSchema(ctx, pool, "verify")
		if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Fatalf("verify returned %v, want %q", err, want)
		}
	}
	verify("not installed")
	var objects int
	if err := pool.QueryRow(ctx, `select count(*) from pg_class where relnamespace='public'::regnamespace`).Scan(&objects); err != nil || objects != 0 {
		t.Fatalf("verify touched the empty database: %d objects, %v", objects, err)
	}
	if err := PrepareSchema(ctx, pool, "auto"); err != nil {
		t.Fatal(err)
	}
	verify("")
	readonly := pool.Config()
	readonly.ConnConfig.RuntimeParams["default_transaction_read_only"] = "on"
	reader, err := pgxpool.NewWithConfig(ctx, readonly)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	if err = VerifySchema(ctx, reader); err != nil {
		t.Fatalf("read-only verification failed: %v", err)
	}
	if err = CheckSchemaGeneration(ctx, reader); err == nil || !strings.Contains(err.Error(), "read-only") {
		t.Fatalf("primary probe accepted a read-only session: %v", err)
	}
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	err = CheckSchemaGeneration(ctx, conn)
	if err == nil {
		err = VerifySchema(ctx, conn)
	}
	conn.Release()
	if err != nil {
		t.Fatal(err)
	}
	maintenance, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer maintenance.Rollback(ctx)
	if _, err = maintenance.Exec(ctx, `select pg_advisory_xact_lock(hashtext('mcmods-cn-schema-migrations'))`); err != nil {
		t.Fatal(err)
	}
	if err = CheckSchemaGeneration(ctx, pool); err == nil || !strings.Contains(err.Error(), "maintenance") {
		t.Fatalf("primary probe ignored migration lock: %v", err)
	}
	if err = maintenance.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	execute := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	execute(`update public.schema_metadata set generation=generation-1`)
	verify("incompatible")
	if err = CheckSchemaGeneration(ctx, pool); err == nil {
		t.Fatal("probe accepted an old generation")
	}
	execute(`update public.schema_metadata set generation=$1, definition_fingerprint=repeat('0',64)`, schemaGeneration)
	verify("definition differs")
	if err = CheckSchemaGeneration(ctx, pool); err == nil {
		t.Fatal("probe accepted definition drift")
	}
	execute(`update public.schema_metadata set definition_fingerprint=$1`, compiledDefinition())
	execute(`alter table public.notifications disable trigger trg_notifications_revision`)
	verify("catalog differs")
	execute(`alter table public.notifications enable trigger trg_notifications_revision`)
	verify("")
	execute(`delete from public.schema_metadata`)
	verify("read installed schema")
	if err = CheckSchemaGeneration(ctx, pool); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("missing singleton row: %v", err)
	}
}

func TestOperatorInterruptedUpgradeRollsBackBeforeRetryIntegration(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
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
	// Finish the independently durable concurrent build before opening an old
	// snapshot. PostgreSQL waits for old snapshots at the end of CREATE INDEX
	// CONCURRENTLY, so holding one during preparation would mask the ALTER.
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	err = prepareOperationColumns(ctx, conn, 174)
	if err == nil {
		err = prepareSearch181(ctx, conn, 174)
	}
	conn.Release()
	if err != nil {
		t.Fatal(err)
	}
	barrier, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer barrier.Rollback(ctx)
	if _, err = barrier.Exec(ctx, `lock public.notification_translations in access share mode`); err != nil {
		t.Fatal(err)
	}
	run, stop := context.WithCancel(ctx)
	defer stop()
	result := make(chan error, 1)
	go func() { result <- InitializeOrUpgrade(run, pool) }()
	// The blocked ALTER follows the first ALTER and CREATE INDEX in generation
	// 175. Do not cancel until PostgreSQL confirms this exact interleaving.
	for {
		var waiting bool
		if err = barrier.QueryRow(ctx, `select exists(
			select 1 from pg_locks where relation='public.notification_translations'::regclass
			and database=(select oid from pg_database where datname=current_database())
			and mode='AccessExclusiveLock' and not granted)`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			break
		}
		select {
		case err := <-result:
			t.Fatalf("upgrade did not reach the expected DDL: %v", err)
		case <-time.After(10 * time.Millisecond):
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	stop()
	if err = <-result; !errors.Is(err, context.Canceled) {
		t.Fatalf("interrupted migration reported %v", err)
	}
	if err = barrier.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err = VerifySchema(ctx, pool); err == nil || !strings.Contains(err.Error(), "generation 174") {
		t.Fatalf("verification accepted or changed interrupted source: %v", err)
	}
	var intact bool
	if err = pool.QueryRow(ctx, `select generation=174 and definition_fingerprint=$1
		and not exists(select 1 from pg_attribute where attrelid='ai_tasks'::regclass and attname='retry_of_task_uid')
		and to_regclass('idx_ai_tasks_business_retry') is null
 and to_regclass('pending181_catalog_search_resources') is not null from schema_metadata`, generation174Definition).Scan(&intact); err != nil || !intact {
		t.Fatalf("failed DDL leaked changes: %v", err)
	}
	for range 2 {
		if err = InitializeOrUpgrade(ctx, pool); err != nil {
			t.Fatal(err)
		}
	}
	if err = VerifySchema(ctx, pool); err != nil {
		t.Fatal(err)
	}
}
