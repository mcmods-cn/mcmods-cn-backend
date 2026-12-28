package httpapi

import (
	"context"
	"net/url"
	"os"
	"strings"
	"testing"
)

func TestSimpleProjectParentFacetCursorIsScopeBound(t *testing.T) {
	request, err := parseSimpleProjectParentFacetRequest(url.Values{
		"limit": {"40"}, "selected": {"mod:alpha,modpack:beta"},
	}, "addon", 42)
	if err != nil {
		t.Fatal(err)
	}
	if request.Limit != 40 || len(request.Selected) != 2 || request.Scope == "" {
		t.Fatalf("unexpected request: %#v", request)
	}
	raw := encodeSimpleProjectParentFacetCursor(simpleProjectParentFacetCursor{
		Version: simpleProjectParentFacetCursorVersion,
		Scope:   request.Scope,
		Label:   "alpha",
		Key:     "mod:alpha",
	})
	if _, err = decodeSimpleProjectParentFacetCursor(raw, request.Scope); err != nil {
		t.Fatalf("valid cursor rejected: %v", err)
	}
	foreign, err := parseSimpleProjectParentFacetRequest(url.Values{"limit": {"40"}}, "addon", 43)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = decodeSimpleProjectParentFacetCursor(raw, foreign.Scope); err == nil {
		t.Fatal("cursor was reusable across viewer visibility scopes")
	}
	if _, err = parseSimpleProjectParentFacetRequest(url.Values{"limit": {"101"}}, "addon", 42); err == nil {
		t.Fatal("unbounded parent facet page was accepted")
	}
}

func TestSimpleProjectParentFacetEndpointIsBoundedAndIndependentOfCatalogPage(t *testing.T) {
	serverSource, err := os.ReadFile("server.go")
	if err != nil {
		t.Fatal(err)
	}
	handlerSource, err := os.ReadFile("simple_project_parent_facets.go")
	if err != nil {
		t.Fatal(err)
	}
	server := string(serverSource)
	handler := string(handlerSource)
	for _, required := range []string{
		`GET /api/v1/content-projects/{projectType}/facets/parents`,
		"request.Limit+1", "nextCursor", "hasMore", "o.audience in (0,$2::bigint)",
	} {
		if !strings.Contains(server+handler, required) {
			t.Fatalf("missing parent facet contract %q", required)
		}
	}
	if strings.Contains(handler, "offset") {
		t.Fatal("parent facet endpoint must use stable keyset pagination")
	}
}

func TestSimpleProjectParentFacetTraversesVisibleDistinctOptionsIntegration(t *testing.T) {
	ctx := context.Background()
	db := newTEST018IsolatedDatabase(t, ctx)
	if _, err := db.Exec(ctx, `insert into users(id,username,email,password_hash) select n,'member'||n,n||'@example.test','x' from unnest(array[7,42,77]) n;
 insert into simple_projects(id,project_type,slug,primary_name,review_status,submitted_by)
	select value,'addon','addon-'||value,'Addon '||value,'approved',7 from generate_series(1,125) value;
	insert into mods(id,project_code,slug,primary_name,review_status)
	select value,new_public_id(),'parent-'||lpad(value::text,3,'0'),'Parent '||lpad(value::text,3,'0'),'approved' from generate_series(1,125) value;
	insert into simple_project_parent_refs(id,project_id,target_type,target_id,raw_identifier)
	select value,value,'mod',value,'' from generate_series(1,125) value;
	insert into simple_project_parent_refs(id,project_id,target_type,target_id,raw_identifier) values(1001,2,'mod',1,''),(1004,2,'mod',null,'parent-001');
 update mods set primary_name='Zulu parent' where id=120;
	insert into simple_projects(id,project_type,slug,primary_name,review_status,submitted_by) values(1001,'addon','own-pending','Own pending','pending',42),(1002,'addon','hidden-pending','Hidden pending','pending',77);
	insert into simple_project_parent_refs(id,project_id,target_type,target_id,raw_identifier) values(1002,1001,'plugin',null,'own-parent'),(1003,1002,'plugin',null,'hidden-parent')`); err != nil {
		t.Fatal(err)
	}
	server := &Server{db: db}
	seen := map[string]struct{}{}
	cursor := ""
	pages := 0
	for {
		request, err := parseSimpleProjectParentFacetRequest(url.Values{
			"limit": {"50"}, "cursor": {cursor}, "selected": {"mod:parent-001,mod:parent-120"},
		}, "addon", 42)
		if err != nil {
			t.Fatal(err)
		}
		page, err := server.loadSimpleProjectParentFacetPage(ctx, request)
		if err != nil {
			t.Fatal(err)
		}
		pages++
		for _, item := range page.Items {
			if _, duplicate := seen[item.Key]; duplicate {
				t.Fatalf("parent facet repeated across pages: %s", item.Key)
			}
			seen[item.Key] = struct{}{}
		}
		if len(page.SelectedItems) != 2 || page.SelectedItems[0] != (simpleProjectParentFacetItem{"mod:parent-001", "Parent 001"}) ||
			page.SelectedItems[1] != (simpleProjectParentFacetItem{"mod:parent-120", "Zulu parent"}) {
			t.Errorf("selected parent labels do not match the two visible identities: %v", page.SelectedItems)
		}

		if page.NextCursor == "" {
			if page.HasMore {
				t.Fatal("terminal facet page still reports more rows")
			}
			break
		}
		if !page.HasMore {
			t.Fatal("non-terminal facet page omitted hasMore")
		}
		cursor = page.NextCursor
	}
	if pages != 3 || len(seen) != 126 {
		t.Fatalf("pages=%d visible distinct parents=%d, want 3/126", pages, len(seen))
	}
	if _, exists := seen["plugin:hidden-parent"]; exists {
		t.Fatal("another user's pending parent facet was exposed")
	}
	if _, exists := seen["plugin:own-parent"]; !exists {
		t.Fatal("viewer's own pending parent facet was omitted")
	}
}
