package searchindex

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"mcmods-cn-backend/internal/config"
)

func TestAliasRecoveryAndOwnedRetirement(t *testing.T) {
	if os.Getenv("MCMODS_RUN_DB_INTEGRATION") != "1" {
		t.Skip("requires PostgreSQL")
	}
	ctx := t.Context()
	db := newTEST030IsolatedDatabase(t, ctx)
	ts := newTEST030Typesense(t)
	var lost, unreadable atomic.Bool
	ts.aliases["owned_projects"] = "foreign"
	ts.collections["foreign"] = map[string]map[string]any{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/aliases/owned_projects" {
			if r.Method == http.MethodPut && lost.CompareAndSwap(false, true) {
				ts.ServeHTTP(httptest.NewRecorder(), r)
				unreadable.Store(true)
				http.Error(w, "PUT reply lost", 504)
				return
			}
			if unreadable.Load() {
				http.Error(w, "no verification", 503)
				return
			}
		}
		ts.ServeHTTP(w, r)
	}))
	defer srv.Close()
	client := New(config.TypesenseConfig{Enabled: true, URL: srv.URL, CollectionPrefix: "owned"})
	worker := NewWorker(db, client)
	if err := worker.rebuild(ctx); err == nil {
		t.Fatal("unverified switch succeeded")
	}
	candidate := ts.aliasTarget("owned_projects")
	if candidate == "foreign" || candidate == "" {
		t.Fatal(candidate)
	}
	var saved string
	if err := db.QueryRow(ctx, `select previous_target from search_index_collections where phase='activating' and collection_name=$1`, candidate).Scan(&saved); err != nil || saved != "foreign" {
		t.Fatal(err, saved)
	}
	unreadable.Store(false)
	if _, err := db.Exec(ctx, `alter table search_index_state add constraint reject_record check(collection_kind<>'projects')`); err != nil {
		t.Fatal(err)
	}
	if err := worker.rebuild(ctx); err == nil {
		t.Fatal("state failure not surfaced")
	}
	if _, err := db.Exec(ctx, `alter table search_index_state drop constraint reject_record`); err != nil {
		t.Fatal(err)
	}
	if err := worker.rebuild(ctx); err != nil {
		t.Fatal(err)
	}
	if ts.aliasTarget("owned_projects") != candidate || ts.totalCreatesForVersion(projectionSchemaVersion) != len(searchRegistry) {
		t.Fatal("active candidate replaced")
	}
	ts.mutex.Lock()
	schema := ts.schemas[candidate]
	schema.Fields[0].Type = "string"
	ts.schemas[candidate] = schema
	ts.aliases["second"] = candidate
	ts.mutex.Unlock()
	worker.checkReader(ctx)
	if client.Ready() {
		t.Fatal("same-name field drift accepted")
	}
	if err := worker.rebuild(ctx); err != nil {
		t.Fatal(err)
	}
	if ts.aliasTarget("owned_projects") == candidate {
		t.Fatal("writer did not repair drift")
	}
	exists := func(k string) bool { ts.mutex.Lock(); defer ts.mutex.Unlock(); _, ok := ts.collections[k]; return ok }
	worker.collectRetired(ctx)
	if !exists(candidate) {
		t.Fatal("deleted during grace period")
	}
	if _, err := db.Exec(ctx, `update search_index_collections set updated_at=now()-interval '2 hours' where phase='retired'`); err != nil {
		t.Fatal(err)
	}
	worker.collectRetired(ctx)
	if !exists(candidate) {
		t.Fatal("deleted another alias target")
	}
	ts.mutex.Lock()
	delete(ts.aliases, "second")
	ts.mutex.Unlock()
	if _, err := db.Exec(ctx, `update search_index_collections set updated_at=now()-interval '2 hours' where phase='retired'`); err != nil {
		t.Fatal(err)
	}
	worker.collectRetired(ctx)
	if exists(candidate) || !exists("foreign") {
		t.Fatal("incorrect retirement ownership")
	}
}

func TestSchemaSortIndexAndPermissionDrift(t *testing.T) {
	want := CollectionSchema{Name: "example", DefaultSortingField: "number", Fields: []Field{{Name: "number", Type: "int64"}}}
	for _, tc := range []struct {
		body   string
		status int
		match  bool
	}{
		{`{"type":"int64","name":"number","index":true,"sort":true}`, 200, true},
		{`{"type":"int64","name":"number","sort":false}`, 200, false},
		{`{"type":"int64","name":"number","index":false}`, 200, false},
		{`{"type":"int64","name":"number","optional":true}`, 200, false},
		{`{}`, 403, false},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(tc.status)
			fmt.Fprintf(w, `{"name":"example","default_sorting_field":"number","fields":[%s]}`, tc.body)
		}))
		c := New(config.TypesenseConfig{Enabled: true, URL: srv.URL})
		match, err := c.matchesSchema(t.Context(), "example", want)
		srv.Close()
		if match != tc.match || tc.status == 200 && err != nil || tc.status == 403 && !isStatus(err, 403) {
			t.Fatal(tc, match, err)
		}
	}
}

