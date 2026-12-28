package httpapi

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	aliyunoss "github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss"
	"hash/crc32"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

const waveSign = "/api/v1/users/me/oss/uploads/presign"
const waveComplete = "/api/v1/users/me/oss/uploads/complete"

func TestWaveStoragePolicy(t *testing.T) {
	t.Setenv("MCMODS_OSS_API_HOSTS", "oss.private.test")
	for _, origin := range []string{"http://oss-cn-a.aliyuncs.com", "https://oss-cn-b.aliyuncs.com", "https://oss-cn-a.aliyuncs.com.evil.test", "https://oss.private.test:8080", "https://127.0.0.1", "https://oss.private.test?#", "https://u@oss.private.test", "https://oss.private.test/p"} {
		if validStorageOrigin(origin, "cn-a", "production", true) {
			t.Fatal(origin)
		}
	}
	old := defaultOSSConfig()
	old.Endpoint = "https://oss.private.test"
	old.Region = "cn-a"
	old.Bucket = "bucket"
	old.Enabled = true
	old.AccessKeyID = "key"
	old.AccessKeySecret = "secret"
	old.SecurityToken = "old-token"
	old = normalizeOSSConfig(old)
	for _, v := range []string{"keep", "clear", "replace", "missing", "invalid", "empty", "default"} {
		next := old
		next.SecurityToken = ""
		next.AccessKeySecret = ""
		next.AllowedExtensions = nil
		switch v {
		case "clear":
			next.ClearSecurityToken = true
		case "replace":
			next.SecurityToken = "new"
		case "missing":
			next.Endpoint = "https://oss-cn-a.aliyuncs.com"
		case "invalid":
			next.AllowedExtensions = []string{"png", "..."}
		case "empty":
			next.AllowedExtensions = []string{}
		case "default":
			next.RestoreDefaultExtensions = true
		}
		err := prepareOSSSettings(&next, old, "production")
		if (err != nil) != (v == "invalid" || v == "missing") {
			t.Fatal(v, err)
		}
		if err == nil && (next.AccessKeySecret != "secret" || v == "keep" && next.SecurityToken != "old-token" || v == "clear" && next.SecurityToken != "" || v == "replace" && next.SecurityToken != "new" || v == "empty" && allowedUploadExtension(".png", next.AllowedExtensions) || v == "default" && !allowedUploadExtension(".png", next.AllowedExtensions)) {
			t.Fatal(v)
		}
	}
	if absenceRecheck(0) != time.Hour || absenceRecheck(3) != 8*time.Hour || absenceRecheck(60) != 30*24*time.Hour || ossReadBudget(2<<30) < 15*time.Minute {
		t.Fatal("invalid cleanup budgets")
	}
	lost := errors.New("lost")
	if e := withOSSLeaseRenewal(t.Context(), time.Millisecond, func(context.Context) error { return lost }, func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }); !errors.Is(e, lost) {
		t.Fatal(e)
	}
	s := new(Server)
	for _, kind := range []string{"byte_binding_cleanup", "unissued_multipart_cleanup", "unknown"} {
		s.observeOSSWriteFailure(kind, "key", lost)
	}
	m := s.ossWrites.snapshot()
	if m.ByteCleanupFailures != 1 || m.UnissuedCleanupFailures != 1 {
		t.Fatal(m)
	}
}

