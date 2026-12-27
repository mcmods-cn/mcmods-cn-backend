package searchindex

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math/rand/v2"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/sync/errgroup"

	"mcmods-cn-backend/internal/catalogvisibility"
	"mcmods-cn-backend/internal/database"

	"mcmods-cn-backend/internal/lifecycle"
)

const (
	searchQueueBatchSize         = 64
	searchRebuildPageSize        = 32
	searchImportByteBudget       = 8 << 20
	searchDocumentArrayItemLimit = 64
	searchDocumentArrayByteLimit = 8 << 10
	searchPollInterval           = 2 * time.Second
	searchProjectionRebuildLock  = "mcmods-search-projection-rebuild"
)

var errSearchProjectionVersionSuperseded = errors.New("search projection schema version is superseded")

type searchDatabase interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
	Query(context.Context, string, ...any) (pgx.Rows, error)
	QueryRow(context.Context, string, ...any) pgx.Row
	Begin(context.Context) (pgx.Tx, error)
}

type Worker struct {
	pool              *pgxpool.Pool
	db                searchDatabase
	client            *Client
	projectionVersion int
}

type queueJob struct {
	DocumentType string
	DocumentID   int64
	Operation    string
	Token        time.Time
}

func NewWorker(db *pgxpool.Pool, client *Client) *Worker {
	return &Worker{pool: db, db: db, client: client, projectionVersion: projectionSchemaVersion}
}

func (worker *Worker) Start(ctx context.Context) {
	if worker == nil || worker.pool == nil || worker.client == nil || !worker.client.Enabled() {
		return
	}
	lifecycle.Go(ctx, func() { worker.run(ctx) })
}

func (worker *Worker) run(ctx context.Context) {
	worker.client.SetReady(false)
	var nextCheck time.Time
	for {
		delay := searchPollInterval
		if !lifecycle.Run(ctx, func() {
			// An alias can disappear after startup, e.g. following a restore.
			if worker.client.Ready() && time.Now().After(nextCheck) {
				check, cancel := context.WithTimeout(ctx, 6*time.Second)
				current, err := worker.projectionsCurrent(check)
				cancel()
				worker.client.SetReady(current && err == nil)
				if current && err == nil {
					if worker.checkFreshness(ctx) != nil {
						worker.client.SetReady(false)
					}
					worker.collectRetired(ctx)
				}
				nextCheck = time.Now().Add(30 * time.Second)
			}
			if !worker.client.Ready() {
				if err := worker.rebuild(ctx); err != nil {
					log.Printf("Typesense rebuild failed; PostgreSQL fallback active: %s", searchFailure(err))
					delay = 15 * time.Second
					return
				}
				worker.client.SetReady(true)
				nextCheck = time.Now().Add(30 * time.Second)
				return
			}
			if err := worker.drain(ctx); err != nil {
				log.Printf("Typesense queue sync failed; queued changes will be retried: %s", searchFailure(err))
			}
		}) || !waitSearchWorker(ctx, delay) {
			return
		}
	}
}

// StartReader never starts a writer, acquires its lease or runs its queue.
// Only a complete pass over all aliases and database versions renews readiness.
func StartReader(ctx context.Context, db *pgxpool.Pool, client *Client) {
	if db == nil || !client.Enabled() {
		return
	}
	reader := NewWorker(db, client)
	client.SetReady(false)
	lifecycle.Go(ctx, func() {
		defer client.SetReady(false)
		for {
			if !lifecycle.Run(ctx, func() { reader.checkReader(ctx) }) {
				return
			}
			interval := 12 * time.Second
			if !client.Ready() {
				interval = 3 * time.Second
			}
			if !waitSearchWorker(ctx, interval+rand.N(interval/6)) {
				return
			}
		}
	})
}

func (worker *Worker) checkReader(ctx context.Context) {
	check, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	current, err := worker.projectionsCurrent(check)
	if current && err == nil {
		err = worker.checkFreshness(check)
	}
	if err != nil {
		log.Printf("Typesense reader verification failed: %s", searchFailure(err))
	}
	if !current || err != nil || check.Err() != nil {
		worker.client.SetReady(false)
		return
	}
	worker.client.readerUntil.Store(time.Now().Add(25 * time.Second).UnixNano())
	worker.client.SetReady(true)
}

func waitSearchWorker(ctx context.Context, duration time.Duration) bool {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-lifecycle.Stopping(ctx):
		return false
	case <-timer.C:
		return true
	}
}

// withSearchProjectionLease serializes writes to Typesense across instances.
// Rebuilds wait for the lease. A competing drain tries again at the next poll.
// Producer transactions continue to enqueue while either operation holds it.
func (worker *Worker) withSearchProjectionLease(
	ctx context.Context, wait bool, operation func(*Worker) error,
) error {
	if worker == nil || worker.pool == nil {
		return errors.New("search projection lease requires a database pool")
	}
	return database.WithAdvisoryLock(ctx, worker.pool, searchProjectionRebuildLock, wait, func(connection *pgxpool.Conn) error {
		leasedWorker := *worker
		leasedWorker.db = connection
		return operation(&leasedWorker)
	})
}

func (worker *Worker) rebuild(ctx context.Context) error {
	if err := worker.client.Health(ctx); err != nil {
		return err
	}
	current, err := worker.projectionsCurrent(ctx)
	if err != nil {
		return err
	}
	if current {
		return worker.drain(ctx)
	}
	if err = worker.withSearchProjectionLease(ctx, true, func(leasedWorker *Worker) error {
		current, currentErr := leasedWorker.projectionsCurrent(ctx)
		if currentErr != nil {
			return currentErr
		}
		if current {
			return nil
		}
		return leasedWorker.rebuildProjections(ctx)
	}); err != nil {
		return err
	}
	return worker.drain(ctx)
}