func TestPerRowReceiptsAndStaleTokens(t *testing.T) {
	db, ctx := openSearchRebuildIntegrationPool(t, 15*time.Second)
	if _, err := db.Exec(ctx, `create temporary table search_checkpoints(like public.search_checkpoints including all);
 create temporary table search_index_queue(like public.search_index_queue including all);
 insert into search_index_queue(document_type,document_id,operation) values('creator',1,'upsert'),('creator',2,'upsert'),('creator',3,'delete'),('creator',4,'upsert'),('creator',5,'upsert')`); err != nil {
		t.Fatal(err)
	}
	provider := newTEST030Typesense(t)
	provider.collections["creators"] = map[string]map[string]any{"creator_3": {"internal_id": 3}}
	provider.importStatus = func(_ string, doc map[string]any) int {
		switch doc["id"] {
		case "creator_2":
			return http.StatusBadRequest
		case "creator_4":
			return http.StatusServiceUnavailable
		case "creator_5":
			// A newer edit supersedes the successful receipt for id 5.
			if _, err := db.Exec(ctx, `update search_index_queue set updated_at=clock_timestamp()+interval '2 seconds',attempts=0,available_at=now() where document_id=5`); err != nil {
				t.Error(err)
			}
		}
		return 0
	}
	srv := httptest.NewServer(provider)
	defer srv.Close()
	worker := NewWorker(db, New(config.TypesenseConfig{Enabled: true, URL: srv.URL}))
	jobs, err := worker.claim(ctx)
	if err != nil || len(jobs) != 5 {
		t.Fatal(jobs, err)
	}
	registration := searchDocumentRegistration{documentType: "creator", load: func(context.Context, *Worker, []int64) ([]map[string]any, error) {
		var docs []map[string]any
		for _, id := range []int64{2, 1, 4, 5} {
			docs = append(docs, map[string]any{"id": documentKey("creator", id), "internal_id": id})
		}
		return docs, nil
	}}
	if err = worker.syncDocuments(ctx, "creators", registration, jobs); err == nil {
		t.Fatal("missing partial import failure")
	}
	if ok, err := worker.markerCurrent(ctx, "creators"); err != nil || !ok {
		t.Fatalf("successful rows lack a matching checkpoint: %v", err)
	}
	provider.mutex.Lock()
	_, retained := provider.collections["creators"]["creator_3"]
	provider.mutex.Unlock()
	if retained {
		t.Fatal("explicit delete did not settle with the successful imports")
	}
	var ok bool
	if err = db.QueryRow(ctx, `select count(*)=3 and bool_and(case document_id
 when 2 then not isfinite(available_at) and last_error='document_rejected_400'
 when 4 then isfinite(available_at) and available_at>now() and last_error='document_rejected_503'
 when 5 then attempts=0 and last_error='' else false end) from search_index_queue`).Scan(&ok); err != nil || !ok {
		t.Fatal(err, ok)
	}
}

func TestSearchResponseShapeAndWireProjection(t *testing.T) {
	for _, body := range []string{"", "{}", "null", `{"hits":[]}`, `{"found":0}`, `{"found":0,"hits":null}`, `{"found":1,"hits":[{}]}`, strings.Repeat(" ", (8<<20)+1), `{"found":0,"hits":[]}`} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			q := r.URL.Query()
			if q.Get("include_fields") != "internal_id" || q.Get("highlight_fields") != "none" {
				t.Error(q)
			}
			io.WriteString(w, body)
		}))
		c := New(config.TypesenseConfig{Enabled: true, URL: srv.URL})
		c.SetReady(true)
		_, err := c.Search(t.Context(), SearchRequest{Collection: "projects"})
		srv.Close()
		if (err == nil) != (body == `{"found":0,"hits":[]}`) {
			t.Fatalf("bytes=%d error=%v", len(body), err)
		}
	}
}

func TestWideServerCandidatesKeepOnlySortKeys(t *testing.T) {
	const fields = "internal_id,created_at,updated_at,heat_sort_asc,heat_sort_desc,download_count,favorite_count,rating_score,rating_count,view_count,comment_count"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("include_fields") != fields || q.Get("highlight_fields") != "none" || q.Get("enable_highlight_v1") != "false" || q.Get("per_page") != "250" {
			t.Error(q)
		}
		fmt.Fprint(w, `{"found":250,"hits":[`)
		for i := 1; i <= 250; i++ {
			if i > 1 {
				fmt.Fprint(w, ",")
			}
			fmt.Fprintf(w, `{"document":{"internal_id":%d,"heat_sort_desc":%d,"rating_count":%d}}`, i, 2*i, i)
		}
		fmt.Fprint(w, `]}`)
	}))
	defer srv.Close()
	c := New(config.TypesenseConfig{Enabled: true, URL: srv.URL})
	c.SetReady(true)
	r, err := c.Search(t.Context(), SearchRequest{Collection: "servers", Query: "*", PerPage: 250})
	if err != nil || len(r.IDs) != 250 || len(r.Hits) != 250 || r.Hits[249].HeatSortDesc != 500 || r.Hits[249].RatingCount != 250 {
		t.Fatal(err, len(r.IDs))
	}
}

func TestImportBytesAndPartialReceipt(t *testing.T) {
	var size atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		size.Store(int64(len(raw)))
		if !strings.Contains(string(raw), "<>&") {
			t.Error("wrong HTML escape policy")
		}
		fmt.Fprintln(w, `{"success":true}`)
	}))
	defer srv.Close()
	c := New(config.TypesenseConfig{Enabled: true, URL: srv.URL})
	doc := map[string]any{"text": "<>&"}
	n, results := c.importBatches(t.Context(), "projects", []map[string]any{doc})
	if n != size.Load() || errors.Join(results...) != nil {
		t.Fatal(n, size.Load(), results)
	}
	_, results = c.importBatches(t.Context(), "projects", []map[string]any{doc, doc})
	if results[0] == nil || results[1] == nil {
		t.Fatal("partial receipt was misattributed")
	}
}
