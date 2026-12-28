package httpapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"mcmods-cn-backend/internal/config"
	"mcmods-cn-backend/internal/queue"
	"mcmods-cn-backend/internal/security"
)

func TestTEST008EmbeddedCatalogHTTPOutboxOSSWorkerLifecycleIntegration(t *testing.T) {
	if os.Getenv("MCMODS_RUN_DB_INTEGRATION") != "1" {
		t.Skip("set MCMODS_RUN_DB_INTEGRATION=1 to verify the Mod import end-to-end lifecycle")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	// Reuse the existing random, automatically dropped database fixture so
	// concurrent upload/cancellation connections see the same real schema.
	pool := newTEST018IsolatedDatabase(t, ctx)

	entry := embeddedIconCatalogEntry{
		Name: "测试方块", EnglishName: "Test Block", RegisterName: "example:test_block", Type: "Block",
		SmallIcon: embeddedIconTestPNG(t, 32, 32), LargeIcon: embeddedIconTestPNG(t, 32, 32),
	}
	providerPayload, err := json.Marshal(entry)
	if err != nil {
		t.Fatal(err)
	}
	providerPayload = append(providerPayload, '\n')
	providerDigest := sha256.Sum256(providerPayload)
	providerSHA := hex.EncodeToString(providerDigest[:])
	// The fault injection needs three *new* artifacts. The same project,
	// uploader and pixels would instead reuse the committed derivatives.
	changed := entry
	changed.SmallIcon = embeddedIconTestPNG(t, 48, 48)
	changed.LargeIcon = changed.SmallIcon
	changedPayload, err := json.Marshal(changed)
	if err != nil {
		t.Fatal(err)
	}
	changedPayload = append(changedPayload, '\n')
	var providerMu sync.Mutex
	objects := make(map[string][]byte)
	sourceGets, providerPuts, providerDeletes := 0, 0, 0
	provider := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		if servePrivateBucketProbe(response, request) {
			return
		}
		providerMu.Lock()
		defer providerMu.Unlock()
		key := strings.TrimPrefix(request.URL.Path, "/catalog-test")
		switch request.Method {
		case http.MethodGet, http.MethodHead:
			payload, ok := objects[key]
			if !ok {
				writeMissingTestObject(response)
				return
			}
			if request.Method == http.MethodGet && strings.HasSuffix(key, ".json") {
				sourceGets++
			}
			response.Header().Set("Content-Length", fmt.Sprint(len(payload)))
			response.Header().Set("ETag", `"test008-source"`)
			if request.Method == http.MethodGet {
				_, _ = response.Write(payload)
			}
		case http.MethodPut:
			payload, err := io.ReadAll(request.Body)
			if err != nil {
				t.Errorf("PUT body: %v", err)
				response.WriteHeader(500)
				return
			}
			providerPuts++
			objects[key] = payload
			response.Header().Set("ETag", `"test008-derived"`)
			response.WriteHeader(http.StatusOK)
		case http.MethodDelete:
			providerDeletes++
			delete(objects, key)
			response.WriteHeader(http.StatusNoContent)
		default:
			response.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer provider.Close()

	server := &Server{db: pool, cfg: config.Load()}
	ossConfig := ossConfigPayload{
		Enabled: true, Region: "cn-test", Endpoint: provider.URL, PublicEndpoint: "https://public.example.test",
		Bucket: "catalog-test", AccessKeyID: "test008-key", AccessKeySecret: "test008-secret", UseCName: true, Prefix: "mcmods",
	}
	sealed, err := server.sealSystemSetting(ossConfig)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `insert into system_settings(key,value) values('oss.aliyun',$1::jsonb)
		on conflict(key) do update set value=excluded.value`, sealed); err != nil {
		t.Fatal(err)
	}

	nonce := fmt.Sprintf("%x", time.Now().UnixNano())
	var actorID, modID, versionID, sourceFileID int64
	var versionPublicID, sourceFilePublicID string
	projectCode := randomCatalogPublicID()
	modSiteID := "test008-" + nonce
	if err = pool.QueryRow(ctx, `insert into users(username,email,password_hash,email_verified)
		values($1,$2,'test-only',true) returning id`, "test008_"+nonce, "test008_"+nonce+"@example.invalid").Scan(&actorID); err != nil {
		t.Fatal(err)
	}
	if err = pool.QueryRow(ctx, `insert into mods(project_code,slug,primary_name,review_status,submitted_by)
		values($1,$2,'TEST-008 import','approved',$3) returning id`, projectCode, modSiteID, actorID).Scan(&modID); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `insert into mod_identifiers(mod_id,identifier,is_primary) values($1,'example',true)`, modID); err != nil {
		t.Fatal(err)
	}
	if err = pool.QueryRow(ctx, `insert into mod_content_versions(mod_id,label,status,created_by,updated_by)
		values($1,'TEST-008','active',$2,$2) returning id,public_id`, modID, actorID).Scan(&versionID, &versionPublicID); err != nil {
		t.Fatal(err)
	}
	// The actual Worker re-resolves persisted RBAC. A handler-only fabricated
	// grant is not authority for the later queued execution.
	grantTEST044Permissions(t, ctx, pool, actorID, "project.edit."+projectCode)
	resolved, err := resolveUsersRootPermissionsQuery(ctx, pool, []int64{actorID})
	if err != nil {
		t.Fatal(err)
	}
	actor := security.Claims{Subject: actorID, PermissionRules: resolved[actorID].Permissions}
	if !automationScopedPermission(actor, "project.edit", projectCode) || claimsAllow(actor, "admin.*") || claimsAllow(actor, "content.no-review") {
		t.Fatal("fixture needs only persisted exact project edit permission")
	}
	rawKey, attempt := ossRoleRoot(ossConfig, "raw")+"/test008/source-"+nonce+".json", newExportID()
	objectKey := ossSealedKey(ossConfig, rawKey, attempt)
	category := ossModImportCategory(projectCode, iconRendererImportSource, "catalog")
	if err = pool.QueryRow(ctx, `insert into oss_files(
		api_endpoint,use_cname,source_hash_verified,stored_sha256,bucket,endpoint,region,object_key,category,source,original_name,source_original_name,
		content_type,size_bytes,source_size_bytes,sha256,uploader_id,status,scan_status)
		values($2,true,true,$8,$1,$10,$3,$4,$5,$6,'catalog.json','catalog.json','application/json',$7,$7,$8,$9,'active','clean')
		returning id,public_id`, ossConfig.Bucket, ossConfig.Endpoint, ossConfig.Region, objectKey, category,
		iconRendererImportSource, len(providerPayload), providerSHA, actorID, ossConfig.displayEndpoint()).Scan(&sourceFileID, &sourceFilePublicID); err != nil {
		t.Fatal(err)
	}
	providerMu.Lock()
	objects["/"+objectKey] = providerPayload
	providerMu.Unlock()
	seedTestUploadReceipt(t, ctx, pool, sourceFileID, rawKey, attempt)

	requestBody := fmt.Sprintf(`{"ossFileId":%q,"targetVersionPublicId":%q,"source":"iconrenderer"}`,
		sourceFilePublicID, versionPublicID)
	request := httptest.NewRequest(http.MethodPost, "/api/v1/mods/"+modSiteID+"/catalog-imports", bytes.NewBufferString(requestBody))
	request.SetPathValue("siteId", modSiteID)
	request = request.WithContext(context.WithValue(ctx, claimsContextKey, actor))
	response := httptest.NewRecorder()
	server.createEmbeddedIconImportJob(response, request)
	if response.Code != http.StatusAccepted {
		t.Fatalf("create import HTTP status=%d body=%s", response.Code, response.Body.String())
	}
	var jobID string
	var outboxEvents int
	if err = pool.QueryRow(ctx, `select id from catalog_import_jobs where mod_id=$1 and target_version_id=$2`, modID, versionID).Scan(&jobID); err != nil {
		t.Fatal(err)
	}
	if err = pool.QueryRow(ctx, `select count(*) from nats_outbox
		where aggregate_type='mod_export_job' and aggregate_id=$1 and event_type='mod.embedded_icon_import.requested'`, jobID).Scan(&outboxEvents); err != nil {
		t.Fatal(err)
	}
	if outboxEvents != 1 {
		t.Fatalf("HTTP creation produced %d Outbox events, want one", outboxEvents)
	}

	queueClient := queue.New(ctx, config.NATSConfig{})
	defer queueClient.Close()
	worker := &ModExportWorker{server: server, queue: queueClient}
	if err = worker.Start(); err != nil {
		t.Fatal(err)
	}
	// Exercise the actual PostgreSQL dispatcher using its supported bounded
	// local delivery path. JetStream transport has separate queue tests.
	dispatcher := queue.NewOutboxDispatcher(pool, queueClient)
	if count, dispatchErr := dispatcher.DispatchBatch(ctx, 1); dispatchErr != nil || count != 1 || dispatcher.Metrics().Published != 1 {
		t.Fatalf("dispatch count=%d metrics=%+v error=%v", count, dispatcher.Metrics(), dispatchErr)
	}
	var outboxStatus string
	if err = pool.QueryRow(ctx, `select status from nats_outbox where aggregate_type='mod_export_job' and aggregate_id=$1`, jobID).Scan(&outboxStatus); err != nil || outboxStatus != "published" {
		t.Fatalf("outbox status=%s error=%v", outboxStatus, err)
	}
	var jobStatus, sourceStatus string
	var artifactCount, activeArtifacts, derivedFiles, sourceDeletions int
	if err = pool.QueryRow(ctx, `select status from catalog_import_jobs where id=$1`, jobID).Scan(&jobStatus); err != nil {
		t.Fatal(err)
	}
	if err = pool.QueryRow(ctx, `select status from oss_files where id=$1`, sourceFileID).Scan(&sourceStatus); err != nil {
		t.Fatal(err)
	}
	if err = pool.QueryRow(ctx, `select count(*),count(*) filter(where artifact.status='active'),
		count(*) filter(where file.status='active') from catalog_import_job_artifacts artifact
		join oss_files file on file.id=artifact.oss_file_id where artifact.job_id=$1`, jobID).
		Scan(&artifactCount, &activeArtifacts, &derivedFiles); err != nil {
		t.Fatal(err)
	}
	if err = pool.QueryRow(ctx, `select count(*) from oss_object_deletion_outbox
		where oss_file_id=$1 and reason='mod-export-import-consumed'`, sourceFileID).Scan(&sourceDeletions); err != nil {
		t.Fatal(err)
	}
	providerMu.Lock()
	gets, puts := sourceGets, providerPuts
	providerMu.Unlock()
	if jobStatus != "ready" || sourceStatus != "deleted" || artifactCount != 3 || activeArtifacts != 3 || derivedFiles != 3 ||
		sourceDeletions != 1 || gets != 1 || puts != 3 {
		t.Fatalf("lifecycle job/source/artifacts/files/deletion/provider=%s/%s/%d/%d/%d/%d/%dGET/%dPUT",
			jobStatus, sourceStatus, artifactCount, activeArtifacts, derivedFiles, sourceDeletions, gets, puts)
	}
	if !strings.Contains(response.Body.String(), jobID) {
		t.Fatalf("HTTP response did not expose created job %s: %s", jobID, response.Body.String())
	}

	cancelJobID, cancelRunToken := newExportID(), newExportID()
	if _, err = pool.Exec(ctx, `insert into catalog_import_jobs(
		id,mod_id,package_id,target_version_id,importer_version,status,progress,current_stage,created_by,run_token,heartbeat_at,requested_publication_mode)
		select $1,mod_id,package_id,target_version_id,'test008-cancel','importing',70,'assets',created_by,$2,now(),requested_publication_mode
		from catalog_import_jobs where id=$3`, cancelJobID, cancelRunToken, jobID); err != nil {
		t.Fatal(err)
	}
	cancelAsset := modExportUploadAsset{
		ObjectKey: "mcmods/test008/cancel-" + nonce + ".png", Original: "cancel.png",
		Digest: sha256Hex([]byte("png")), ContentType: "image/png", ByteLength: 3, Data: []byte("png"),
	}
	if _, err = server.registerCatalogImportArtifacts(
		ctx, cancelJobID, cancelRunToken, ossConfig, actorID, iconRendererImportSource, []modExportUploadAsset{cancelAsset},
	); err != nil {
		t.Fatal(err)
	}
	putEntered, releasePut := make(chan struct{}), make(chan struct{})
	putResult := make(chan error, 1)
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releasePut) }) }
	defer release()
	go func() {
		putResult <- server.catalogImportUploadGuard(cancelJobID, cancelRunToken)(ctx, cancelAsset.ObjectKey, func(uploadCtx context.Context) error {
			close(putEntered)
			select {
			case <-releasePut:
				return nil
			case <-uploadCtx.Done():
				return uploadCtx.Err()
			}
		})
	}()
	select {
	case <-putEntered:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	cancelTx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = cancelTx.Exec(ctx, `set local lock_timeout='100ms'`); err != nil {
		_ = cancelTx.Rollback(ctx)
		t.Fatal(err)
	}
	err = server.compensateCatalogImportArtifactsTx(ctx, cancelTx, cancelJobID, cancelRunToken, "test008-concurrent-cancel")
	var guarded bool
	if err == nil {
		err = cancelTx.QueryRow(ctx, `select a.cleanup_reason='test008-concurrent-cancel' and a.status='planned' and f.status='pending' and not exists(select from oss_object_deletion_outbox where oss_file_id=f.id)
 from catalog_import_job_artifacts a join oss_files f on f.id=a.oss_file_id where a.job_id=$1`, cancelJobID).Scan(&guarded)
	}
	_ = cancelTx.Rollback(ctx)
	if err != nil || !guarded {
		t.Fatalf("compensation overtook an in-flight PUT: %v", err)
	}
	release()
	if err = <-putResult; err != nil {
		t.Fatal(err)
	}
	cancelRequest := httptest.NewRequest(http.MethodPost, "/api/v1/mods/"+modSiteID+"/catalog-imports/"+cancelJobID+"/cancel", nil)
	cancelRequest.SetPathValue("siteId", modSiteID)
	cancelRequest.SetPathValue("jobId", cancelJobID)
	cancelRequest = cancelRequest.WithContext(context.WithValue(ctx, claimsContextKey, security.Claims{
		Subject: actorID, PermissionRules: []security.PermissionRule{{Code: "project.edit", Allow: true, Priority: 100}},
	}))
	cancelResponse := httptest.NewRecorder()
	server.cancelModExportJob(cancelResponse, cancelRequest)
	if cancelResponse.Code != http.StatusOK {
		t.Fatalf("cancel import HTTP status=%d body=%s", cancelResponse.Code, cancelResponse.Body.String())
	}
	var cancelJobStatus, cancelArtifactStatus, cancelFileStatus string
	var cancelDeletion int
	if err = pool.QueryRow(ctx, `select job.status,artifact.status,file.status
		from catalog_import_jobs job join catalog_import_job_artifacts artifact on artifact.job_id=job.id
		join oss_files file on file.id=artifact.oss_file_id where job.id=$1`, cancelJobID).
		Scan(&cancelJobStatus, &cancelArtifactStatus, &cancelFileStatus); err != nil {
		t.Fatal(err)
	}
	if err = pool.QueryRow(ctx, `select count(*) from oss_object_deletion_outbox deletion
		join catalog_import_job_artifacts artifact on artifact.oss_file_id=deletion.oss_file_id
		where artifact.job_id=$1 and deletion.reason='catalog-import-cancelled'`, cancelJobID).Scan(&cancelDeletion); err != nil {
		t.Fatal(err)
	}
	if cancelJobStatus != "cancelled" || cancelArtifactStatus != "abandoned" || cancelFileStatus != "deleted" || cancelDeletion != 1 {
		t.Fatalf("cancel job/artifact/file/deletion=%s/%s/%s/%d", cancelJobStatus, cancelArtifactStatus, cancelFileStatus, cancelDeletion)
	}
	latePut := false
	err = server.catalogImportUploadGuard(cancelJobID, cancelRunToken)(ctx, cancelAsset.ObjectKey, func(context.Context) error {
		latePut = true
		return nil
	})
	if !errors.Is(err, errModExportLeaseLost) || latePut {
		t.Fatalf("cancelled attempt allowed late PUT: called=%t error=%v", latePut, err)
	}

	// Fail after every provider PUT but inside final activation. Existing
	// active artifacts remain valid; NOT VALID applies the injected check to
	// new writes only, in this automatically dropped test database.
	// A new upload gets a fresh key. Re-activating the consumed source
	// would cause the deletion worker to protect it as a live reference.
	queueVersion := func(label string, payload []byte) string {
		t.Helper()
		nextJob, nextPackage := newExportID(), newExportID()
		var nextVersion, nextSource int64
		if err := pool.QueryRow(ctx, `insert into mod_content_versions(mod_id,label,status,created_by,updated_by)
			values($1,$2,'active',$3,$3) returning id`, modID, "TEST-008 "+label, actorID).Scan(&nextVersion); err != nil {
			t.Fatal(err)
		}
		digest := sha256Hex(payload)
		rawKey, attempt := ossRoleRoot(ossConfig, "raw")+"/test008/"+label+"-"+nonce+".json", newExportID()
		if err := pool.QueryRow(ctx, `insert into oss_files(
		api_endpoint,use_cname,source_hash_verified,stored_sha256,bucket,endpoint,region,object_key,category,source,original_name,source_original_name,
		content_type,size_bytes,source_size_bytes,sha256,uploader_id,status,scan_status)
		select api_endpoint,use_cname,true,$4,bucket,endpoint,region,$2,category,source,original_name,source_original_name,
			content_type,$3,$3,$4,uploader_id,'active','clean'
		from oss_files where id=$1 and status='deleted' returning id`,
			sourceFileID, ossSealedKey(ossConfig, rawKey, attempt), len(payload), digest).Scan(&nextSource); err != nil {
			t.Fatal(err)
		}
		providerMu.Lock()
		objects["/"+ossSealedKey(ossConfig, rawKey, attempt)] = payload
		providerMu.Unlock()
		seedTestUploadReceipt(t, ctx, pool, nextSource, rawKey, attempt)
		if _, err := pool.Exec(ctx, `insert into catalog_import_packages(
		id,sha256,archive_file_id,archive_name,schema_version,exporter_version,minecraft_version,loader,
		manifest,namespaces,profile,uploaded_by)
		select $1,$4,$2,archive_name,schema_version,exporter_version,minecraft_version,loader,
			manifest,namespaces,profile,uploaded_by from catalog_import_packages
		where id=(select package_id from catalog_import_jobs where id=$3)`, nextPackage, nextSource, jobID, digest); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `insert into catalog_import_jobs(
		id,mod_id,package_id,target_version_id,importer_version,status,progress,current_stage,created_by,requested_publication_mode)
		select $1,mod_id,$4,$3,importer_version,'queued',0,'queued',created_by,requested_publication_mode
		from catalog_import_jobs where id=$2`, nextJob, jobID, nextVersion, nextPackage); err != nil {
			t.Fatal(err)
		}
		return nextJob
	}
	failedJobID := queueVersion("retry", changedPayload)
	if _, err = pool.Exec(ctx, `alter table catalog_import_job_artifacts add constraint test008_reject_activation
		check(status<>'active') not valid`); err != nil {
		t.Fatal(err)
	}
	failedMessage, _ := json.Marshal(modExportJobMessage{JobID: failedJobID})
	if err = worker.handle(ctx, failedMessage); err == nil {
		t.Fatal("injected final activation failure was swallowed")
	}
	var activationErr *pgconn.PgError
	if !errors.As(err, &activationErr) || activationErr.Code != "23514" || activationErr.ConstraintName != "test008_reject_activation" {
		t.Fatalf("failure did not reach the exact injected activation constraint: %v", err)
	}
	t.Logf("injected finalization result: %v", err)
	var failedStatus string
	var abandoned, deleted, deletionJobs, staging int
	if err = pool.QueryRow(ctx, `select status from catalog_import_jobs where id=$1`, failedJobID).Scan(&failedStatus); err != nil {
		t.Fatal(err)
	}
	if err = pool.QueryRow(ctx, `select count(*) filter(where artifact.status='abandoned'),
		count(*) filter(where file.status='deleted'),count(deletion.id)
		from catalog_import_job_artifacts artifact join oss_files file on file.id=artifact.oss_file_id
		left join oss_object_deletion_outbox deletion on deletion.oss_file_id=file.id
		where artifact.job_id=$1`, failedJobID).Scan(&abandoned, &deleted, &deletionJobs); err != nil {
		t.Fatal(err)
	}
	if err = pool.QueryRow(ctx, `select count(*) from catalog_import_revisions where job_id=$1 and status='staging'`, failedJobID).Scan(&staging); err != nil {
		t.Fatal(err)
	}
	providerMu.Lock()
	gets, puts = sourceGets, providerPuts
	providerMu.Unlock()
	if failedStatus != "failed" || abandoned != 3 || deleted != 3 || deletionJobs != 3 || staging != 0 || gets != 2 || puts != 6 {
		t.Fatalf("failed job/artifacts/files/deletions/staging/provider=%s/%d/%d/%d/%d/%dGET/%dPUT",
			failedStatus, abandoned, deleted, deletionJobs, staging, gets, puts)
	}
	// Public/CDN endpoint differs deliberately from the provider endpoint.
	// Cleanup must use the persisted write target, never send DELETE to CDN.
	deletionWorker := &OSSDeletionWorker{server: server, workerID: "test008-deletion"}
	deletionWorker.drain(ctx)
	var completedDeletions int
	if err = pool.QueryRow(ctx, `select count(*) from oss_object_deletion_outbox deletion
		join catalog_import_job_artifacts artifact on artifact.oss_file_id=deletion.oss_file_id
		where artifact.job_id=$1 and deletion.status='completed'`, failedJobID).Scan(&completedDeletions); err != nil {
		t.Fatal(err)
	}
	providerMu.Lock()
	deletes := providerDeletes
	providerMu.Unlock()
	if completedDeletions != 3 || deletes != 5 {
		t.Fatalf("provider compensation completed=%d DELETE=%d, want 3/5", completedDeletions, deletes)
	}
	// The original files must still be usable after another attempt failed
	// and was compensated. No new artifact is allowed through the check.
	reuseJob := queueVersion("reuse", providerPayload)
	reuseMessage, _ := json.Marshal(modExportJobMessage{JobID: reuseJob})
	if err := worker.handle(ctx, reuseMessage); err != nil {
		t.Fatal(err)
	}
	var reused bool
	if err := pool.QueryRow(ctx, `select count(distinct m.oss_file_id)=3 and bool_and(f.status='active')
		and not exists(select from catalog_media_holds where job_id=$1)
		and not exists(select from catalog_import_job_artifacts where job_id=$1)
		from catalog_import_revisions r join catalog_import_media m on m.revision_id=r.id
		join oss_files f on f.id=m.oss_file_id
		join catalog_import_job_artifacts a on a.oss_file_id=f.id and a.job_id=$2 and a.status='active'
		where r.job_id=$1 and r.status='ready'`, reuseJob, jobID).Scan(&reused); err != nil || !reused {
		t.Fatalf("reused revision lost original files or retained temporary references: %v", err)
	}
	providerMu.Lock()
	defer providerMu.Unlock()
	if sourceGets != 3 || providerPuts != 6 || providerDeletes != 5 {
		t.Fatalf("unexpected provider requests after reuse: %d GET, %d PUT, %d DELETE", sourceGets, providerPuts, providerDeletes)
	}
}