func (worker *Worker) rebuildProjections(ctx context.Context) error {
	if err := worker.resumeActivations(ctx); err != nil {
		return err
	}
	if err := worker.collectUnreferenced(ctx); err != nil {
		return err
	}
	for _, registration := range searchRegistry {
		kind := registration.kind
		current, currentErr := worker.projectionCurrent(ctx, registration)
		if currentErr != nil {
			return currentErr
		}
		if current {
			continue
		}
		template := registration.schema
		oldCollection, err := worker.client.AliasTarget(ctx, worker.client.Alias(kind))
		if err != nil && !isStatus(err, 404) {
			return fmt.Errorf("read %s alias: %w", kind, err)
		}
		collection, err := worker.client.VersionedCollection(kind, worker.projectionVersion)
		if err != nil {
			return err
		}
		template.Name = collection
		var allowed bool
		if err = worker.db.QueryRow(ctx, `select (select count(*) from search_index_collections where collection_kind=$1 and phase<>'active')<3
 and not exists(select from search_index_rebuild_progress where collection_kind=$1 and status='failed' and updated_at>now()-interval '1 minute')`, kind).Scan(&allowed); err != nil {
			return err
		}
		if !allowed {
			return errors.New("projection candidate limit or retry cooldown")
		}
		// An ambiguous create blocks further allocation until reconciled. Never
		// delete a remote collection based solely on a matching name.
		if err = worker.beginSearchRebuildProgress(ctx, kind, collection); err != nil {
			return fmt.Errorf("begin %s search rebuild progress: %w", kind, err)
		}
		if _, err = worker.db.Exec(ctx, `insert into search_create_intents(kind,collection_name)values($1,$2)`, kind, collection); err != nil {
			return err
		}
		if err = worker.client.CreateCollection(ctx, template); err != nil {
			worker.failSearchRebuildProgress(ctx, kind, err)
			return fmt.Errorf("create %s collection: %w", kind, err)
		}
		// Only a confirmed create confers ownership. Never infer it from a
		// live alias, a prefix, or a response lost during collection creation.
		if _, err = worker.db.Exec(ctx, `with confirmed as (delete from search_create_intents where kind=$2 and collection_name=$1) insert into search_index_collections(collection_name,collection_kind,schema_version,previous_target,phase)
 values($1,$2,$3,$4,'building')`, collection, kind, worker.projectionVersion, oldCollection); err != nil {
			return err
		}
		if err = worker.rebuildCollectionDocuments(ctx, registration, collection); err != nil {
			worker.failSearchRebuildProgress(ctx, kind, err)
			return fmt.Errorf("stream %s search documents: %w", kind, err)
		}
		if err = worker.writeMarker(ctx, registration, collection); err != nil {
			worker.failSearchRebuildProgress(ctx, kind, err)
			return err
		}
		tag, err := worker.db.Exec(ctx, `update search_index_collections set phase='activating',updated_at=now()
 where collection_name=$1 and phase='building'`, collection)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return errors.New("lost search activation intent")
		}
		if err = worker.activateCollection(ctx, activation{kind, collection, oldCollection, worker.projectionVersion}); err != nil {
			return err
		}
	}
	return nil
}

func (worker *Worker) rebuildCollectionDocuments(
	ctx context.Context, registration searchCollectionRegistration, collection string,
) error {
	for _, document := range registration.documents {
		documentType := document.documentType
		var afterID int64
		for {
			ids, loadErr := worker.loadDocumentIDPage(ctx, documentType, afterID, searchRebuildPageSize)
			if loadErr != nil {
				return fmt.Errorf("load %s search ID page: %w", documentType, loadErr)
			}
			if len(ids) == 0 {
				break
			}
			documents, loadErr := document.load(ctx, worker, ids)
			if loadErr != nil {
				return fmt.Errorf("load %s search document page: %w", documentType, loadErr)
			}
			indexedBytes, importErr := worker.importSearchDocumentBatches(ctx, collection, documents)
			if importErr != nil {
				return fmt.Errorf("import %s search document page: %w", documentType, importErr)
			}
			afterID = ids[len(ids)-1]
			if progressErr := worker.recordSearchRebuildProgress(
				ctx, registration.kind, documentType, afterID, int64(len(documents)), indexedBytes,
			); progressErr != nil {
				return fmt.Errorf("record %s search rebuild progress: %w", documentType, progressErr)
			}
			if len(ids) < searchRebuildPageSize {
				break
			}
		}
	}
	return nil
}

