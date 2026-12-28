package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"mcmods-cn-backend/internal/config"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestWaveSettingsNoGapIntegration(t *testing.T) {
	f := newTEST037Fixture(t)
	grantTEST044Permissions(t, f.ctx, f.db, f.userIDs[f.editor], "oss.write", "oss.read")
	f.server.cfg.OSSGate = new(config.OSSAvailability)
	current, e := readOSSConfig(f.ctx, f.db, f.server.cfg.SettingsEncryptionKey)
	if e != nil {
		t.Fatal(e)
	}
	f.server.cfg.OSSGate.Publish("ready", current.revision)
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	callback := func() { close(started); <-release }
	f.store.lifecycleBarrier.Store(&callback)
	candidate := f.cfg
	candidate.EditRevision = ossEditRevision(current)
	candidate.PublicEndpoint = "https://cdn.private.test"
	t.Setenv("MCMODS_OSS_PRIVATE_ORIGINS", candidate.PublicEndpoint)
	candidate.AccessKeySecret = ""
	raw, _ := json.Marshal(candidate)
	done := make(chan int, 1)
	go func() {
		r, _ := http.NewRequestWithContext(f.ctx, "PUT", f.origin.URL+"/api/v1/admin/config/oss", bytes.NewReader(raw))
		r.Header.Set("Authorization", "Bearer "+f.editor)
		r.Header.Set("Content-Type", "application/json")
		resp, e := f.origin.Client().Do(r)
		if e != nil {
			done <- 0
			return
		}
		resp.Body.Close()
		done <- resp.StatusCode
	}()
	select {
	case <-started:
	case code := <-done:
		t.Fatal("save never checked policy", code)
	case <-time.After(5 * time.Second):
		t.Fatal("no lifecycle request")
	}
	before := time.Now()
	f.ticket(t, f.editor, waveSign, "during.zip", "application/zip", "owned", []byte("issued while waiting"))
	if time.Since(before) > 4*time.Second {
		t.Fatal("presign waited for provider")
	}
	unblock()
	if code := <-done; code != 200 {
		t.Fatal(code)
	}
	next, e := f.server.ossConfigFromSettingsStrictWithQueryer(f.ctx, f.db)
	if e != nil || next.revision == current.revision || next.PublicEndpoint != candidate.PublicEndpoint || next.AccessKeySecret != current.AccessKeySecret {
		t.Fatal("candidate publication", e)
	}
	// Stale writes must fail even when the secret presence flags are unchanged.
	f.require(t, f.editor, "PUT", "/api/v1/admin/config/oss", candidate, 409)
	candidate.EditRevision = ossEditRevision(next)
	candidate.Endpoint = "http://not-allowed.test"
	f.require(t, f.editor, "PUT", "/api/v1/admin/config/oss", candidate, 400)
	if got, e := f.server.ossConfigFromSettingsStrictWithQueryer(f.ctx, f.db); e != nil || got.revision != next.revision {
		t.Fatal("failed save affected live config", e)
	}
	key := ossUserPrefix(next.Prefix, f.userIDs[f.editor]) + "/generated.png"
	id, e := f.server.writeGeneratedOSSObject(f.ctx, key, "generated.png", "image/png", testTransparentPNG(t, 32), f.userIDs[f.editor], "sticker_derived")
	if e != nil {
		t.Fatal(e)
	}
	tx, e := f.db.Begin(f.ctx)
	if e != nil {
		t.Fatal(e)
	}
	defer tx.Rollback(f.ctx)
	if e = f.server.tombstoneOSSFileTx(f.ctx, tx, id, "wave"); e != nil {
		t.Fatal(e)
	}
	var endpoint string
	if err := tx.QueryRow(f.ctx, "select endpoint from oss_object_deletion_outbox where object_key=$1", key).Scan(&endpoint); err != nil || endpoint != next.Endpoint || endpoint == candidate.PublicEndpoint {
		t.Fatal("wrong cleanup endpoint", err)
	}
}

