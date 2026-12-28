package searchindex

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"

	"mcmods-cn-backend/internal/config"
	"mcmods-cn-backend/internal/database"
)

func TestSearchProjectionRetainsLatestCreatorNameAcrossWorkersIntegration(t *testing.T) {
	if os.Getenv("MCMODS_RUN_DB_INTEGRATION") != "1" {
		t.Skip("enable the owned PostgreSQL fixture for search projection ordering")
	}
	// Install the complete schema before starting the projection's own deadline.
	setupStarted := time.Now()
	setup, stopSetup := context.WithTimeout(t.Context(), time.Minute)
	fixture, err := database.NewIsolatedTestSchema(setup, config.Load().DB.ConnString(), 4)
	stopSetup()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		if err := fixture.Close(cleanup); err != nil {
			t.Error(err)
		}
	})
	t.Logf("installed isolated schema in %s", time.Since(setupStarted))
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	pool := fixture.Pool
	if _, err := pool.Exec(ctx, `truncate search_index_queue`); err != nil {
		t.Fatal(err)
	}
	// Build the active collection, alias and paired checkpoint before queuing
	// the first edit. Both workers must use that same physical collection.
	provider := newTEST030Typesense(t)
	server := httptest.NewServer(provider)
	defer server.Close()
	client := New(config.TypesenseConfig{
		Enabled: true, URL: server.URL, CollectionPrefix: "order", Timeout: 8 * time.Second,
	})
	workerA, workerB := NewWorker(pool, client), NewWorker(pool, client)
	if err := workerA.rebuild(ctx); err != nil {
		t.Fatal(err)
	}
	target := provider.aliasTarget(client.Alias("creators"))
	var creatorID int64
	const previousName, currentName = "Previous author name", "Current author name"
	if err := pool.QueryRow(ctx, `insert into creators(kind,name,normalized_name,review_status)
		values('author',$1,lower($1),'approved') returning id`, previousName).Scan(&creatorID); err != nil {
		t.Fatal(err)
	}

	previousAtProvider := make(chan struct{})
	releasePrevious := make(chan struct{})
	var releaseOnce sync.Once
	allowPrevious := func() { releaseOnce.Do(func() { close(releasePrevious) }) }
	defer allowPrevious()
	var applied []string
	provider.mutex.Lock()
	provider.importStatus = func(collection string, doc map[string]any) int {
		if doc["id"] == "mcmods_checkpoint" {
			return 0
		}
		if collection != target || doc["id"] != documentKey("creator", creatorID) {
			t.Errorf("unexpected import %s/%v", collection, doc["id"])
			return http.StatusBadRequest
		}
		name, _ := doc["name"].(string)
		if name == previousName {
			close(previousAtProvider)
			select {
			case <-releasePrevious:
			case <-ctx.Done():
				return http.StatusRequestTimeout
			}
		}
		applied = append(applied, name)
		return 0
	}
	provider.mutex.Unlock()
	firstDone := make(chan error, 1)
	go func() { firstDone <- workerA.drain(ctx) }()
	select {
	case <-previousAtProvider:
	case err := <-firstDone:
		t.Fatalf("previous worker returned before its write reached the provider: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if _, err := pool.Exec(ctx, `update creators set name=$2,normalized_name=lower($2),updated_at=clock_timestamp() where id=$1`, creatorID, currentName); err != nil {
		t.Fatal(err)
	}
	if err := workerB.drain(ctx); err != nil {
		t.Fatal(err)
	}
	allowPrevious()
	if err := <-firstDone; err != nil {
		t.Fatal(err)
	}
	// The losing worker polls again after the active projection writer releases
	// its lease. A newer committed title must remain queued until that poll.
	if err := workerB.drain(ctx); err != nil {
		t.Fatal(err)
	}
	var authoritative string
	var pending int
	if err := pool.QueryRow(ctx, `select name,(select count(*) from search_index_queue where document_type='creator' and document_id=$1) from creators where id=$1`, creatorID).Scan(&authoritative, &pending); err != nil {
		t.Fatal(err)
	}
	provider.mutex.Lock()
	defer provider.mutex.Unlock()
	if authoritative != currentName || pending != 0 || len(applied) != 2 || applied[len(applied)-1] != currentName {
		t.Fatalf("creator projection after both acknowledgements: PostgreSQL name=%q pending=%d applied=%q", authoritative, pending, applied)
	}
}

