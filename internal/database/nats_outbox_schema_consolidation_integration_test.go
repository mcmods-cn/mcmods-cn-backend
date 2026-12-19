package database

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"mcmods-cn-backend/internal/config"
)

func TestNATSOutboxFinalShapeInstallsDirectlyIntegration(t *testing.T) {
	if os.Getenv("MCMODS_RUN_DB_INTEGRATION") != "1" {
		t.Skip("set MCMODS_RUN_DB_INTEGRATION=1 to verify the consolidated outbox schema")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	poolConfig, err := pgxpool.ParseConfig(config.Load().DB.ConnString())
	if err != nil {
		t.Fatal(err)
	}
	poolConfig.MaxConns = 1
	poolConfig.MinConns = 1
	pool, err := pgxpool.NewWithConfig(ctx, poolConfig)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	var publicGenerationBefore int
	if err = pool.QueryRow(ctx, `select generation from public.schema_metadata where singleton`).Scan(&publicGenerationBefore); err != nil {
		t.Fatal(err)
	}
	if err = InstallEphemeralSchema(ctx, pool); err != nil {
		t.Fatal(err)
	}
	cleaned := false
	defer func() {
		if !cleaned {
			if dropErr := DropEphemeralSchema(context.Background(), pool); dropErr != nil {
				t.Errorf("drop ephemeral schema: %v", dropErr)
			}
		}
	}()

	rows, err := pool.Query(ctx, `select column_name,is_nullable,column_default
		from information_schema.columns where table_schema=current_schema() and table_name='nats_outbox'
		order by ordinal_position`)
	if err != nil {
		t.Fatal(err)
	}
	type columnFact struct{ nullable, defaultValue string }
	columns := make(map[string]columnFact)
	for rows.Next() {
		var name, nullable string
		var defaultValue *string
		if err = rows.Scan(&name, &nullable, &defaultValue); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		value := ""
		if defaultValue != nil {
			value = *defaultValue
		}
		columns[name] = columnFact{nullable: nullable, defaultValue: value}
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		t.Fatal(err)
	}
	rows.Close()
	want := map[string]columnFact{
		"id":       {"NO", "nextval('nats_outbox_id_seq'::regclass)"},
		"event_id": {"NO", ""}, "operation_id": {"NO", ""}, "delivery_id": {"NO", "''::text"},
		"event_type": {"NO", "''::text"}, "schema_version": {"NO", "1"},
		"subject": {"NO", ""}, "aggregate_type": {"NO", ""}, "aggregate_id": {"NO", ""},
		"trace_id": {"NO", "''::text"}, "payload": {"NO", ""}, "occurred_at": {"NO", "now()"},
		"status": {"NO", "'pending'::text"}, "available_at": {"NO", "now()"}, "created_at": {"NO", "now()"},
		"published_at": {"YES", ""}, "consumed_at": {"YES", ""}, "check_after": {"YES", ""},
		"locked_at": {"YES", ""}, "locked_by": {"NO", "''::text"}, "attempts": {"NO", "0"},
		"max_attempts": {"NO", "12"}, "last_error": {"NO", "''::text"}, "updated_at": {"NO", "now()"},
	}
	if len(columns) != len(want) {
		t.Fatalf("nats_outbox columns=%d want=%d: %v", len(columns), len(want), columns)
	}
	for name, expected := range want {
		if got := columns[name]; got != expected {
			t.Errorf("column %s=%+v want %+v", name, got, expected)
		}
	}

	var constraintDefinition string
	if err = pool.QueryRow(ctx, `select pg_get_constraintdef(oid) from pg_constraint
		where conrelid='nats_outbox'::regclass and conname='nats_outbox_status_check'`).Scan(&constraintDefinition); err != nil {
		t.Fatal(err)
	}
	for _, status := range []string{"pending", "publishing", "published", "failed", "dead"} {
		if !strings.Contains(constraintDefinition, "'"+status+"'") {
			t.Errorf("status constraint is missing %q: %s", status, constraintDefinition)
		}
	}

	indexRows, err := pool.Query(ctx, `select indexname,indexdef from pg_indexes
		where schemaname=current_schema() and tablename='nats_outbox'`)
	if err != nil {
		t.Fatal(err)
	}
	indexes := make(map[string]string)
	for indexRows.Next() {
		var name, definition string
		if err = indexRows.Scan(&name, &definition); err != nil {
			indexRows.Close()
			t.Fatal(err)
		}
		indexes[name] = strings.ToLower(definition)
	}
	if err = indexRows.Err(); err != nil {
		indexRows.Close()
		t.Fatal(err)
	}
	indexRows.Close()
	for name, fragments := range map[string][]string{
		"idx_nats_outbox_pending":        {"(available_at, id)", "status = any", "published_at is null"},
		"idx_nats_outbox_status_created": {"(status, created_at)"},
		"idx_nats_outbox_aggregate":      {"(aggregate_type, aggregate_id, id)"},
		"outbox_unsettled":               {"(check_after, id)", "consumed_at is null", "published"},
	} {
		definition := indexes[name]
		for _, fragment := range fragments {
			if !strings.Contains(definition, fragment) {
				t.Errorf("index %s is missing %q: %s", name, fragment, definition)
			}
		}
	}

	var eventType, status string
	var schemaVersion, attempts, maxAttempts int
	if err = pool.QueryRow(ctx, `insert into nats_outbox(event_id,subject,aggregate_type,aggregate_id,payload)
		values('schema-direct','test.subject','test','schema-direct','{}')
		returning event_type,schema_version,status,attempts,max_attempts`).
		Scan(&eventType, &schemaVersion, &status, &attempts, &maxAttempts); err != nil {
		t.Fatal(err)
	}
	if eventType != "" || schemaVersion != 1 || status != "pending" || attempts != 0 || maxAttempts != 12 {
		t.Fatalf("outbox defaults eventType=%q schema=%d status=%q attempts=%d max=%d",
			eventType, schemaVersion, status, attempts, maxAttempts)
	}
	if _, err = pool.Exec(ctx, `insert into nats_outbox(event_id,subject,aggregate_type,aggregate_id,payload,status)
		values('schema-invalid','test.subject','test','schema-invalid','{}','unknown')`); err == nil {
		t.Fatal("nats_outbox accepted a status outside the final state machine")
	}

	if err = DropEphemeralSchema(ctx, pool); err != nil {
		t.Fatal(err)
	}
	cleaned = true
	var publicGenerationAfter int
	if err = pool.QueryRow(ctx, `select generation from public.schema_metadata where singleton`).Scan(&publicGenerationAfter); err != nil {
		t.Fatal(err)
	}
	if publicGenerationAfter != publicGenerationBefore {
		t.Fatalf("public generation changed from %d to %d", publicGenerationBefore, publicGenerationAfter)
	}
}