func TestWaveEvidenceScanIntegration(t *testing.T) {
	f := newTEST037Fixture(t)
	grantTEST044Permissions(t, f.ctx, f.db, f.userIDs[f.reviewer], "oss.write", "oss.read")
	data := []byte("report text")
	tk := f.ticket(t, f.editor, "/api/v1/reports/evidence/uploads", "report.txt", "application/octet-stream", "unused", data)
	f.put(t, tk, data)
	receipt := decodeTEST022Data[map[string]any](t, f.require(t, f.editor, "POST", "/api/v1/reports/evidence/uploads/complete", tk.completion(), 201))
	inspectPendingReceipt(t, f, receipt)
	var fileID string
	if e := f.db.QueryRow(f.ctx, `select f.public_id from oss_files f join report_evidence e on f.object_key=e.object_key where e.public_id=$1 and e.content_type='text/plain' and f.content_type=e.content_type`, receipt["id"]).Scan(&fileID); e != nil {
		t.Fatal(e)
	}
	scan := func(status string) {
		f.require(t, f.reviewer, "PATCH", "/api/v1/admin/oss/files/"+fileID+"/scan", map[string]any{"status": status}, 200)
	}
	check := func(status string, retired bool) {
		t.Helper()
		var ok bool
		if e := f.db.QueryRow(f.ctx, `select status=$2 and scan_retired=$3 and case when $3 then cleanup_after<=now() when $2='bound' then cleanup_after='infinity'::timestamptz else cleanup_after>now() and isfinite(cleanup_after) end from report_evidence where public_id=$1`, receipt["id"], status, retired).Scan(&ok); e != nil || !ok {
			t.Fatal(status, retired, e)
		}
	}
	scan("rejected")
	check("pending_delete", true)
	scan("clean")
	check("temporary", false)
	var target string
	if e := f.db.QueryRow(f.ctx, "select public_id from users where id=$1", f.userIDs[f.denied]).Scan(&target); e != nil {
		t.Fatal(e)
	}
	f.require(t, f.editor, "POST", "/api/v1/reports", map[string]any{"targetType": "user", "targetId": target, "reasonCode": "harassment", "detail": "evidence lifecycle", "evidenceIds": []any{receipt["id"]}}, 201)
	scan("rejected")
	scan("clean")
	check("bound", false)
	if _, e := f.db.Exec(f.ctx, `update reports set status='resolved_valid',resolved_at=now() where reporter_id=$1`, f.userIDs[f.editor]); e != nil {
		t.Fatal(e)
	}
	scan("rejected")
	scan("clean")
	check("pending_delete", false)
	if _, e := f.db.Exec(f.ctx, `update reports set status='pending',resolved_at=null where reporter_id=$1`, f.userIDs[f.editor]); e != nil {
		t.Fatal(e)
	}
	scan("clean")
	check("bound", false)
	f.require(t, f.reviewer, "POST", "/api/v1/admin/oss/files/presign", map[string]any{"fileId": fileID}, 404)
}

