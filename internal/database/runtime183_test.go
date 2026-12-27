package database

import "testing"

func TestF03Generation182Upgrade(t *testing.T) {
	statements := schemaInstallationStatements()
	if statements[len(statements)-1] != runtime183 {
		t.Fatal("unexpected migration order")
	}
	previous := statements[:len(statements)-1]
	if definitionFingerprint(previous) != generation182Definition {
		t.Fatal("generation 182 definition drift")
	}
	ctx := t.Context()
	pool := newBaselineTestDatabase(t, ctx)
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	for i, sql := range previous {
		if _, err = tx.Exec(ctx, sql); err != nil {
			t.Fatalf("statement %d: %v", i, err)
		}
	}
	if err = seedNewDatabase(ctx, tx); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, schemaMetadataDDL); err != nil {
		t.Fatal(err)
	}
	fp, err := catalogFingerprint(ctx, tx, "public")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `insert into schema_metadata values(true,182,$1,$2,false,now())`, generation182Definition, fp); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err = InitializeOrUpgrade(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if err = VerifySchema(ctx, pool); err != nil {
		t.Fatal(err)
	}
}
