package database

import "testing"

func TestLogicalRestorePreservesLiveColumnOrderIntegration(t *testing.T) {
	ctx := t.Context()
	pool := newBaselineTestDatabase(t, ctx)
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	fingerprint := func(ddl string) (string, string) {
		t.Helper()
		if _, err := tx.Exec(ctx, ddl); err != nil {
			t.Fatal(err)
		}
		current, err := catalogFingerprint(ctx, tx, "public")
		if err != nil {
			t.Fatal(err)
		}
		prior, err := catalogFingerprintVersion(ctx, tx, "public", true)
		if err != nil {
			t.Fatal(err)
		}
		return current, prior
	}
	source, physical := fingerprint("create table restore_probe(a integer,gap text,b integer not null);alter table restore_probe drop column gap")
	restored, compact := fingerprint("drop table restore_probe;create table restore_probe(a integer,b integer not null)")
	if source != restored || physical == compact {
		t.Fatal("logical restore or upgrade fingerprint mismatch")
	}
	for _, ddl := range []string{"drop table restore_probe;create table restore_probe(b integer not null,a integer)", "drop table restore_probe;create table restore_probe(a integer,b integer)", "alter table restore_probe drop column a"} {
		if got, _ := fingerprint(ddl); got == source {
			t.Fatalf("missed drift after %s", ddl)
		}
	}
}