func TestWaveQueueReplayAndPauseIntegration(t *testing.T) {
	f := newTEST037Fixture(t)
	grantTEST044Permissions(t, f.ctx, f.db, f.userIDs[f.reviewer], "admin.config.write", "admin.config.read")
	var ids []string
	if e := f.db.QueryRow(f.ctx, `with jobs as(insert into oss_object_deletion_outbox(bucket,endpoint,region,object_key,failure_class,status,raw_hold_reason) select $1,$2,$3,'test-'||n,'timeout','dead','hold' from generate_series(1,3)n returning public_id) select array_agg(public_id) from jobs`, f.cfg.Bucket, f.cfg.Endpoint, f.cfg.Region).Scan(&ids); e != nil {
		t.Fatal(e)
	}
	route := "/api/v1/admin/infrastructure/oss-deletions"
	page := decodeTEST022Data[struct {
		NextCursor string
		Items      []struct{ ID, RawHoldReason string }
	}](t, f.require(t, f.reviewer, "GET", route+"?failureClass=timeout&limit=1", nil, 200))
	if len(page.Items) != 1 || page.NextCursor == "" || page.Items[0].RawHoldReason != "hold" {
		t.Fatal(page)
	}
	f.require(t, f.reviewer, "GET", route+"?failureClass=other&cursor="+page.NextCursor, nil, 400)
	f.require(t, f.reviewer, "GET", route+"?failureClass=timeout&cursor="+page.NextCursor, nil, 200)
	body := map[string]any{"ids": ids, "failureClass": "timeout", "preview": true}
	f.require(t, f.reviewer, "POST", route+"/replay", body, 200)
	body["preview"] = false
	body["failureClass"] = "other"
	f.require(t, f.reviewer, "POST", route+"/replay", body, 409)
	body["failureClass"] = "timeout"
	f.require(t, f.reviewer, "POST", route+"/replay", body, 202)
	f.require(t, f.reviewer, "POST", route+"/replay", body, 409)
	off := f.cfg
	off.Enabled = false
	sealed, e := f.server.sealSystemSetting(off)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = f.db.Exec(f.ctx, `update system_settings set value=$1::jsonb where key='oss.aliyun'`, sealed); e != nil {
		t.Fatal(e)
	}
	NewOSSDeletionWorker(f.server.cfg, f.db).drain(f.ctx)
	var count, audited int
	if e = f.db.QueryRow(f.ctx, `select count(*),(select count(*) from app_logs where action='oss_deletion_replayed') from oss_object_deletion_outbox where public_id=any($1) and status='pending' and attempts=0 and replay_count=1`, ids).Scan(&count, &audited); e != nil || count != 3 || audited != 3 {
		t.Fatal(count, audited, e)
	}
}

func TestWaveCoverRevisionIntegration(t *testing.T) {
	f := newTEST037Fixture(t)
	owner := f.userIDs[f.editor]
	id, public, e := f.server.createPendingBlueprint(f.ctx, owner, "example.nbt", time.Now().Add(time.Hour))
	if e != nil {
		t.Fatal(e)
	}
	if _, e = f.db.Exec(f.ctx, `update blueprints set status='ready',review_status='approved' where id=$1`, id); e != nil {
		t.Fatal(e)
	}
	raw := testTransparentPNG(t, 2)
	apng := auditOSS001PresignBody(raw, "blueprint_cover:"+public)
	apng["contentType"] = "image/apng; version=1"
	if reply := f.require(t, f.editor, "POST", waveSign, apng, 422); !bytes.Contains(reply, []byte("BLUEPRINT_ANIMATED_PNG")) {
		t.Fatal(string(reply))
	}
	tk := f.ticket(t, f.editor, waveSign, "cover.png", "image/png", "blueprint_cover:"+public, raw)
	f.put(t, tk, raw)
	auditOSSInstallTransparentCoverConversion(t, f, tk)
	file := decodeTEST022Data[map[string]any](t, f.require(t, f.editor, "POST", waveComplete, tk.completion(), 201))
	reuse := tk.completion()
	delete(reuse, "objectKey")
	f.require(t, f.editor, "POST", waveSign, reuse, 200)
	route := "/api/v1/blueprints/" + public
	body := map[string]any{"baseRevisionId": "", "title": "Custom cover", "coverFileId": file["id"], "expectedCoverFileId": "stale0000"}
	f.require(t, f.editor, "PUT", route, body, 409)
	review := defaultReviewConfig()
	review.BlueprintCreate = true
	review.BlueprintEdit = true
	doc, _ := json.Marshal(review)
	if _, e = f.db.Exec(f.ctx, `update system_settings set value=$2::jsonb where key=$1`, reviewConfigSettingKey, doc); e != nil {
		t.Fatal(e)
	}
	body["expectedCoverFileId"] = ""
	reply := decodeTEST022Data[map[string]any](t, f.require(t, f.editor, "PUT", route, body, 200))
	if reply["reviewRequired"] != true {
		t.Fatal(reply)
	}
	var staged bool
	if e = f.db.QueryRow(f.ctx, `select cover_file_id is null and exists(select from content_revisions where aggregate_key=$1 and snapshot->>'coverFileId'=$2) from blueprints where id=$3`, public, file["id"], id).Scan(&staged); e != nil || !staged {
		t.Fatal("unreviewed cover exposed", e)
	}
	tx, e := f.db.Begin(f.ctx)
	if e != nil {
		t.Fatal(e)
	}
	defer tx.Rollback(f.ctx)
	if _, e = tx.Exec(f.ctx, `update blueprints set cover_file_id=(select id from oss_files where public_id=$2) where id=$1`, id, file["id"]); e != nil {
		t.Fatal(e)
	}
	empty := ""
	e = applyBlueprintContentSnapshotTx(f.ctx, tx, id, 1, owner, blueprintContentSnapshot{PublicID: public, CoverFileID: file["id"].(string), CoverKey: file["objectKey"].(string), ExpectedCoverID: &empty})
	if !errors.Is(e, errReusableBlueprintCoverChanged) {
		t.Fatal("stale approval applied", e)
	}
}

