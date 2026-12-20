package searchindex

import (
	"context"
	"mcmods-cn-backend/internal/config"
	"net/http/httptest"
	"os"
	"testing"
	"time"
)

func TestIndependentReaderRecoversWithoutLocalWriterIntegration(t *testing.T) {
	if os.Getenv("MCMODS_RUN_DB_INTEGRATION") != "1" {
		t.Skip("requires registered database")
	}
	ctx := t.Context()
	db := newTEST030IsolatedDatabase(t, ctx)
	ts := newTEST030Typesense(t)
	srv := httptest.NewServer(ts)
	defer srv.Close()
	cfg := config.TypesenseConfig{Enabled: true, URL: srv.URL, APIKey: "test030", CollectionPrefix: "test030"}
	api := New(cfg)
	reader := NewWorker(db, api)
	assert := func(want bool) {
		t.Helper()
		reader.checkReader(ctx)
		if api.Ready() != want {
			t.Fatalf("ready=%t want %t", api.Ready(), want)
		}
	}
	assert(false)
	if err := NewWorker(db, New(cfg)).rebuild(ctx); err != nil {
		t.Fatal(err)
	}
	assert(true)
	other := New(cfg)
	lifetime, stop := context.WithCancel(ctx)
	defer stop()
	StartReader(lifetime, db, other)
	for deadline := time.Now().Add(7 * time.Second); !other.Ready(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("API read-only monitor did not discover committed projections")
		}
	}
	stop()
	for deadline := time.Now().Add(time.Second); other.Ready(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("reader did not withdraw readiness")
		}
	}
	api.readerUntil.Store(time.Now().Add(-time.Second).UnixNano())
	if api.Ready() {
		t.Fatal("expired sample")
	}
	alias := api.Alias("creators")
	old := ts.aliasTarget(alias)
	ts.mutex.Lock()
	delete(ts.aliases, alias)
	ts.mutex.Unlock()
	assert(false)
	ts.mutex.Lock()
	ts.aliases[alias] = old
	ts.mutex.Unlock()
	assert(true)
	if _, err := db.Exec(ctx, "update search_index_state set schema_version=schema_version+1"); err != nil {
		t.Fatal(err)
	}
	assert(false)
	if ts.totalCreatesForVersion(projectionSchemaVersion) != len(searchRegistry) {
		t.Fatal("reader rebuilt index")
	}
}
