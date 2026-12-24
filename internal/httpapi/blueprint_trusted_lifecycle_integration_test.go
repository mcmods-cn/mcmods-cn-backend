package httpapi

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Only the middleware decision is injected. The ticket, sealed source, job,
// review, reuse, conversion, quarantine and deletion all use real handlers.
func TestWave05BlueprintSealedModeratedSystemConversionAndRetirement(t *testing.T) {
	f := newTEST036Fixture(t)
	exec := func(sql string, args ...any) {
		t.Helper()
		if tag, err := f.db.Exec(f.ctx, sql, args...); err != nil || tag.RowsAffected() == 0 {
			t.Fatalf("%s: %v %v", sql, tag, err)
		}
	}
	check := func(sql string, args ...any) {
		t.Helper()
		var valid bool
		if err := f.db.QueryRow(f.ctx, sql, args...).Scan(&valid); err != nil || !valid {
			t.Fatalf("%s: %v %v", sql, valid, err)
		}
	}
	exec(`update system_settings set value=jsonb_set(value,'{blueprintCreate}','false') where key=$1`, reviewConfigSettingKey)
	if loadReviewConfig(f.ctx, f.db).BlueprintCreate {
		t.Fatal("normal creation review must be disabled")
	}
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/users/me/oss/uploads/presign" {
			r = r.WithContext(context.WithValue(r.Context(), antiAbuseModerationContextKey, true))
		}
		f.server.ServeHTTP(w, r)
	}))
	defer origin.Close()
	f.origin = origin
	raw, _, err := encodeBlueprint(test036Document(), "nbt")
	if err != nil {
		t.Fatal(err)
	}
	upload := f.upload(t, f.editor, strings.Repeat("a", 121)+".nbt", raw)
	id := upload.publicID
	path := "/api/v1/blueprints/" + id
	check(`select title='Untitled blueprint' from blueprints where public_id=$1`, id)
	f.require(t, f.editor, "PUT", path, blueprintUpdateRequest{DefaultLocale: "en-US", Title: "short", Localizations: []catalogLocalizationEdit{{Locale: "en-US", Name: strings.Repeat("名", 121)}}}, 400)
	var staging, sealed, reason string
	err = f.db.QueryRow(f.ctx, `select binding.upload_object_key,b.original_object_key,b.forced_review_reason
 from blueprints b join oss_upload_byte_bindings binding on binding.file_id=b.original_file_id and binding.stored_object_key=b.original_object_key
 join blueprint_variants v on v.file_id=b.original_file_id and v.status='processing'
 where b.public_id=$1 and binding.status='committed'`, id).Scan(&staging, &sealed, &reason)
	if err != nil || staging == sealed || reason != "anti_abuse:upload.presign" {
		t.Fatalf("sealed source %s/%s reason %q: %v", staging, sealed, reason, err)
	}
	f.mu.Lock()
	delete(f.objects, "/"+staging)
	f.mu.Unlock()
	worker := f.worker("verified")
	if err = worker.processJob(f.ctx, upload.jobID); err != nil {
		t.Fatal(err)
	}
	check(`select review_status='pending' and published_revision_id is null from blueprints where public_id=$1`, id)
	f.require(t, "", "GET", path, nil, 404)
	f.approve(t, id)
	for _, token := range []string{f.editor, f.otherEditor} {
		req := ossDirectUploadRequest{OriginalName: "proof.nbt", ContentType: "application/octet-stream", SizeBytes: int64(len(raw)), SHA256: fmt.Sprintf("%x", sha256.Sum256(raw)), Category: "blueprints", Source: "blueprint"}
		resp := decodeTEST022Data[struct {
			UploadRequired bool
			Blueprint      struct {
				ID, Disposition, NextAction string
				CanEdit                     bool
			}
		}](t, f.require(t, token, "POST", "/api/v1/users/me/oss/uploads/presign", req, 200))
		b := resp.Blueprint
		owned := token == f.editor
		if resp.UploadRequired || b.ID != id || b.CanEdit != owned || owned && (b.Disposition != "owned" || b.NextAction != "resume") || !owned && (b.Disposition != "public" || b.NextAction != "view") {
			t.Fatalf("unsafe reuse receipt %+v", resp)
		}
	}
	userID := f.userIDs[f.otherEditor]
	zeroUsage := func() {
		check(`select not exists(select from oss_user_quota_usage where user_id=$1 and (active_stored_bytes<>0 or active_source_bytes<>0 or reserved_stored_bytes<>0 or reserved_source_bytes<>0))`, userID)
	}
	zeroUsage()
	convert := map[string]string{"format": "schem"}
	job := decodeTEST022Data[map[string]string](t, f.require(t, f.otherEditor, "POST", path+"/convert", convert, 202))
	var jobID int64
	if err = f.db.QueryRow(f.ctx, "select id from blueprint_jobs where public_id=$1 and created_by=$2", job["jobId"], userID).Scan(&jobID); err != nil {
		t.Fatal(err)
	}
	if err = worker.processJob(f.ctx, jobID); err != nil {
		t.Fatal(err)
	}
	zeroUsage()
	detail := decodeTEST022Data[struct {
		Variants []struct {
			Original  bool
			ChargedTo string
		}
	}](t, f.require(t, "", "GET", path, nil, 200))
	if len(detail.Variants) != 2 || !detail.Variants[0].Original || detail.Variants[0].ChargedTo != "owner" || detail.Variants[1].ChargedTo != "system" {
		t.Fatalf("billing projection %+v", detail)
	}
	var variant string
	if err = f.db.QueryRow(f.ctx, `select v.public_id from blueprint_variants v join blueprint_job_artifacts a on a.file_id=v.file_id
 join oss_files o on o.id=a.file_id where a.job_id=$1 and a.role='conversion' and a.status='active' and o.uploader_id is null and o.stored_sha256=v.sha256 and o.sha256=v.sha256`, jobID).Scan(&variant); err != nil {
		t.Fatal(err)
	}
	download := path + "/variants/" + variant + "/download"
	f.requireWithKey(t, "", "POST", download, nil, 200, newExportID())
	render := func(etag string, want int) string {
		t.Helper()
		req, e := http.NewRequestWithContext(f.ctx, "GET", origin.URL+path+"/render", nil)
		if e != nil {
			t.Fatal(e)
		}
		if etag != "" {
			req.Header.Set("If-None-Match", etag)
		}
		resp, e := origin.Client().Do(req)
		if e != nil {
			t.Fatal(e)
		}
		defer resp.Body.Close()
		n, e := io.Copy(io.Discard, resp.Body)
		if e != nil || resp.StatusCode != want || want == 200 && (resp.Header.Get("ETag") == "" || n == 0) || want == 304 && n != 0 {
			t.Fatalf("preview %d bytes=%d headers=%v: %v", resp.StatusCode, n, resp.Header, e)
		}
		return resp.Header.Get("ETag")
	}
	etag := render("", 200)
	f.shortGET.Store(true)
	short, transportError := origin.Client().Get(origin.URL + path + "/render")
	if transportError == nil {
		_, transportError = io.Copy(io.Discard, short.Body)
		short.Body.Close()
		if transportError == nil && short.StatusCode == 200 {
			t.Fatal("short render stream reported success")
		}
	}
	f.shortGET.Store(false)
	f.failGET.Store(true)
	render(etag, 304)
	f.failGET.Store(false)
	exec(`update oss_files set status='quarantined' where id=(select normalized_file_id from blueprints where public_id=$1)`, id)
	render(etag, 404)
	f.require(t, f.otherEditor, "POST", path+"/convert", convert, 409)
	exec(`update oss_files set status='active' where id=(select normalized_file_id from blueprints where public_id=$1)`, id)
	exec(`update oss_files set status='quarantined' where id=(select original_file_id from blueprints where public_id=$1)`, id)
	render(etag, 404)
	hidden := decodeTEST022Data[struct {
		Variants        []any
		RenderAvailable bool
	}](t, f.require(t, "", "GET", path, nil, 200))
	if hidden.RenderAvailable || len(hidden.Variants) > 0 {
		t.Fatal("quarantined file advertised")
	}
	f.requireWithKey(t, "", "POST", download, nil, 404, newExportID())
	f.require(t, f.otherEditor, "POST", path+"/convert", convert, 409)
	exec(`update blueprints set cover_file_id=null,cover_object_key='' where public_id=$1`, id)
	check(`select retire_at>now()+interval '6 days' from blueprint_job_artifacts where role='cover'`)
	exec(`update blueprints set status='deleted' where public_id=$1`, id)
	check(`select count(*)=3 and count(retire_at)=3 from blueprint_job_artifacts where status='active'`)
	if err = worker.retireBlueprintArtifacts(f.ctx); err != nil {
		t.Fatal(err)
	}
	check(`select count(*)=3 from blueprint_job_artifacts where status='active'`)
	exec(`update blueprint_job_artifacts set retire_at=now()-interval '1 second',legal_hold=role='conversion'`)
	exec(`update users set avatar_file_id=(select file_id from blueprint_job_artifacts where role='cover') where id=$1`, userID)
	if err = worker.retireBlueprintArtifacts(f.ctx); err != nil {
		t.Fatal(err)
	}
	check(`select count(*)=2 from blueprint_job_artifacts where status='active' and role in ('cover','conversion')`)
	exec(`update users set avatar_file_id=null where id=$1`, userID)
	exec(`update blueprint_job_artifacts set retire_at=now() where role='cover'`)
	if err = worker.retireBlueprintArtifacts(f.ctx); err != nil {
		t.Fatal(err)
	}
	check(`select count(*)=2 from blueprint_job_artifacts a join oss_files o on o.id=a.file_id join oss_object_deletion_outbox d on d.oss_file_id=o.id and d.endpoint=a.endpoint and d.object_key=a.object_key where a.status='abandoned' and o.status='deleted'`)
	check(`select count(*)=1 from blueprint_job_artifacts where status='active' and legal_hold`)
}