func TestWaveRehomeLocationAndGenerationIntegration(t *testing.T) {
	f := newTEST037Fixture(t)
	key := ossUserPrefix(f.cfg.Prefix, f.userIDs[f.editor]) + "/old.png"
	id, e := f.server.writeGeneratedOSSObject(f.ctx, key, "old.png", "image/png", testTransparentPNG(t, 32), f.userIDs[f.editor], "generated")
	if e != nil {
		t.Fatal(e)
	}
	if _, e = f.db.Exec(f.ctx, `insert into mod_gallery_images(mod_id,oss_file_id,created_by) values($1,$2,$3)`, f.modID, id, f.userIDs[f.editor]); e != nil {
		t.Fatal(e)
	}
	if _, e = f.db.Exec(f.ctx, `update oss_files set api_endpoint='https://unmapped.invalid' where id=$1`, id); e != nil {
		t.Fatal(e)
	}
	before := f.store.objectReads.Load()
	if e = f.server.rehomeModGalleryOSSObjects(f.ctx, f.modID); !errors.Is(e, errOSSDeletionCredentialsUnavailable) {
		t.Fatal(e)
	}
	if _, e = f.db.Exec(f.ctx, `update oss_files set api_endpoint=$2 where id=$1`, id, f.cfg.Endpoint); e != nil {
		t.Fatal(e)
	}
	if _, e = f.db.Exec(f.ctx, `insert into oss_rehome_jobs(mod_id) values($1)`, f.modID); e != nil {
		t.Fatal(e)
	}
	worker := NewOSSRehomeWorker(f.server.cfg, f.db)
	j, e := worker.claim(f.ctx)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = f.db.Exec(f.ctx, `update oss_rehome_jobs set generation=generation+1 where mod_id=$1`, f.modID); e != nil {
		t.Fatal(e)
	}
	if e = f.server.rehomeModGalleryOSSObjects(context.WithValue(f.ctx, rehomeClaimKey{}, j), f.modID); !errors.Is(e, errOSSRehomeLeaseLost) {
		t.Fatal(e)
	}
	if f.store.objectReads.Load() != before {
		t.Fatal("stale job did remote IO")
	}
}

func TestWaveResumeIntegration(t *testing.T) {
	f := newTEST037Fixture(t)
	base := "/api/v1/mods/test013-mod/export-imports/uploads/"
	for _, size := range []int{50, 32 << 20} {
		body := map[string]any{"originalName": "export.zip", "contentType": "application/zip", "sizeBytes": size, "sha256": strings.Repeat("f", 64)}
		tk := decodeTEST022Data[test037Ticket](t, f.require(t, f.editor, "POST", base+"presign", body, 200))
		body["objectKey"] = tk.ObjectKey
		body["multipartUploadId"] = tk.Multipart.UploadID
		f.require(t, f.editor, "POST", base+"resume", body, 200)
		body["originalName"] = "other.zip"
		f.require(t, f.editor, "POST", base+"resume", body, 409)
		body["originalName"] = tk.OriginalName
		if tk.Multipart.UploadID != "" {
			if _, err := f.db.Exec(f.ctx, `update oss_multipart_sessions set status='aborted',aborted_at=now() where object_key=$1`, tk.ObjectKey); err != nil {
				t.Fatal(err)
			}
			f.require(t, f.editor, "POST", base+"resume", body, 409)
		}
		body["objectKey"] = tk.ObjectKey + "/_mcmods_sealed_v1/other.zip"
		f.require(t, f.editor, "POST", base+"resume", body, 400)
	}
}