func TestWaveMultipartSignedLengths(t *testing.T) {
	cfg := ossConfigPayload{Enabled: true, Bucket: "owned", Endpoint: "https://oss-cn-a.aliyuncs.com", Region: "cn-a", AccessKeyID: "key", AccessKeySecret: "secret"}
	c := newOSSClient(cfg, cfg.Endpoint, false)
	size := ossMultipartPartSize*2 + 45
	ticket, err := presignExistingOSSMultipartUpload(t.Context(), c, cfg, "root/key", "upload-owner-12345", size, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if ticket.ExpiresAt.IsZero() || ticket.ExpiresAt.After(ticket.LatestExpiry) || len(ticket.Parts) != 3 {
		t.Fatal("wrong expiry")
	}
	var list aliyunoss.ListPartsResult
	for i, p := range ticket.Parts {
		u, _ := url.Parse(p.URL)
		if u.Query().Get("x-oss-additional-headers") != "content-length" {
			t.Fatalf("part %d unsigned body size, additional headers %q", i, u.Query().Get("x-oss-additional-headers"))
		}
		list.Parts = append(list.Parts, aliyunoss.Part{PartNumber: int32(i + 1), Size: p.SizeBytes, ETag: aliyunoss.Ptr("etag")})
	}
	if _, err = checkedOSSParts(&list, size); err != nil {
		t.Fatal(err)
	}
	list.Parts[0].Size--
	list.Parts[1].Size++
	if _, err = checkedOSSParts(&list, size); err == nil {
		t.Fatal("offsetting length errors accepted")
	}
	if _, err = presignExistingOSSMultipartUpload(t.Context(), c, cfg, "root/_mcmods_sealed_v1/key", "upload-owner-12345", size, time.Minute); err == nil {
		t.Fatal("sealed key resumed")
	}
}

func TestWaveRasterArchive(t *testing.T) {
	raw := testTransparentPNG(t, 32)
	for _, name := range []string{"acTL", "fcTL", "fdAT"} {
		chunk := make([]byte, 20)
		binary.BigEndian.PutUint32(chunk, 8)
		copy(chunk[4:], name)
		binary.BigEndian.PutUint32(chunk[16:], crc32.ChecksumIEEE(chunk[4:16]))
		x := append(bytes.Clone(raw[:33]), chunk...)
		x = append(x, raw[33:]...)
		if _, e := validateRasterImageBytes(x, "image/png"); e == nil {
			t.Fatal(name)
		}
	}
	for _, bad := range [][]byte{raw[:len(raw)-1], append(bytes.Clone(raw), 0)} {
		if _, e := validateRasterImageBytes(bad, "image/png"); e == nil {
			t.Fatal("invalid PNG")
		}
	}
	for _, bad := range []string{"a/CON.txt", "a/aux", "a/b.", "a/b ", "a/nul.json", "x:y", "COM1.jar", "a/evil*"} {
		if _, ok := portableArchiveEntryName(bad, 10); ok {
			t.Fatal(bad)
		}
	}
	if portableArchiveKey("É.TEXT") != portableArchiveKey("e\u0301.text") {
		t.Fatal("normalization")
	}
	archive := func(data []byte) []byte {
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		w, e := zw.CreateHeader(&zip.FileHeader{Name: "evidence.txt", Method: zip.Store})
		if e != nil {
			t.Fatal(e)
		}
		if _, e = w.Write(data); e != nil {
			t.Fatal(e)
		}
		if e = zw.Close(); e != nil {
			t.Fatal(e)
		}
		return buf.Bytes()
	}
	payload := []byte("original body")
	good := archive(payload)
	if err := validateReportEvidenceZIP(good); err != nil {
		t.Fatal(err)
	}
	if validateReportEvidenceZIP(archive(good)) == nil {
		t.Fatal("disguised archive accepted")
	}
	good[bytes.Index(good, payload)] ^= 1
	if validateReportEvidenceZIP(good) == nil {
		t.Fatal("broken CRC")
	}
}

func TestWaveUploadIntentIntegration(t *testing.T) {
	f := newTEST037Fixture(t)
	data := []byte("typed owner proof")
	ticket := f.ticket(t, f.editor, waveSign, "proof.zip", "application/octet-stream", "owned", data)
	url1, _ := url.Parse(ticket.URL)
	if url1.Query().Get("x-oss-additional-headers") != "content-length" {
		t.Fatal("PUT size is unsigned")
	}
	f.put(t, ticket, data)
	for k, v := range map[string]any{"originalName": "changed.zip", "source": "other", "sizeBytes": 3, "sha256": strings.Repeat("f", 64), "contentType": "application/zip"} {
		bad := ticket.completion()
		bad[k] = v
		f.require(t, f.editor, "POST", waveComplete, bad, 409)
	}
	if f.store.objectReads.Load() != 0 {
		t.Fatal("read before authorization")
	}
	f.store.shortReads.Store(true)
	reply := f.require(t, f.editor, "POST", waveComplete, ticket.completion(), 503)
	if !bytes.Contains(reply, []byte("OSS_READ_RETRY")) {
		t.Fatal(string(reply))
	}
	f.store.shortReads.Store(false)
	for _, status := range []int{201, 200} {
		file := decodeTEST022Data[map[string]any](t, f.require(t, f.editor, "POST", waveComplete, ticket.completion(), status))
		inspectPendingReceipt(t, f, file)
	}
	owner := f.userIDs[f.editor]
	lookup := ossFileHashLookup{Location: &f.cfg, UploaderID: &owner, Source: "owned", ScanStatuses: []string{"pending"}}
	if _, ok, e := f.server.findExistingOSSFileByHashExact(f.ctx, ticket.SHA256, ticket.SizeBytes, lookup); e != nil || !ok {
		t.Fatal("current storage miss", e)
	}
	other := f.cfg
	other.Bucket = "another"
	lookup.Location = &other
	if _, ok, e := f.server.findExistingOSSFileByHashExact(f.ctx, ticket.SHA256, ticket.SizeBytes, lookup); e != nil || ok {
		t.Fatal("other location reused", e)
	}
	for _, fallback := range []bool{false, true} {
		f.store.versioned.Store(true)
		f.store.omitSourceVersion.Store(fallback)
		raw := []byte("immutable version")
		if fallback {
			raw = append(raw, '!')
		}
		tk := f.ticket(t, f.editor, waveSign, "version.zip", "application/octet-stream", "owned", raw)
		f.put(t, tk, raw)
		before := f.store.objectReads.Load()
		f.require(t, f.editor, "POST", waveComplete, tk.completion(), 201)
		if reads := f.store.objectReads.Load() - before; reads != 1 && !fallback || reads != 2 && fallback {
			t.Fatal("GETs", reads, fallback)
		}
	}
	if m := f.server.ossWrites.snapshot(); m.ReadBytes[0] == 0 || m.ReadFailures[0] == 0 {
		t.Fatal(m)
	}
}

func TestWaveRawRetirementIntegration(t *testing.T) {
	f := newTEST037Fixture(t)
	data := []byte("keep sealed bytes")
	tk := f.ticket(t, f.editor, waveSign, "proof.zip", "application/octet-stream", "owned", data)
	f.put(t, tk, data)
	file := decodeTEST022Data[map[string]any](t, f.require(t, f.editor, "POST", waveComplete, tk.completion(), 201))
	worker := NewOSSDeletionWorker(f.server.cfg, f.db)
	for _, q := range []string{`update oss_upload_byte_bindings set created_at=now()-interval '9 days' where upload_object_key=$1`, `update oss_upload_intents set cleanup_after=now()-interval '1 day' where object_key=$1`} {
		if _, e := f.db.Exec(f.ctx, q, tk.ObjectKey); e != nil {
			t.Fatal(e)
		}
	}
	if e := worker.scheduleActiveRawRetirements(f.ctx); e != nil {
		t.Fatal(e)
	}
	var marked bool
	if err := f.db.QueryRow(f.ctx, `select exists(select from oss_raw_retirements where object_key=$1)`, tk.ObjectKey).Scan(&marked); err != nil || marked {
		t.Fatal("live grant", err)
	}
	if _, e := f.db.Exec(f.ctx, `update oss_upload_capabilities set first_issued_at=now()-interval '4 days',last_issued_at=now()-interval '4 days',max_expires_at=now()-interval '2 hours' where object_key=$1`, tk.ObjectKey); e != nil {
		t.Fatal(e)
	}
	if e := worker.scheduleActiveRawRetirements(f.ctx); e != nil {
		t.Fatal(e)
	}
	if _, e := f.db.Exec(f.ctx, `update users set signature=$1 where id=$2`, tk.ObjectKey, f.userIDs[f.editor]); e == nil {
		t.Fatal("retired literal rebound")
	}
	if _, e := f.db.Exec(f.ctx, `update oss_files set object_key=$1 where public_id=$2`, tk.ObjectKey, file["id"]); e == nil {
		t.Fatal("retired input rebound")
	}
	job, e := worker.claim(f.ctx)
	if e != nil || job.ObjectKey != tk.ObjectKey || job.RawUploadBindingID == nil {
		t.Fatal(e, job)
	}
	if e = worker.deleteObject(f.ctx, job); e != nil {
		t.Fatal(e)
	}
	if e = worker.complete(f.ctx, job); e != nil {
		t.Fatal(e)
	}
	f.store.mu.Lock()
	_, raw := f.store.objects[tk.ObjectKey]
	sealed := f.store.objects[file["objectKey"].(string)]
	f.store.mu.Unlock()
	if raw || !bytes.Equal(sealed.data, data) {
		t.Fatal("wrong object retired")
	}
	report, e := InspectOSSRawRetirements(f.ctx, f.db, []string{"missing99", file["id"].(string)})
	if e != nil || len(report.Files) != 2 || report.Files[0].Status != "UNKNOWN_FILE" || report.Files[1].Status != "LIVE_FILE_NOT_TERMINAL" {
		t.Fatal(e, report)
	}
}

func TestWaveOrphanAndUncertainMergeIntegration(t *testing.T) {
	f := newTEST037Fixture(t)
	raw := []byte("quarantine")
	tk := f.ticket(t, f.editor, waveSign, "orphan.zip", "application/octet-stream", "owned", raw)
	f.put(t, tk, raw)
	if more, e := f.server.retireExpiredUpload(f.ctx); e != nil || more {
		t.Fatal(e)
	}
	for _, sql := range []string{`update oss_upload_capabilities set first_issued_at=now()-interval '4 days',last_issued_at=now()-interval '4 days',max_expires_at=now()-interval '48 hours' where object_key=$1`, `update oss_upload_intents set cleanup_after=now()-interval '1 hour' where object_key=$1`} {
		if _, err := f.db.Exec(f.ctx, sql, tk.ObjectKey); err != nil {
			t.Fatal(err)
		}
	}
	if more, e := f.server.retireExpiredUpload(f.ctx); e != nil || !more {
		t.Fatal(e)
	}
	if more, e := f.server.retireExpiredUpload(f.ctx); e != nil || more {
		t.Fatal(e)
	}
	worker := NewOSSDeletionWorker(f.server.cfg, f.db)
	job, e := worker.claim(f.ctx)
	if e != nil || job.ObjectKey != tk.ObjectKey {
		t.Fatal(e, job)
	}
	if e = worker.deleteObject(f.ctx, job); e != nil {
		t.Fatal(e)
	}
	if e = worker.complete(f.ctx, job); e != nil {
		t.Fatal(e)
	}
	for _, valid := range []bool{true, false} {
		input := append(bytes.Clone(raw), byte(0))
		if valid {
			input[len(input)-1] = 1
		}
		ticket := f.ticket(t, f.editor, waveSign, "merge.zip", "application/octet-stream", "owned", input)
		f.put(t, ticket, input)
		if !valid {
			f.store.mu.Lock()
			obj := f.store.objects[ticket.ObjectKey]
			obj.data[0] ^= 1
			f.store.objects[ticket.ObjectKey] = obj
			f.store.mu.Unlock()
		}
		id := "upload-merge-" + randomCatalogPublicID()
		if _, e = f.db.Exec(f.ctx, `update oss_upload_intents set upload_id=$2 where object_key=$1`, ticket.ObjectKey, id); e != nil {
			t.Fatal(e)
		}
		if _, e = f.db.Exec(f.ctx, `insert into oss_multipart_sessions(owner_id,bucket,endpoint,region,use_cname,object_key,upload_id,original_name,content_type,size_bytes,sha256,category,source,status,expires_at,lease_expires_at,merge_uncertain)
    select owner_id,bucket,endpoint,region,use_cname,object_key,upload_id,original_name,content_type,size_bytes,sha256,category,source,'completing',now()-interval '2 hours',now()-interval '1 hour',true from oss_upload_intents where object_key=$1`, ticket.ObjectKey); e != nil {
			t.Fatal(e)
		}
		cleanup := NewOSSMultipartCleanupWorker(f.server.cfg, f.db)
		j, e := cleanup.claim(f.ctx)
		if e != nil || !j.Uncertain {
			t.Fatal(e, j)
		}
		if handled, e := cleanup.recoverMergedUpload(f.ctx, j); e != nil || !handled {
			t.Fatal(e)
		}
		var state string
		if e = f.db.QueryRow(f.ctx, `select state from oss_upload_intents where object_key=$1`, ticket.ObjectKey).Scan(&state); e != nil || valid != (state == "issued") || !valid && state != "quarantined" {
			t.Fatal(state, e)
		}
		if valid {
			body := ticket.completion()
			body["multipartUploadId"] = id
			f.require(t, f.editor, "POST", waveComplete, body, 201)
		}
	}
}

func TestWavePublicAndAdminIntegration(t *testing.T) {
	f := newTEST037Fixture(t)
	grantTEST044Permissions(t, f.ctx, f.db, f.userIDs[f.reviewer], "oss.read", "oss.write", "admin.config.read", "admin.config.write")
	grantTEST044Permissions(t, f.ctx, f.db, f.userIDs[f.editor], "user.avatar.update", "shop.use", "community.discussion.create", "community.no-review")
	big := auditOSS001PresignBody([]byte("size test"), "avatar")
	big["sizeBytes"] = maximumSynchronousRasterBytes + 1
	reject := f.require(t, f.editor, "POST", waveSign, big, 413)
	if !bytes.Contains(reject, []byte("OSS_RASTER_LIMIT")) {
		t.Fatal(string(reject))
	}
	for i, source := range []string{"avatar", "profile_background", "community_cover", "mod_gallery:test013-mod"} {
		raw := testTransparentPNG(t, 32+i)
		if i == 3 {
			raw = testTransparentPNG(t, 2)
		}
		tk := f.ticket(t, f.editor, waveSign, "test.png", "image/png", source, raw)
		f.put(t, tk, raw)
		if i == 3 {
			auditOSSInstallTransparentCoverConversion(t, f, tk)
		}
		file := decodeTEST022Data[map[string]any](t, f.require(t, f.editor, "POST", waveComplete, tk.completion(), 201))
		if file["scanStatus"] != "clean" {
			t.Fatal("untrusted", source)
		}
		id := file["id"].(string)
		inline := func(want int) {
			rr := httptest.NewRecorder()
			r := httptest.NewRequestWithContext(f.ctx, http.MethodGet, "/api/v1/oss/files/"+id+"/content", nil)
			r.SetPathValue("publicId", id)
			f.server.publicInlineOSSFile(rr, r)
			if rr.Code != want {
				t.Fatal(source, rr.Code, rr.Body.String())
			}
		}
		inline(404)
		switch i {
		case 0:
			f.require(t, f.editor, "PUT", "/api/v1/users/me/profile-settings", map[string]any{"avatarFileId": id}, 200)
		case 1:
			if _, e := f.db.Exec(f.ctx, `with item as (insert into shop_items(code,name,item_type,price_currency_id,price_amount,purchase_permission,use_permission)
             select 'wave-bg','Background','profile_background',id,10,'shop.use','shop.use' from currencies where code='diamond' returning id)
             insert into user_inventory(user_id,shop_item_id,quantity) select $1,id,1 from item`, f.userIDs[f.editor]); e != nil {
				t.Fatal(e)
			}
			const use = "/api/v1/users/me/shop/use"
			body := map[string]any{"itemCode": "wave-bg", "fileId": id}
			f.require(t, f.editor, "POST", use, body, 400)
			body["idempotencyKey"] = newExportID()
			for range 2 {
				receipt := decodeTEST022Data[struct {
					Remaining int
					Effect    struct{ FileID string }
				}](t, f.require(t, f.editor, "POST", use, body, 200))
				if receipt.Effect.FileID != id || receipt.Remaining != 0 {
					t.Fatal(receipt)
				}
			}
		case 2:
			snap := (test042Fixture{}).snapshot("discussion", "Cover test")
			snap.CoverFileID = id
			f.require(t, f.editor, "POST", "/api/v1/community/posts", communityPostMutationRequest{IdempotencyKey: newExportID(), communityPostSnapshot: snap}, 201)
			inline(302)
		}
		if i == 3 {
			if _, e := f.db.Exec(f.ctx, `insert into mod_gallery_images(mod_id,oss_file_id,created_by) select $1,id,uploader_id from oss_files where public_id=$2`, f.modID, id); e != nil {
				t.Fatal(e)
			}
			if _, e := f.db.Exec(f.ctx, `update mods set review_status='approved' where id=$1`, f.modID); e != nil {
				t.Fatal(e)
			}
			inline(302)
			if _, e := f.db.Exec(f.ctx, `update mods set review_status='pending' where id=$1`, f.modID); e != nil {
				t.Fatal(e)
			}
			inline(404)
		}
		if i == 0 {
			route := "/api/v1/admin/oss/files/presign"
			f.require(t, f.reviewer, "POST", route, map[string]any{"objectKey": tk.ObjectKey + "/sibling"}, 404)
			f.require(t, f.reviewer, "POST", route, map[string]any{"fileId": id}, 200)
			f.require(t, f.reviewer, "PATCH", "/api/v1/admin/oss/files/"+id+"/scan", map[string]any{"status": "rejected"}, 200)
			f.require(t, f.reviewer, "POST", route, map[string]any{"fileId": id}, 404)
		}
	}
	if _, e := f.db.Exec(f.ctx, "update oss_files set created_at=now()"); e != nil {
		t.Fatal(e)
	}
	seen := map[string]bool{}
	cursor := ""
	for i := 0; i < 2; i++ {
		page := decodeTEST022Data[struct {
			Items []struct {
				ID, SourceSHA256, StoredSHA256         string
				SourceHashVerified, StoredHashVerified bool
			}
			NextCursor string
		}](t, f.require(t, f.reviewer, "GET", "/api/v1/admin/oss/files?limit=2&cursor="+cursor, nil, 200))
		if len(page.Items) != 2 || i == 0 && page.NextCursor == "" {
			t.Fatal(page)
		}
		for _, v := range page.Items {
			if seen[v.ID] || !v.SourceHashVerified || !v.StoredHashVerified || len(v.StoredSHA256) != 64 || len(v.SourceSHA256) != 64 {
				t.Fatal(v)
			}
			seen[v.ID] = true
		}
		cursor = page.NextCursor
	}
	f.require(t, f.reviewer, "GET", "/api/v1/admin/infrastructure/oss-storage", nil, 200)
	if got := f.require(t, f.reviewer, "GET", "/api/v1/admin/oss/files?prefix=%25", nil, 200); !bytes.Contains(got, []byte(`"items":[]`)) {
		t.Fatal("prefix wildcard was not escaped")
	}
	if got := f.require(t, f.reviewer, "GET", "/api/v1/admin/oss/uploads", nil, 200); bytes.Contains(got, []byte("user_agent")) || bytes.Contains(got, []byte(`"ip"`)) {
		t.Fatal("client info leaked")
	}
	f.require(t, f.reviewer, "GET", "/api/v1/admin/oss/uploads?details=true", nil, 403)
	grantTEST044Permissions(t, f.ctx, f.db, f.userIDs[f.reviewer], "log.read")
	f.require(t, f.reviewer, "GET", "/api/v1/admin/oss/uploads?details=true", nil, 200)
	if got := f.require(t, f.reviewer, "GET", "/api/v1/admin/oss/downloads", nil, 200); !bytes.Contains(got, []byte("tickets_issued")) || !bytes.Contains(got, []byte(`"transfers":null`)) {
		t.Fatal("unknown transfers were not distinguished", string(got))
	}
}

func TestWaveBucketPrivacyEvidence(t *testing.T) {
	for _, tc := range []struct {
		acl   string
		head  int
		state string
	}{{"private", 403, "private"}, {"private", 404, "unknown"}, {"private", 200, "unsafe"}, {"public-read", 403, "unsafe"}} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/xml")
			if r.Method == http.MethodHead {
				if r.URL.RawQuery != "" || r.Header.Get("Authorization") != "" {
					t.Error("probe carried credentials")
				}
				w.WriteHeader(tc.head)
			} else if r.URL.Query().Has("acl") {
				_, _ = w.Write([]byte("<AccessControlPolicy><AccessControlList><Grant>" + tc.acl + "</Grant></AccessControlList></AccessControlPolicy>"))
			} else {
				_, _ = w.Write([]byte("<PublicAccessBlockConfiguration><BlockPublicAccess>true</BlockPublicAccess></PublicAccessBlockConfiguration>"))
			}
		}))
		cfg := ossConfigPayload{Enabled: true, Bucket: "test-bucket", Endpoint: server.URL, UseCName: true, Region: "cn-test", AccessKeyID: "test-key", AccessKeySecret: "test-secret"}
		observed := inspectBucketAccess(t.Context(), cfg, "test")
		server.Close()
		if observed["state"] != tc.state || observed["checkedAt"] == nil {
			t.Fatalf("privacy evidence %+v: %+v", tc, observed)
		}
	}
}