func TestWave05BlueprintRejectsCorruptSourceAndArtifacts(t *testing.T) {
	f := newTEST036Fixture(t)
	raw, _, err := encodeBlueprint(test036Document(), "nbt")
	if err != nil {
		t.Fatal(err)
	}
	worker := f.worker("storage-proof")
	u := f.upload(t, f.editor, "artifact.nbt", raw)
	f.corruptPUT.Store(true)
	if err = worker.processJob(f.ctx, u.jobID); !errors.Is(err, errOSSByteMismatch) {
		t.Fatalf("same-length corrupted artifact: %v", err)
	}
	f.corruptPUT.Store(false)
	var clean bool
	if err = f.db.QueryRow(f.ctx, `select count(*)=1 and bool_and(a.status='abandoned' and file.status='deleted' and file.stored_sha256='' and exists(
 select from oss_object_deletion_outbox d where d.oss_file_id=file.id and d.object_key=file.object_key and d.endpoint=a.endpoint))
 from blueprint_job_artifacts a join oss_files file on file.id=a.file_id where a.job_id=$1`, u.jobID).Scan(&clean); err != nil || !clean {
		t.Fatalf("unverified artifact or missing cleanup: %v", err)
	}
	if err = worker.processJob(f.ctx, u.jobID); err != nil {
		t.Fatalf("retry after storage repair: %v", err)
	}
	second := test036Document()
	second.DataVersion++
	raw, _, err = encodeBlueprint(second, "nbt")
	if err != nil {
		t.Fatal(err)
	}
	u = f.upload(t, f.editor, "untrusted.nbt", raw)
	var key string
	if err = f.db.QueryRow(f.ctx, `select original_object_key from blueprints where public_id=$1`, u.publicID).Scan(&key); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.objects["/"+key].data[0] ^= 1
	f.mu.Unlock()
	if err = worker.processJob(f.ctx, u.jobID); !errors.Is(err, errOSSByteMismatch) || !errors.Is(err, errBlueprintInput) {
		t.Fatalf("modified input: %v", err)
	}
	if err = worker.processJob(f.ctx, u.jobID); err != nil {
		t.Fatalf("redelivery %v", err)
	}
	if err = f.db.QueryRow(f.ctx, `select status='failed' and attempts=1 and not exists(select from blueprint_job_artifacts a where a.job_id=$1) from blueprint_jobs where id=$1`, u.jobID).Scan(&clean); err != nil || !clean {
		t.Fatalf("untrusted source yielded work: %v", err)
	}
	cancelled, cancel := context.WithCancel(f.ctx)
	cancel()
	if owned, e := f.server.userOwnsBlueprintObject(cancelled, f.userIDs[f.editor], key, ossConfigPayload{}); owned || !errors.Is(e, context.Canceled) {
		t.Fatalf("lost ownership lookup error: %v", e)
	}
}
