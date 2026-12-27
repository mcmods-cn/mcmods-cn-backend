package searchindex

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"mcmods-cn-backend/internal/config"
)

func TestSearchUsesAliasAndDecodesFacets(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-TYPESENSE-API-KEY") != "test-key" {
			t.Fatalf("missing Typesense API key")
		}
		if r.URL.Path != "/collections/test_creators/documents/search" {
			t.Fatalf("unexpected search path %q", r.URL.Path)
		}
		if r.URL.Query().Get("facet_by") != "kind" || r.URL.Query().Get("filter_by") != "internal_id:>0 && (review_status:=approved)" {
			t.Fatalf("unexpected search query %q", r.URL.RawQuery)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"found":2,"hits":[{"document":{"internal_id":17}},{"document":{"internal_id":23}}],"facet_counts":[{"field_name":"kind","counts":[{"value":"author","count":1},{"value":"team","count":1}]}]}`))
	}))
	defer server.Close()

	client := New(config.TypesenseConfig{Enabled: true, URL: server.URL, APIKey: "test-key", CollectionPrefix: "test", Timeout: time.Second})
	client.SetReady(true)
	result, err := client.Search(context.Background(), SearchRequest{
		Collection: "creators", Query: "mek", QueryBy: []string{"name", "text"},
		FilterBy: "review_status:=approved", FacetBy: []string{"kind"}, Page: 1, PerPage: 20,
	})
	if err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	if result.Found != 2 || len(result.IDs) != 2 || result.IDs[0] != 17 || result.IDs[1] != 23 {
		t.Fatalf("unexpected search result %#v", result)
	}
	if result.Facets["kind"]["author"] != 1 || result.Facets["kind"]["team"] != 1 {
		t.Fatalf("unexpected facets %#v", result.Facets)
	}
}

func TestImportDocumentsReportsPerDocumentFailure(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/collections/projects/documents/import" {
			t.Fatalf("unexpected import request %s %s", r.Method, r.URL.Path)
		}
		if r.URL.Query().Get("action") != "upsert" || !strings.HasPrefix(r.Header.Get("Content-Type"), "text/plain") {
			t.Fatalf("unexpected import metadata")
		}
		_, _ = w.Write([]byte("{\"success\":true}\n{\"success\":false,\"error\":\"bad document\"}\n"))
	}))
	defer server.Close()

	client := New(config.TypesenseConfig{Enabled: true, URL: server.URL, APIKey: "test-key", Timeout: time.Second})
	err := client.ImportDocuments(context.Background(), "projects", []map[string]any{{"id": "mod_1"}, {"id": "mod_2"}})
	if err == nil || strings.Contains(err.Error(), "bad document") || !strings.Contains(err.Error(), "rejected") {
		t.Fatalf("ImportDocuments() error = %v", err)
	}
}

func TestSearchDocumentIDPageQueriesUseStableKeysets(t *testing.T) {
	for _, documentType := range []string{"mod", "modpack", "simple_project", "community_post", "creator", "resource", "server"} {
		query, err := searchDocumentIDPageQuery(documentType)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(query, ">$1") || !strings.Contains(query, "order by") || !strings.Contains(query, "limit $2") {
			t.Errorf("%s ID page is not a stable keyset: %s", documentType, query)
		}
	}
}

func TestSearchMarksClientUnavailableOnServerFailure(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "temporarily unavailable", http.StatusServiceUnavailable)
	}))
	defer server.Close()
	client := New(config.TypesenseConfig{Enabled: true, URL: server.URL, APIKey: "test-key", CollectionPrefix: "test", Timeout: time.Second})
	client.SetReady(true)
	_, err := client.Search(context.Background(), SearchRequest{Collection: "projects", Query: "test", QueryBy: []string{"names"}})
	if err == nil || client.Ready() {
		t.Fatalf("Search() error = %v, ready = %v", err, client.Ready())
	}
}

func TestSearchRejectsRedirectFromConfiguredEndpoint(t *testing.T) {
	var followed atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/collections/test_projects/documents/search" {
			http.Redirect(w, r, "/next", http.StatusTemporaryRedirect)
			return
		}
		followed.Store(true)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	client := New(config.TypesenseConfig{Enabled: true, URL: server.URL, CollectionPrefix: "test", Timeout: time.Second})
	client.SetReady(true)
	_, err := client.Search(context.Background(), SearchRequest{Collection: "projects", Query: "example", QueryBy: []string{"names"}})
	if !errors.Is(err, ErrUnavailable) || client.Ready() || followed.Load() {
		t.Fatalf("unexpected redirect result: error=%v ready=%v followed=%v", err, client.Ready(), followed.Load())
	}
}

func TestCanceledSearchLeavesHealthyClientAvailable(t *testing.T) {
	arrived := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("q") == "first" {
			close(arrived)
			<-r.Context().Done()
			return
		}
		_, _ = w.Write([]byte(`{"found":1,"hits":[{"document":{"internal_id":9}}]}`))
	}))
	defer server.Close()
	client := New(config.TypesenseConfig{Enabled: true, URL: server.URL, Timeout: 5 * time.Second})
	client.SetReady(true)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	first := make(chan error, 1)
	req := SearchRequest{Collection: "projects", Query: "first", QueryBy: []string{"names"}}
	go func() {
		_, err := client.Search(ctx, req)
		first <- err
	}()
	select {
	case <-arrived:
	case <-time.After(2 * time.Second):
		t.Fatal("request did not reach provider")
	}
	cancel()
	if err := <-first; !errors.Is(err, context.Canceled) {
		t.Errorf("caller cancellation classification: %v", err)
	}
	if !client.Ready() {
		t.Error("canceling a single search marked the shared provider unavailable")
	}
	req.Query = "second"
	result, err := client.Search(t.Context(), req)
	if err != nil || result.Found != 1 {
		t.Errorf("subsequent independent search: found=%d err=%v", result.Found, err)
	}
}
