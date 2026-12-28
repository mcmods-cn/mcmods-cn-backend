package database

import "testing"

func TestF03Generation182Upgrade(t *testing.T) {
	verifyCommunityUpgrade(t, 182, generation182Definition, 2)
}
func TestF05Generation183Upgrade(t *testing.T) {
	verifyCommunityUpgrade(t, 183, generation183Definition, 1)
}
func verifyCommunityUpgrade(t *testing.T, source int, definition string, steps int) {
	statements := schemaInstallationStatements()
	if statements[len(statements)-1] != community184 || statements[len(statements)-2] != runtime183 {
		t.Fatal("unexpected migration order")
	}
	previous := statements[:len(statements)-steps]
	if definitionFingerprint(previous) != definition {
		t.Fatalf("generation %d definition drift", source)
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
	if _, err = tx.Exec(ctx, `insert into schema_metadata values(true,$1,$2,$3,false,now())`, source, definition, fp); err != nil {
		t.Fatal(err)
	}
	// A logical restore must pass the operator's preflight before it can
	// rebase notification receipts and enter the normal upgrade path.
	if err = checkUpgradeSource(ctx, tx, source); err != nil {
		t.Fatalf("generation %d restore preflight: %v", source, err)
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