func TestCreatorRenameRefreshesBoundProjectDocumentsIntegration(t *testing.T) {
	if os.Getenv("MCMODS_RUN_DB_INTEGRATION") != "1" {
		t.Skip("enable the owned PostgreSQL fixture for project projections")
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	pool := newTEST030IsolatedDatabase(t, ctx)
	if _, err := pool.Exec(ctx, `insert into creators(kind,name,normalized_name,review_status)
		values('author','Previous author','previous author','approved');
		insert into mods(project_code,slug,primary_name,review_status) values('rename001','rename-mod','Mod','approved');
		insert into modpacks(slug,primary_name,review_status) values('rename-pack','Pack','approved');
		insert into simple_projects(project_type,slug,primary_name,review_status) values('plugin','rename-plugin','Plugin','approved');
 insert into content_creator_bindings(subject_type,subject_id,creator_id,status)
		select route.entity_type,route.internal_id,creator.id,'approved' from public_routes route cross join creators creator
		where route.entity_type in ('mod','modpack','plugin') and creator.name='Previous author'`); err != nil {
		t.Fatal(err)
	}
	provider := newTEST030Typesense(t)
	server := httptest.NewServer(provider)
	t.Cleanup(server.Close)
	client := New(config.TypesenseConfig{Enabled: true, URL: server.URL, CollectionPrefix: "rename", Timeout: 3 * time.Second})
	worker := NewWorker(pool, client)
	if err := worker.rebuild(ctx); err != nil {
		t.Fatal(err)
	}
	checkProjectDocuments := func(want string) {
		t.Helper()
		if err := worker.drain(ctx); err != nil {
			t.Fatal(err)
		}
		var pending int
		if err := pool.QueryRow(ctx, `select count(*) from search_index_queue where document_type in ('mod','modpack','simple_project')`).Scan(&pending); err != nil || pending != 0 {
			t.Fatalf("pending project documents %d, err=%v", pending, err)
		}
		target := provider.aliasTarget(client.Alias("projects"))
		if ok, err := worker.markerCurrent(ctx, target); err != nil || !ok {
			t.Fatalf("project checkpoint missing or stale: %v", err)
		}
		provider.mutex.Lock()
		defer provider.mutex.Unlock()
		documents := provider.collections[target]
		if len(documents) != 4 { // Three projects and the verified checkpoint.
			t.Fatalf("project documents=%v", documents)
		}
		for id, document := range documents {
			if id == "mcmods_checkpoint" {
				continue
			}
			names, ok := document["creators"].([]any)
			if want == "" && ok && len(names) == 0 {
				continue
			}
			if !ok || len(names) != 1 || names[0] != want {
				t.Errorf("project %s authors=%v, want %q", id, names, want)
			}
		}
	}
	checkProjectDocuments("Previous author")
	if _, err := pool.Exec(ctx, `update creators set name='Current author',normalized_name='current author' where name='Previous author'`); err != nil {
		t.Fatal(err)
	}
	checkProjectDocuments("Current author")
	for _, status := range []string{"rejected", "pending", "approved", "revoked"} {
		if _, err := pool.Exec(ctx, `update content_creator_bindings set status=$1`, status); err != nil {
			t.Fatal(err)
		}
		if status == "approved" {
			checkProjectDocuments("Current author")
		} else {
			checkProjectDocuments("")
		}
	}
}