func (worker *Worker) loadDocumentIDPage(
	ctx context.Context, documentType string, afterID int64, limit int,
) ([]int64, error) {
	_, document, err := registeredDocument(documentType)
	if err != nil {
		return nil, err
	}
	rows, err := worker.db.Query(ctx, document.idPageQuery, afterID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := make([]int64, 0, limit)
	for rows.Next() {
		var id int64
		if err = rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func searchDocumentIDPageQuery(documentType string) (string, error) {
	_, document, err := registeredDocument(documentType)
	return document.idPageQuery, err
}

func (worker *Worker) importSearchDocumentBatches(
	ctx context.Context, collection string, documents []map[string]any,
) (int64, error) {
	n, results := worker.client.importBatches(ctx, collection, documents)
	return n, errors.Join(results...)
}

func (worker *Worker) beginSearchRebuildProgress(ctx context.Context, kind, collection string) error {
	_, err := worker.db.Exec(ctx, `insert into search_index_rebuild_progress(
		collection_kind,collection_name,status,started_at,updated_at
	) values($1,$2,'building',now(),now()) on conflict(collection_kind) do update set
		collection_name=excluded.collection_name,document_type='',last_document_id=0,
		indexed_document_count=0,indexed_byte_count=0,batch_count=0,status='building',
		last_error='',started_at=now(),updated_at=now()`, kind, collection)
	return err
}

func (worker *Worker) recordSearchRebuildProgress(
	ctx context.Context, kind, documentType string, lastID, documentCount, byteCount int64,
) error {
	_, err := worker.db.Exec(ctx, `update search_index_rebuild_progress set
		document_type=$2,last_document_id=$3,indexed_document_count=indexed_document_count+$4,
		indexed_byte_count=indexed_byte_count+$5,batch_count=batch_count+1,updated_at=now()
		where collection_kind=$1 and status='building'`, kind, documentType, lastID, documentCount, byteCount)
	return err
}

func (worker *Worker) failSearchRebuildProgress(ctx context.Context, kind string, cause error) {
	message := searchFailure(cause)
	_, _ = worker.db.Exec(ctx, `update search_index_rebuild_progress set status='failed',last_error=$2,updated_at=now()
		where collection_kind=$1`, kind, message)
}

func (worker *Worker) projectionsCurrent(ctx context.Context) (bool, error) {
	rows, err := worker.db.Query(ctx, `select collection_kind,collection_name,schema_version from search_index_state`)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	state := make(map[string]string)
	for rows.Next() {
		var kind, name string
		var version int
		if err := rows.Scan(&kind, &name, &version); err != nil {
			return false, err
		}
		if version > worker.projectionVersion {
			return false, errSearchProjectionVersionSuperseded
		}
		if version == worker.projectionVersion {
			state[kind] = name
		}
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	// Read marker identities before starting parallel HTTP requests. A
	// leased worker owns one PostgreSQL connection and cannot run SQL concurrently.
	markers := map[string]int64{}
	markerRows, err := worker.db.Query(ctx, `select c.collection_name,c.marker from search_checkpoints c join search_index_state s using(collection_name)`)
	if err != nil {
		return false, err
	}
	for markerRows.Next() {
		var name string
		var marker int64
		if err = markerRows.Scan(&name, &marker); err != nil {
			markerRows.Close()
			return false, err
		}
		markers[name] = marker
	}
	if err = markerRows.Err(); err != nil {
		return false, err
	}
	var group errgroup.Group
	group.SetLimit(3)
	checked := make([]bool, len(searchRegistry))
	for i, r := range searchRegistry {
		if state[r.kind] == "" {
			continue
		}
		group.Go(func() error {
			target, err := worker.client.AliasTarget(ctx, worker.client.Alias(r.kind))
			if isStatus(err, 404) {
				return nil
			}
			if err != nil {
				return err
			}
			if target != state[r.kind] {
				return nil
			}
			checked[i], err = worker.client.matchesSchema(ctx, target, r.schema)
			if checked[i] && err == nil {
				checked[i], err = worker.client.checkMarker(ctx, target, markers[target])
			}
			return err
		})
	}
	if err := group.Wait(); err != nil {
		return false, err
	}
	for _, ok := range checked {
		if !ok {
			return false, nil
		}
	}
	return true, nil
}

func (worker *Worker) ensureProjectionVersionNotSuperseded(ctx context.Context) error {
	var newestVersion int
	if err := worker.db.QueryRow(ctx, `select coalesce(max(schema_version),0) from search_index_state`).
		Scan(&newestVersion); err != nil {
		return fmt.Errorf("read newest search projection version: %w", err)
	}
	if newestVersion > worker.projectionVersion {
		return fmt.Errorf("%w: database version %d is newer than worker version %d",
			errSearchProjectionVersionSuperseded, newestVersion, worker.projectionVersion)
	}
	return nil
}

func (worker *Worker) projectionCurrent(
	ctx context.Context, registration searchCollectionRegistration,
) (bool, error) {
	kind := registration.kind
	collection, err := worker.client.AliasTarget(ctx, worker.client.Alias(kind))
	if isStatus(err, 404) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read %s alias: %w", kind, err)
	}
	var storedCollection string
	var storedVersion int
	err = worker.db.QueryRow(ctx, `select collection_name,schema_version from search_index_state where collection_kind=$1`, kind).
		Scan(&storedCollection, &storedVersion)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read %s search projection state: %w", kind, err)
	}
	if storedVersion > worker.projectionVersion {
		return false, fmt.Errorf("%w: %s database version %d is newer than worker version %d",
			errSearchProjectionVersionSuperseded, kind, storedVersion, worker.projectionVersion)
	}
	if collection == "" || storedVersion != worker.projectionVersion || storedCollection != collection {
		return false, nil
	}
	exists, err := worker.client.matchesSchema(ctx, collection, registration.schema)
	if err != nil {
		return false, fmt.Errorf("inspect %s search collection: %w", kind, err)
	}
	if !exists {
		return false, nil
	}
	return worker.markerCurrent(ctx, collection)
}

func (worker *Worker) drain(ctx context.Context) error {
	return worker.withSearchProjectionLease(ctx, false, func(leasedWorker *Worker) error {
		if err := leasedWorker.drainWithLease(ctx); err != nil {
			return err
		}
		_, err := leasedWorker.db.Exec(ctx, `update search_checkpoints c set written_at=now() from search_index_state s
 where c.collection_name=s.collection_name and c.written_at<now()-interval '10 seconds'`)
		return err
	})
}

func (worker *Worker) drainWithLease(ctx context.Context) error {
	if err := worker.resumeActivations(ctx); err != nil {
		return err
	}
	if !lifecycle.CanClaim(ctx) {
		return nil
	}
	jobs, err := worker.claim(ctx)
	if err != nil || len(jobs) == 0 {
		return err
	}
	byType := make(map[string][]queueJob)
	for _, job := range jobs {
		byType[job.DocumentType] = append(byType[job.DocumentType], job)
	}
	batchErrors := make([]error, 0)
	for documentType, typedJobs := range byType {
		collection, documentRegistration, registrationErr := registeredDocument(documentType)
		if registrationErr != nil {
			batchErrors = append(batchErrors, registrationErr)
			if retryErr := worker.retry(ctx, typedJobs, registrationErr); retryErr != nil {
				batchErrors = append(batchErrors, retryErr)
			}
			continue
		}
		alias := worker.client.Alias(collection.kind)
		target, err := worker.client.AliasTarget(ctx, alias)
		if err == nil {
			var correct bool
			e := worker.db.QueryRow(ctx, `select exists(select from search_index_state where collection_kind=$1 and collection_name=$2 and schema_version=$3)`, collection.kind, target, worker.projectionVersion).Scan(&correct)
			ok := false
			if e == nil && correct {
				ok, e = worker.markerCurrent(ctx, target)
			}
			if e != nil {
				err = e
			} else if !ok {
				err = errors.New("projection watermark lost")
				worker.client.SetReady(false)
			}
		}
		if err != nil {
			batchErrors = append(batchErrors, err, worker.retry(ctx, typedJobs, err))
			continue
		}
		if err := worker.syncDocuments(ctx, target, documentRegistration, typedJobs); err != nil {
			batchErrors = append(batchErrors, err)
		}
	}
	return errors.Join(batchErrors...)
}

func (w *Worker) syncDocuments(ctx context.Context, alias string, registration searchDocumentRegistration, jobs []queueJob) error {
	var ids []int64
	for _, j := range jobs {
		if j.Operation == "upsert" {
			ids = append(ids, j.DocumentID)
		}
	}
	byID := map[int64]error{}
	var loadErr error
	if len(ids) > 0 {
		var docs []map[string]any
		docs, loadErr = registration.load(ctx, w, ids)
		if loadErr == nil {
			_, results := w.client.importBatches(ctx, alias, docs)
			for i, doc := range docs {
				byID[doc["internal_id"].(int64)] = results[i]
			}
		}
	}
	var completed, retry []queueJob
	var failures []error
	for _, j := range jobs {
		err, found := byID[j.DocumentID]
		switch {
		case j.Operation == "delete" || loadErr == nil && !found:
			err = w.client.DeleteDocument(ctx, alias, documentKey(j.DocumentType, j.DocumentID))
		case loadErr != nil:
			err = loadErr
		}
		if err == nil {
			completed = append(completed, j)
			continue
		}
		retry = append(retry, j)
		failures = append(failures, err)
	}
	// Explicit deletes and missing sources settle independently of import
	// errors, including a partial receipt for one HTTP request.
	if len(completed) > 0 {
		r, _, err := registeredDocument(registration.documentType)
		if err != nil {
			return err
		}
		if err = w.writeMarker(ctx, r, alias); err != nil {
			return errors.Join(err, w.retry(ctx, jobs, err))
		}
	}
	return errors.Join(w.completeBatch(ctx, completed), w.persistFailures(ctx, retry, failures), errors.Join(failures...))
}

func (worker *Worker) claim(ctx context.Context) ([]queueJob, error) {
	tx, err := worker.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	rows, err := tx.Query(ctx, `with picked as (
		select document_type,document_id from search_index_queue where available_at<=now()
		order by available_at,updated_at limit $1 for update skip locked
	) update search_index_queue queue set attempts=queue.attempts+1,available_at=now()+interval '1 minute',updated_at=clock_timestamp()
	from picked where queue.document_type=picked.document_type and queue.document_id=picked.document_id
	returning queue.document_type,queue.document_id,queue.operation,queue.updated_at`, searchQueueBatchSize)
	if err != nil {
		return nil, err
	}
	jobs := make([]queueJob, 0, searchQueueBatchSize)
	for rows.Next() {
		var job queueJob
		if err = rows.Scan(&job.DocumentType, &job.DocumentID, &job.Operation, &job.Token); err != nil {
			rows.Close()
			return nil, err
		}
		jobs = append(jobs, job)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return nil, err
	}
	if err = tx.Commit(ctx); err != nil {
		return nil, err
	}
	return jobs, nil
}

func (worker *Worker) complete(ctx context.Context, job queueJob) error {
	return worker.completeBatch(ctx, []queueJob{job})
}

func jobTokens(jobs []queueJob) ([]int64, []time.Time) {
	ids := make([]int64, len(jobs))
	tokens := make([]time.Time, len(jobs))
	for i, j := range jobs {
		ids[i], tokens[i] = j.DocumentID, j.Token
	}
	return ids, tokens
}

const deleteJobsSQL = `delete from search_index_queue q using unnest($2::bigint[],$3::timestamptz[]) j(id,token)
 where q.document_type=$1 and q.document_id=j.id and q.updated_at=j.token`

// DELETE RETURNING fences the input by token and locks exactly those rows.
// In the same statement, deduplicate and enqueue all their dependents.
const completeModsSQL = `with parents as (` + deleteJobsSQL + ` returning q.document_id)
 insert into search_index_queue(document_type,document_id,operation)
 select document_type,document_id,'upsert' from (
 select 'server'::text document_type,server_id document_id from minecraft_server_mods where mod_id in (select document_id from parents)
 union select 'resource',entity_id from game_resources where owner_mod_id in (select document_id from parents)
 union select 'resource',snapshot.resource_id from resource_import_snapshots snapshot
 join catalog_import_revisions revision on revision.id=snapshot.revision_id where revision.mod_id in (select document_id from parents)
 union select 'resource',detail.resource_id from mod_resource_version_details detail
 join mod_content_versions version on version.id=detail.version_id where version.mod_id in (select document_id from parents)
 ) dependent order by document_type,document_id
 on conflict(document_type,document_id) do update set operation='upsert',attempts=0,
 available_at=now(),last_error='',updated_at=clock_timestamp()`

func (w *Worker) completeBatch(ctx context.Context, jobs []queueJob) error {
	if len(jobs) == 0 {
		return nil
	}
	kind := jobs[0].DocumentType
	sql, size := deleteJobsSQL, len(jobs)
	if kind == "mod" {
		sql, size = completeModsSQL, 32
	}
	for len(jobs) > 0 {
		n := min(len(jobs), size)
		ids, tokens := jobTokens(jobs[:n])
		if _, err := w.db.Exec(ctx, sql, kind, ids, tokens); err != nil {
			return fmt.Errorf("complete %s search projection: %w", kind, err)
		}
		jobs = jobs[n:]
	}
	return nil
}

func (w *Worker) retry(ctx context.Context, jobs []queueJob, cause error) error {
	failures := make([]error, len(jobs))
	for i := range jobs {
		failures[i] = cause
	}
	return w.persistFailures(ctx, jobs, failures)
}

func (w *Worker) persistFailures(ctx context.Context, jobs []queueJob, failures []error) error {
	if len(jobs) == 0 {
		return nil
	}
	ids, tokens := jobTokens(jobs)
	reasons := make([]string, len(jobs))
	permanent := make([]bool, len(jobs))
	unknown := make([]bool, len(jobs))
	for i, err := range failures {
		reasons[i] = searchFailure(err)
		var rejected *rejectedDocument
		if errors.As(err, &rejected) {
			permanent[i] = rejected.permanent()
			unknown[i] = rejected.code == 0
		}
	}
	// Infinity quarantines only this revision. The normal producer upsert
	// resets available_at, attempts and last_error for a corrected source.
	rows, err := w.db.Query(ctx, `update search_index_queue q set available_at=case
 when j.permanent or (j.unknown and q.attempts>=5) then 'infinity'::timestamptz
 else now()+interval '1 second'*least(900,5*power(2,least(q.attempts,8))::integer) end,
 last_error=j.reason,updated_at=clock_timestamp()
 from unnest($2::bigint[],$3::timestamptz[],$4::text[],$5::boolean[],$6::boolean[]) j(id,token,reason,permanent,unknown)
 where q.document_type=$1 and q.document_id=j.id and q.updated_at=j.token returning q.document_id,not isfinite(q.available_at)`,
		jobs[0].DocumentType, ids, tokens, reasons, permanent, unknown)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var isolated bool
		if err = rows.Scan(&id, &isolated); err != nil {
			return err
		}
		if isolated {
			log.Printf("Typesense quarantined %s document %d", jobs[0].DocumentType, id)
		}
	}
	return rows.Err()
}

func documentKey(documentType string, id int64) string {
	return documentType + "_" + strconv.FormatInt(id, 10)
}

func (worker *Worker) loadTypedDocuments(ctx context.Context, documentType string, ids []int64) ([]map[string]any, error) {
	_, registration, err := registeredDocument(documentType)
	if err != nil {
		return nil, err
	}
	return registration.load(ctx, worker, ids)
}

const approvedCreatorSQL = `select subject_type,subject_id,(array_agg(distinct left(name,512)
 order by left(name,512)))[1:16] items
 from unnest($1::bigint[]) ids(id)
 cross join lateral (select binding.subject_type,binding.subject_id,creator.name
 from content_creator_bindings binding join creators creator on creator.id=binding.creator_id
 where binding.status='approved' and binding.subject_id=ids.id and `
const groupCreatorsSQL = ` order by creator.name,creator.id limit 16) selected_creators group by subject_type,subject_id`

const modSQL = `with selected_mods as (
			select * from mods mod where mod.id=any($1::bigint[])
		), localizations as (
			select localization.subject_id,
				(array_agg(left(localization.name,512) order by localization.locale)
					filter(where localization.name<>''))[1:16] names,
				(array_agg(left(localization.summary,256)||' '||left(localization.content_markdown,512)
					order by localization.locale))[1:16] text
			from unnest($1::bigint[]) ids(id)
            cross join lateral (select subject_id,name,locale,summary,content_markdown from content_localizations
            where subject_type='mod' and subject_id=ids.id order by locale limit 16) localization
			group by localization.subject_id
		), identifiers as (
			select identifier.mod_id,(array_agg(left(identifier.identifier,128)
				order by identifier.display_order,identifier.id))[1:64] items
			from unnest($1::bigint[]) ids(id)
            cross join lateral(select mod_id,identifier,display_order,id from mod_identifiers where mod_id=ids.id order by display_order,id limit 64) identifier group by identifier.mod_id
		), creator_names as (` + approvedCreatorSQL + `binding.subject_type='mod'` + groupCreatorsSQL + `
		), tags as (
			select tag.mod_id,(array_agg(left(tag.tag,128) order by tag.tag))[1:64] items from unnest($1::bigint[]) ids(id)
            cross join lateral (select mod_id,tag from mod_tags where mod_id=ids.id order by tag limit 64) tag group by tag.mod_id
		), compatibilities as (
			select compatibility.mod_id,
				(array_agg(distinct left(compatibility.minecraft_version,64)
					order by left(compatibility.minecraft_version,64)))[1:64] versions,
				(array_agg(distinct left(compatibility.loader,64)
					order by left(compatibility.loader,64)))[1:64] loaders
			from unnest($1::bigint[]) ids(id)
            cross join lateral (select mod_id,minecraft_version,loader from mod_loader_compatibilities
            where mod_id=ids.id order by minecraft_version,loader limit 256) compatibility group by compatibility.mod_id
		)
		select mod.id,'mod'::text,mod.project_code,mod.slug,
			array[left(mod.primary_name,2048),left(mod.secondary_name,2048),left(mod.abbreviation,512)]||
				coalesce(localizations.names,'{}'::text[]),
			array[left(mod.summary,2048),left(mod.body_markdown,8192)]||coalesce(localizations.text,'{}'::text[]),
			coalesce(identifiers.items,'{}'::text[]),coalesce(creator_names.items,'{}'::text[]),
			coalesce((select array_agg(left(keyword.value,128) order by keyword.ordinal)
				from unnest(mod.search_keywords) with ordinality keyword(value,ordinal) where keyword.ordinal<=64),'{}'::text[]),
			coalesce(tags.items,'{}'::text[]),coalesce(compatibilities.versions,'{}'::text[]),
			coalesce(compatibilities.loaders,'{}'::text[]),mod.review_status,coalesce(mod.submitted_by,0),mod.updated_at
		from selected_mods mod left join localizations on localizations.subject_id=mod.id
		left join identifiers on identifiers.mod_id=mod.id left join creator_names on creator_names.subject_id=mod.id
		left join tags on tags.mod_id=mod.id left join compatibilities on compatibilities.mod_id=mod.id`

const modpackSQL = `with selected_modpacks as (
			select * from modpacks pack where pack.id=any($1::bigint[])
		), localizations as (
			select localization.subject_id,
				(array_agg(left(localization.name,512) order by localization.locale)
					filter(where localization.name<>''))[1:16] names,
				(array_agg(left(localization.summary,256)||' '||left(localization.content_markdown,512)
					order by localization.locale))[1:16] text
			from unnest($1::bigint[]) ids(id)
            cross join lateral (select subject_id,name,locale,summary,content_markdown from content_localizations
            where subject_type='modpack' and subject_id=ids.id order by locale limit 16) localization
			group by localization.subject_id
		), creator_names as (` + approvedCreatorSQL + `binding.subject_type='modpack'` + groupCreatorsSQL + `
		), tags as (
			select tag.modpack_id,(array_agg(left(tag.tag,128) order by tag.tag))[1:64] items from unnest($1::bigint[]) ids(id)
            cross join lateral (select modpack_id,tag from modpack_tags where modpack_id=ids.id order by tag limit 64) tag group by tag.modpack_id
		), compatibilities as (
			select compatibility.modpack_id,
				(array_agg(distinct left(compatibility.minecraft_version,64)
					order by left(compatibility.minecraft_version,64)))[1:64] versions,
				(array_agg(distinct left(compatibility.loader,64)
					order by left(compatibility.loader,64)))[1:64] loaders
			from unnest($1::bigint[]) ids(id)
            cross join lateral (select modpack_id,minecraft_version,loader from modpack_loader_compatibilities
            where modpack_id=ids.id order by minecraft_version,loader limit 256) compatibility group by compatibility.modpack_id
		)
		select pack.id,'modpack'::text,pack.public_id,pack.slug,
			array[left(pack.primary_name,2048),left(pack.secondary_name,2048),left(pack.abbreviation,512)]||
				coalesce(localizations.names,'{}'::text[]),
			array[left(pack.summary,2048),left(pack.body_markdown,8192)]||coalesce(localizations.text,'{}'::text[]),'{}'::text[],
			coalesce(creator_names.items,'{}'::text[]),
			coalesce((select array_agg(left(keyword.value,128) order by keyword.ordinal)
				from unnest(pack.search_keywords) with ordinality keyword(value,ordinal) where keyword.ordinal<=64),'{}'::text[]),
			coalesce(tags.items,'{}'::text[]),
			coalesce(compatibilities.versions,'{}'::text[]),coalesce(compatibilities.loaders,'{}'::text[]),
			pack.review_status,coalesce(pack.submitted_by,0),pack.updated_at
		from selected_modpacks pack left join localizations on localizations.subject_id=pack.id
		left join creator_names on creator_names.subject_id=pack.id left join tags on tags.modpack_id=pack.id
		left join compatibilities on compatibilities.modpack_id=pack.id`

const simpleProjectSQL = `with selected_projects as (
			select * from simple_projects project where project.id=any($1::bigint[])
		), localizations as (
			select localization.project_id,
				(array_agg(left(localization.name,512) order by localization.locale)
					filter(where localization.name<>''))[1:16] names,
				(array_agg(left(localization.summary,256)||' '||left(localization.body_markdown,512)
					order by localization.locale))[1:16] text
			from unnest($1::bigint[]) ids(id)
            cross join lateral(select project_id,name,summary,locale,body_markdown from simple_project_localizations where project_id=ids.id order by locale limit 16) localization group by localization.project_id
		), creator_names as (` + approvedCreatorSQL + `binding.subject_type in ('plugin','map','resource_pack','shader_pack','datapack','addon')` + groupCreatorsSQL + `
		)
		select project.id,project.project_type,project.public_id,project.slug,
			array_prepend(left(project.primary_name,2048),coalesce(localizations.names,'{}'::text[])),
			array_prepend(left(project.summary,2048),array_prepend(left(project.body_markdown,8192),
				coalesce(localizations.text,'{}'::text[]))),
			'{}'::text[],coalesce(creator_names.items,'{}'::text[]),
			coalesce((select array_agg(left(keyword.value,128) order by keyword.ordinal)
				from unnest(project.search_keywords) with ordinality keyword(value,ordinal) where keyword.ordinal<=64),'{}'::text[]),
			coalesce((select array_agg(left(category.value,128) order by category.ordinal)
				from unnest(project.categories) with ordinality category(value,ordinal) where category.ordinal<=64),'{}'::text[]),
			coalesce((select array_agg(left(version.value,64) order by version.ordinal)
				from unnest(project.minecraft_versions) with ordinality version(value,ordinal) where version.ordinal<=64),'{}'::text[]),
			coalesce((select array_agg(left(loader.value,64) order by loader.ordinal)
				from unnest(project.loaders) with ordinality loader(value,ordinal) where loader.ordinal<=64),'{}'::text[]),
			project.review_status,coalesce(project.submitted_by,0),project.updated_at
		from selected_projects project left join localizations on localizations.project_id=project.id
		left join creator_names on creator_names.subject_type=project.project_type and creator_names.subject_id=project.id`

type projectRow struct {
	ID                                                                          int64
	EntityType, PublicID, Slug                                                  string
	Names, Text, Identifiers, Creators, Keywords, Categories, Versions, Loaders []string
	ReviewStatus                                                                string
	SubmittedBy                                                                 int64
	Updated                                                                     time.Time
}

func projectLoader(documentType, query string) searchDocumentLoader {
	return func(ctx context.Context, w *Worker, ids []int64) ([]map[string]any, error) {
		rows, err := w.db.Query(ctx, query, ids)
		if err != nil {
			return nil, err
		}
		return pgx.CollectRows(rows, func(r pgx.CollectableRow) (map[string]any, error) {
			p, err := pgx.RowToStructByPos[projectRow](r)
			if err != nil {
				return nil, err
			}
			return map[string]any{
				"id": documentKey(documentType, p.ID), "internal_id": p.ID, "entity_type": p.EntityType, "public_id": p.PublicID,
				"slug": p.Slug, "names": compactStrings(p.Names), "text": compactStrings(p.Text), "identifiers": compactStrings(p.Identifiers),
				"creators": compactStrings(p.Creators), "keywords": compactStrings(p.Keywords), "categories": compactStrings(p.Categories),
				"minecraft_versions": compactStrings(p.Versions), "loaders": compactStrings(p.Loaders), "review_status": p.ReviewStatus,
				"submitted_by": p.SubmittedBy, "updated_at": p.Updated.Unix(),
			}, nil
		})
	}
}

// PostgreSQL btrim takes a character set. Match strings.TrimSpace so blank
// localizations and duplicates never consume a slot before the SQL limit.
const searchTrimSpace = " \t\n\v\f\r\u0085\u00A0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200A\u2028\u2029\u202F\u205F\u3000"

// source is a fixed query returning text and its business-order ordinal.
// Capping characters here bounds the wire size. compactStrings applies
// the remaining UTF-8 byte budget across the entire array.
func boundedSearchArraySQL(source string) string {
	return `array(select value from (
		select btrim(left(ltrim(item.raw,$4),$3),$4) collate "C" as value, item.ordinal
		from (` + source + `) item(raw,ordinal)
	) trimmed where value<>'' group by value order by min(ordinal),value limit $2)`
}

// Index a single completed translation per locale of the live revision.
// An earlier glossary task finishing late cannot displace a newer task.
const currentCommunityTranslationsSQL = `(select distinct on(locale) locale,title,body_markdown
    from community_post_translations where post_id=post.id and source_revision_id=post.published_revision_id
    order by locale,ai_task_id desc nulls last) current_translation`

var communityDocumentsSQL = `select post.id,post.kind,` +
	boundedSearchArraySQL(`select post.title,0 union all
		select title,row_number() over(order by locale collate "C") from `+currentCommunityTranslationsSQL) + `,` +
	boundedSearchArraySQL(`select post.body_markdown,0 union all
		select body_markdown,row_number() over(order by locale collate "C") from `+currentCommunityTranslationsSQL) + `,` +
	boundedSearchArraySQL(`select value,ordinal from unnest(post.minecraft_versions) with ordinality version(value,ordinal)`) + `,
	post.review_status,post.status,post.author_id,coalesce(post.published_at,post.created_at),` +
	boundedSearchArraySQL(`select route.public_id,row_number() over(order by ref.display_order,ref.id)
		from community_post_project_refs ref join public_routes route on route.entity_type=ref.target_type and route.internal_id=ref.target_id
		where ref.post_id=post.id`) + `,` +
	boundedSearchArraySQL(`select entity.public_id,row_number() over(order by ref.display_order,ref.id)
		from community_post_resource_refs ref join catalog_entities entity on entity.id=ref.resource_id where ref.post_id=post.id`) + `
	from community_posts post where post.id=any($1::bigint[])`

var creatorDocumentsSQL = `select creator.id,creator.kind,creator.name,` +
	boundedSearchArraySQL(`select creator.description_markdown,0 union all
		select content_markdown,row_number() over(order by locale collate "C") from content_localizations
		where subject_type=creator.kind and subject_id=creator.id`) + `,
	creator.review_status,coalesce(creator.created_by,0),coalesce((select claim.user_id from creator_claims claim
		where claim.creator_id=creator.id and claim.status='approved' order by claim.id limit 1),0),creator.updated_at
	from creators creator where creator.id=any($1::bigint[])`

func (worker *Worker) loadCommunityDocuments(ctx context.Context, ids []int64) ([]map[string]any, error) {
	rows, err := worker.db.Query(ctx, communityDocumentsSQL, ids, searchDocumentArrayItemLimit, searchDocumentArrayByteLimit, searchTrimSpace)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	documents := make([]map[string]any, 0)
	for rows.Next() {
		var id, authorID int64
		var kind, reviewStatus, status string
		var titles, bodies, versions, projectIDs, resourceIDs []string
		var published time.Time
		if err = rows.Scan(&id, &kind, &titles, &bodies, &versions, &reviewStatus, &status, &authorID, &published, &projectIDs, &resourceIDs); err != nil {
			return nil, err
		}
		documents = append(documents, map[string]any{"id": documentKey("community_post", id), "internal_id": id,
			"kind": kind, "title": compactStrings(titles), "body": compactStrings(bodies), "minecraft_versions": compactStrings(versions),
			"project_ids": compactStrings(projectIDs), "resource_ids": compactStrings(resourceIDs), "review_status": reviewStatus,
			"status": status, "author_id": authorID, "published_at": published.Unix()})
	}
	return documents, rows.Err()
}

func (worker *Worker) loadCreatorDocuments(ctx context.Context, ids []int64) ([]map[string]any, error) {
	rows, err := worker.db.Query(ctx, creatorDocumentsSQL, ids, searchDocumentArrayItemLimit, searchDocumentArrayByteLimit, searchTrimSpace)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	documents := make([]map[string]any, 0)
	for rows.Next() {
		var id, createdBy, claimedBy int64
		var kind, name, reviewStatus string
		var descriptions []string
		var updated time.Time
		if err = rows.Scan(&id, &kind, &name, &descriptions, &reviewStatus, &createdBy, &claimedBy, &updated); err != nil {
			return nil, err
		}
		documents = append(documents, map[string]any{"id": documentKey("creator", id), "internal_id": id,
			"kind": kind, "name": name, "text": compactStrings(descriptions),
			"review_status": reviewStatus, "created_by": createdBy, "claimed_user_id": claimedBy, "updated_at": updated.Unix()})
	}
	return documents, rows.Err()
}

func (worker *Worker) loadResourceDocuments(ctx context.Context, ids []int64) ([]map[string]any, error) {
	rows, err := worker.db.Query(ctx, `select entity.id,entity.public_id,resource.kind_code,resource.namespace,resource.canonical_id,entity.status,
		greatest(entity.updated_at,resource.updated_at),
		`+boundedSearchArraySQL(`select value,row_number() over(order by priority,locale collate "C",value collate "C") from (
 select localization.name value,0 priority,localization.locale from content_localizations localization
 where localization.catalog_entity_id=entity.id and localization.review_status='approved' and localization.name<>''
 union all select imported_name.value,1,imported_name.key from resource_import_snapshots snapshot
 join catalog_import_revisions revision on revision.id=snapshot.revision_id
 cross join lateral jsonb_each_text(snapshot.names) imported_name where snapshot.resource_id=entity.id and imported_name.value<>''
 and `+catalogvisibility.ActiveImportSQL+`
 ) names`)+`
 from catalog_entities entity join game_resources resource on resource.entity_id=entity.id
		where entity.id=any($1::bigint[]) and entity.status='active' and entity.archived_at is null
		and `+catalogvisibility.EntitySQL("entity", "resource"), ids, searchDocumentArrayItemLimit, searchDocumentArrayByteLimit, searchTrimSpace)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	documents := make([]map[string]any, 0)
	for rows.Next() {
		var id int64
		var publicID, kindCode, namespace, canonicalID, status string
		var updated time.Time
		var names []string
		if err = rows.Scan(&id, &publicID, &kindCode, &namespace, &canonicalID, &status, &updated, &names); err != nil {
			return nil, err
		}
		documents = append(documents, map[string]any{"id": documentKey("resource", id), "internal_id": id,
			"public_id": publicID, "kind_code": kindCode, "namespace": namespace, "canonical_id": canonicalID,
			"names": compactStrings(names), "status": status, "updated_at": updated.Unix()})
	}
	return documents, rows.Err()
}

func (worker *Worker) loadServerDocuments(ctx context.Context, ids []int64) ([]map[string]any, error) {
	rows, err := worker.db.Query(ctx, `select server.id,server.public_id,server.name,
		array[left(server.short_description,2048),left(server.body_markdown,8192),left(server.last_motd,1024)],server.primary_tag,
		array(select left(x,128) from unnest(server.languages[1:64]) x),array(select left(x,128) from unnest(server.minecraft_versions[1:64]) x),server.loader,server.modded,server.last_online,
		server.has_whitelist,server.online_mode,server.review_status,coalesce(server.published_at,server.created_at),server.updated_at,
		coalesce((popularity.heat_score*1000000)::bigint,0),coalesce(popularity.download_count,0),
		coalesce(popularity.favorite_count,0),coalesce((popularity.bayesian_rating*10000)::bigint,0),
		coalesce(popularity.rating_count,0),coalesce(popularity.view_count,0),coalesce(popularity.comment_count,0),
		`+boundedSearchArraySQL(`select term.value,term.priority from minecraft_server_mods server_mod left join mods mod on mod.id=server_mod.mod_id and mod.review_status='approved'
			cross join lateral unnest(array[server_mod.raw_mod_id,coalesce(mod.project_code,''),coalesce(mod.slug,''),
				coalesce(mod.primary_name,''),coalesce(mod.secondary_name,'')]) with ordinality term(value,priority)
			where server_mod.server_id=server.id
			union all
			select identifier.identifier,6::bigint+identifier.display_order from minecraft_server_mods server_mod
			join mods mod on mod.id=server_mod.mod_id and mod.review_status='approved'
			join lateral (select identifier,display_order from mod_identifiers where mod_id=mod.id order by display_order,id limit 64) identifier on true where server_mod.server_id=server.id
		`)+`
		from minecraft_servers server
		left join public_routes popularity_route
			on popularity_route.entity_type='minecraft_server' and popularity_route.internal_id=server.id
		left join content_popularity_stats popularity on popularity.object_route_id=popularity_route.id
		where server.id=any($1::bigint[])`, ids, searchDocumentArrayItemLimit, searchDocumentArrayByteLimit, searchTrimSpace)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	documents := make([]map[string]any, 0)
	for rows.Next() {
		var id int64
		var publicID, name, primaryTag, loader, reviewStatus string
		var text, languages, versions, mods []string
		var modded, online, whitelist, onlineMode bool
		var created, updated time.Time
		var heat, downloads, favorites, rating, ratingCount, views, comments int64
		if err = rows.Scan(&id, &publicID, &name, &text, &primaryTag, &languages, &versions, &loader, &modded,
			&online, &whitelist, &onlineMode, &reviewStatus, &created, &updated, &heat, &downloads,
			&favorites, &rating, &ratingCount, &views, &comments, &mods); err != nil {
			return nil, err
		}
		heatSortAsc := heat * 2
		heatSortDesc := heat * 2
		if online {
			heatSortDesc++
		} else {
			heatSortAsc++
		}
		documents = append(documents, map[string]any{
			"id": documentKey("server", id), "internal_id": id, "public_id": publicID, "name": name,
			"text": compactStrings(text), "mods": compactStrings(mods), "primary_tag": primaryTag,
			"languages": compactStrings(languages), "minecraft_versions": compactStrings(versions), "loader": loader,
			"modded": modded, "online": online, "whitelist": whitelist, "online_mode": onlineMode,
			"review_status": reviewStatus, "created_at": created.UnixMicro(), "updated_at": updated.UnixMicro(),
			"heat_sort_asc": heatSortAsc, "heat_sort_desc": heatSortDesc, "download_count": downloads,
			"favorite_count": favorites, "rating_score": rating, "rating_count": ratingCount,
			"view_count": views, "comment_count": comments,
		})
	}
	return documents, rows.Err()
}

func compactStrings(values []string) []string {
	result := make([]string, 0, min(len(values), searchDocumentArrayItemLimit))
	seen := make(map[string]bool, cap(result))
	remainingBytes := searchDocumentArrayByteLimit
	for _, value := range values {
		value = strings.TrimSpace(value)
		if remainingBytes == 0 || len(result) == searchDocumentArrayItemLimit {
			break
		}
		if value == "" {
			continue
		}
		value = truncateSearchString(value, remainingBytes)
		value = strings.TrimSpace(value)
		if value == "" || seen[value] {
			continue
		}
		seen[value] = true
		result = append(result, strings.Clone(value))
		remainingBytes -= len(value)
	}
	return result
}

func truncateSearchString(value string, maximumBytes int) string {
	if len(value) <= maximumBytes {
		return value
	}
	value = value[:maximumBytes]
	for !utf8.ValidString(value) {
		value = value[:len(value)-1]
	}
	return value
}
