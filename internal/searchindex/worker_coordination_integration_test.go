package searchindex

import (
	"context"
	"errors"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"mcmods-cn-backend/internal/config"
)

func TestSearchDrainDefersClaimWhileAnotherWorkerRebuildsIntegration(t *testing.T) {
	if os.Getenv("MCMODS_RUN_DB_INTEGRATION") != "1" {
		t.Skip("set MCMODS_RUN_DB_INTEGRATION=1 to verify cross-instance search rebuild coordination")
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	pool := newTEST030IsolatedDatabase(t, ctx)
	provider := newTEST030Typesense(t)
	server := httptest.NewServer(provider)
	defer server.Close()
	client := New(config.TypesenseConfig{
		Enabled: true, URL: server.URL, APIKey: "test", CollectionPrefix: "bug058", Timeout: 2 * time.Second,
	})
	workerA := NewWorker(pool, client)
	workerB := NewWorker(pool, client)
	if _, err := pool.Exec(ctx, `insert into creators(id,kind,name,normalized_name,review_status)
		values(58001,'author','Lease fixture','lease fixture','approved')`); err != nil {
		t.Fatal(err)
	}
	if err := workerA.rebuild(ctx); err != nil {
		t.Fatal(err)
	}
	alias := client.Alias("creators")
	target := provider.aliasTarget(alias)
	id := documentKey("creator", 58001)
	if !provider.documentExists(alias, id) {
		t.Fatal("initial rebuild did not index the creator")
	}
	if _, err := pool.Exec(ctx, `delete from creators where id=58001`); err != nil {
		t.Fatal(err)
	}

	rebuildEntered := make(chan struct{})
	releaseRebuild := make(chan struct{})
	var releaseOnce sync.Once
	allowRebuild := func() { releaseOnce.Do(func() { close(releaseRebuild) }) }
	defer allowRebuild()
	rebuildDone := make(chan error, 1)
	go func() {
		rebuildDone <- workerA.withSearchProjectionLease(ctx, true, func(*Worker) error {
			close(rebuildEntered)
			select {
			case <-releaseRebuild:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})
	}()
	select {
	case <-rebuildEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("first worker did not acquire the rebuild lease")
	}

	drained := make(chan error, 1)
	go func() { drained <- workerB.drain(ctx) }()
	select {
	case drainErr := <-drained:
		if drainErr != nil {
			t.Fatal(drainErr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("contending drain waited for the rebuild lease")
	}
	var attempts int
	if err := pool.QueryRow(ctx, `select attempts from search_index_queue where document_type='creator' and document_id=58001 and operation='delete'`).Scan(&attempts); err != nil {
		t.Fatal(err)
	}
	_, _, deleted := provider.mutationCounts()
	if attempts != 0 || deleted != 0 || !provider.documentExists(alias, id) {
		t.Fatalf("queue changed under rebuild lease: attempts=%d Typesense deletes=%d", attempts, deleted)
	}
	allowRebuild()
	select {
	case err := <-rebuildDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("first worker did not release the rebuild lease")
	}
	if err := workerB.drain(ctx); err != nil {
		t.Fatal(err)
	}
	var remaining int
	if err := pool.QueryRow(ctx, `select count(*) from search_index_queue`).Scan(&remaining); err != nil {
		t.Fatal(err)
	}
	_, _, deleted = provider.mutationCounts()
	if remaining != 0 || deleted != 1 || provider.documentExists(alias, id) {
		t.Fatalf("queue was not drained after rebuild: remaining=%d Typesense deletes=%d", remaining, deleted)
	}
	if ok, err := workerB.markerCurrent(ctx, target); err != nil || !ok {
		t.Fatalf("checkpoint after deletion: current=%t err=%v", ok, err)
	}

	failedWrite := errors.New("projection write failed")
	err := workerA.withSearchProjectionLease(ctx, true, func(leased *Worker) error {
		var released bool
		if err := leased.db.QueryRow(ctx, `select pg_advisory_unlock(hashtext($1))`, searchProjectionRebuildLock).Scan(&released); err != nil || !released {
			t.Fatalf("projection write lost its pinned lease: %t, %v", released, err)
		}
		return failedWrite
	})
	if !errors.Is(err, failedWrite) || !strings.Contains(err.Error(), "not held") {
		t.Fatalf("search worker lost operation or unlock error: %v", err)
	}
}
