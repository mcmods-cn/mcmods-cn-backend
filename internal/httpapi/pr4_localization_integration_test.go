package httpapi

import (
	"github.com/jackc/pgx/v5"
	"testing"
)

func TestHumanBatchPreservesUnchangedOmittedAndCorrectedLanguagesIntegration(t *testing.T) {
	ctx := t.Context()
	pool := newOCT02IsolatedDatabase(t, ctx)
	for _, kind := range []string{"mod", "skin", "blueprint"} {
		t.Run(kind, func(t *testing.T) {
			tx, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(ctx)
			const id int64 = 67891
			if _, err = tx.Exec(ctx, `insert into public_routes(public_id,entity_type,internal_id) values(new_public_id(),$1,$2)`, kind, id); err != nil {
				t.Fatal(err)
			}
			for _, row := range [][]string{{"en-US", "source", "human", ""}, {"fr-FR", "old", "ai", "en-US"}, {"de-DE", "stale", "ai", "en-US"}, {"ja-JP", "untouched", "human", ""}} {
				if _, err = tx.Exec(ctx, `insert into content_localizations(subject_type,subject_id,locale,name,provenance,source_locale,revision_no) values($1,$2,$3,$4,$5,$6,4)`, kind, id, row[0], row[1], row[2], row[3]); err != nil {
					t.Fatal(err)
				}
			}
			var revision int64
			if err = tx.QueryRow(ctx, `insert into content_revisions(aggregate_type,aggregate_key,revision_no,snapshot,snapshot_hash) values('project','test',1,'{}','fixture') returning id`).Scan(&revision); err != nil {
				t.Fatal(err)
			}
			save := func(edits []catalogLocalizationEdit) error {
				if kind == "mod" {
					return publishCatalogLocalizationsTx(ctx, tx, id, "", kind, edits, revision, 0)
				}
				return replaceOwnedAssetLocalizationsTx(ctx, tx, kind, id, revision, 0, "en-US", edits)
			}
			if err = save([]catalogLocalizationEdit{{Locale: "en-US", Name: "source"}}); err != nil {
				t.Fatal(err)
			}
			edits := []catalogLocalizationEdit{{Locale: "en-US", Name: "changed"}, {Locale: "fr-FR", Name: "corrected"}}
			if err = save(edits); err != nil {
				t.Fatal(err)
			}
			if err = save(edits); err != nil {
				t.Fatal(err)
			}
			for locale, want := range map[string]struct {
				n          int
				provenance string
			}{"en-US": {5, "human"}, "fr-FR": {5, "human_corrected"}, "ja-JP": {4, "human"}} {
				var got int
				var prov string
				if err = tx.QueryRow(ctx, "select revision_no,provenance from content_localizations where subject_type=$1 and subject_id=$2 and locale=$3", kind, id, locale).Scan(&got, &prov); err != nil || got != want.n || prov != want.provenance {
					t.Fatalf("%s: %d %s %v", locale, got, prov, err)
				}
			}
			var n int
			if err = tx.QueryRow(ctx, "select revision_no from content_localizations where subject_type=$1 and subject_id=$2 and locale='de-DE'", kind, id).Scan(&n); err != pgx.ErrNoRows {
				t.Fatalf("stale AI derivative survived: %v", err)
			}
		})
	}
}
