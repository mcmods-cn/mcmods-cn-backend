package httpapi

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"testing"

	"github.com/jackc/pgx/v5"
)

type recipeResourceQueryCounter struct {
	pgx.Tx
	queries int
}

func (tx *recipeResourceQueryCounter) Query(ctx context.Context, query string, args ...any) (pgx.Rows, error) {
	tx.queries++
	return tx.Tx.Query(ctx, query, args...)
}

func TestRecipeResourcesBatchAndTagMemberSourcesIntegration(t *testing.T) {
	f := newTEST013Fixture(t)
	dbtx, err := f.db.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer dbtx.Rollback(f.ctx)
	tx := &recipeResourceQueryCounter{Tx: dbtx}
	if _, err = tx.Exec(f.ctx, `create temporary table catalog_entities(id bigint,public_id text,entity_type text,status text);
		create temporary table game_resources(entity_id bigint);
		insert into catalog_entities values(1,'aaaaaaaaa','resource','active'),(2,'bbbbbbbbb','resource','active');
		insert into game_resources values(1),(2)`); err != nil {
		t.Fatal(err)
	}
	bindings := map[string]catalogRecipeBindingEdit{
		"input":  {Candidates: []catalogRecipeCandidateEdit{{ResourcePublicID: " BBBBBBBBB "}, {ResourcePublicID: "aaaaaaaaa"}}},
		"output": {Candidates: []catalogRecipeCandidateEdit{{ResourcePublicID: "bbbbbbbbb"}, {RawResourceID: "raw"}}},
	}
	ids, err := resolveRecipeBindingResourcesTx(f.ctx, tx, bindings, []string{"input", "output"})
	if err != nil || !reflect.DeepEqual(ids, map[string]int64{"aaaaaaaaa": 1, "bbbbbbbbb": 2}) || tx.queries != 1 {
		t.Fatalf("resolved=%v queries=%d err=%v", ids, tx.queries, err)
	}
	bindings["output"] = catalogRecipeBindingEdit{Candidates: []catalogRecipeCandidateEdit{{ResourcePublicID: "notactive"}}}
	if _, err = resolveRecipeBindingResourcesTx(f.ctx, tx, bindings, []string{"output"}); !errors.Is(err, errCatalogEditorReference) {
		t.Fatalf("missing resource: %v", err)
	}
	var canonical map[string]any
	for _, imported := range []bool{false, true} {
		rows, err := tx.Query(f.ctx, `select 1::bigint,'aaaaaaaaa','minecraft.item','game:block','game','',3,'zh-CN','icon','rev','path','source-mod','{"zh-CN":"名字","en-US":"Name"}'::jsonb,$1::boolean,1`, imported)
		if err != nil {
			t.Fatal(err)
		}
		var count int
		items, err := collectCatalogTagMembers(rows, "en-US", "zh-CN", &count)
		if err != nil || len(items) != 1 || count != 1 {
			t.Fatalf("items=%d err=%v", len(items), err)
		}
		item := items[0]
		if item["name"] != "Name" || item["ordinal"] != 3 || item["iconUrl"] != "/api/v1/catalog/resources/aaaaaaaaa/icon" {
			t.Fatalf("tag member: %v", item)
		}
		if imported {
			if item["source"] != "import" {
				t.Fatalf("missing import source: %v", item)
			}
			delete(item, "source")
			if !reflect.DeepEqual(item, canonical) {
				t.Fatalf("import=%v canonical=%v", item, canonical)
			}
		} else {
			if _, exposed := item["source"]; exposed {
				t.Fatalf("canonical source field: %v", item)
			}
			canonical = item
		}
	}
}

func TestApprovedModCreatesAssociationsOnceIntegration(t *testing.T) {
	f := newTEST013Fixture(t)
	grantTEST044Permissions(t, f.ctx, f.db, f.userIDs[f.editor], "project.create", "content.no-review")
	if _, err := f.db.Exec(f.ctx, `create table creation_identifier_writes(identifier text not null);
		create function log_creation_identifier_write() returns trigger language plpgsql as $$
			begin insert into creation_identifier_writes values(new.identifier); return new; end $$;
		create trigger creation_identifier_write after insert on mod_identifiers for each row execute function log_creation_identifier_write()`); err != nil {
		t.Fatal(err)
	}
	input := revisionOutcomeInput()
	input.SiteID = "single-associations"
	input.Tags = []string{"tools"}
	input.Links = []modLinkPayload{{Type: "official", URL: "https://example.invalid/"}}
	created := decodeTEST022Data[modResponse](t, f.require(t, f.editor, http.MethodPost, "/api/v1/mods", input, http.StatusCreated))
	if created.ReviewStatus != "approved" || created.PublishedRevisionID == nil || len(created.ModIDs) != 1 || len(created.Tags) != 1 || len(created.Links) != 1 || len(created.Compatibilities) != 1 {
		t.Fatalf("creation response: %#v", created)
	}
	var count int
	if err := f.db.QueryRow(f.ctx, `select count(*) from creation_identifier_writes where identifier=$1`, input.ModIDs[0].Identifier).Scan(&count); err != nil || count != 1 {
		t.Fatalf("identifier writes=%d err=%v", count, err)
	}
	input.SiteID = "duplicate-associations"
	f.require(t, f.editor, http.MethodPost, "/api/v1/mods", input, http.StatusConflict)
}

func TestSkinPublicIDsUseCatalogFormat(t *testing.T) {
	for input, want := range map[string]string{
		"  ABC12Def9 ": "abc12def9", "123456789": "123456789", "12345678": "", "1234567890": "", "abc123_45": "", "字bc123456": "",
	} {
		if got := normalizedSkinPublicID(input); got != want {
			t.Errorf("normalizedSkinPublicID(%q)=%q, want %q", input, got, want)
		}
	}
}

func TestMetricReferencesUsePublishedCommunityPathsIntegration(t *testing.T) {
	f := newTEST013Fixture(t)
	if _, err := f.db.Exec(f.ctx, `with posts as (
		insert into community_posts(kind,category,author_id,title,source_locale,severity,review_status,published_at)
		select kind,'general',$1,kind,'en-US',case when kind='issue' then 'minor' else '' end,'approved',now()
		from unnest(array['tutorial','issue','news','discussion']) kind returning id
	)
	insert into community_post_project_refs(post_id,target_type,target_id) select id,'mod',$2 from posts`, f.userIDs[f.editor], f.modID); err != nil {
		t.Fatal(err)
	}
	server := &Server{db: f.db}
	items, err := server.loadMetricReferences(f.ctx, metricTarget{Type: "mod", InternalID: f.modID}, "en-US")
	if err != nil || len(items) != 4 {
		t.Fatalf("references=%d err=%v", len(items), err)
	}
	prefix := map[string]string{"tutorial": "/tutorials/", "issue": "/issues/", "news": "/news/", "discussion": "/discussions/"}
	for _, item := range items {
		if item.URL != prefix[item.Kind]+item.ID {
			t.Errorf("%s URL=%q, id=%q", item.Kind, item.URL, item.ID)
		}
	}
}
