package httpapi

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	aliyunoss "github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss"
	"github.com/jackc/pgx/v5"
)

func f02Storage() ossConfigPayload {
	return ossConfigPayload{Enabled: true, Endpoint: "https://oss-cn-test.aliyuncs.com", Region: "cn-test", Bucket: "test-bucket", Prefix: "tenant/prod", AccessKeyID: "fixture", AccessKeySecret: "fixture"}
}
func TestF02Layout(t *testing.T) {
	c := f02Storage()
	if normalizeOSSEndpoint("HTTPS://OSS-CN-TEST.ALIYUNCS.COM/") != c.Endpoint {
		t.Fatal("endpoint alias")
	}
	for _, root := range []string{"bad/../prefix", "bad\\root", "env/_mcmods_sealed_v1", "prod/v2", "%2f", strings.Repeat("a", 257)} {
		if validOSSRoot(root) {
			t.Fatal(root)
		}
	}
	other := c
	other.Bucket = "another-bucket"
	if ossRoleRoot(c, "raw") == ossRoleRoot(other, "raw") {
		t.Fatal("location collision")
	}
	for _, category := range []string{ossUserCategory(45, "avatar"), ossUserCategory(2, "log_share"), ossProjectReleaseCategory("mod", "proj"), ossBlueprintTextCategory("draft", "cover"), ossBlueprintReleaseCategory("draft", "original"), ossModImportCategory("proj", "irr", "catalog"), "moderation/report-evidence/4"} {
		key := buildOSSObjectKeyForFile(ossRoleRoot(c, "raw"), category, "../test.PNG")
		sealed := ossSealedKey(c, key, newExportID())
		if !validOSSTicketKey(c, key) || validOSSTicketKey(c, sealed) || !isOSSSealedObjectKey(sealed) || !strings.HasPrefix(sealed, ossRoleRoot(c, "private")+"/") || strings.HasPrefix(sealed, ossRoleRoot(c, "raw")) {
			t.Fatal(category)
		}
		if ossCategoryFromObjectKey(ossBusinessKey(c, key), c.Prefix) != category || !strings.HasSuffix(key, ".png") {
			t.Fatal(key)
		}
		if strings.HasPrefix(category, "moderation") != strings.Contains(sealed, "/private/evidence/") {
			t.Fatal("evidence isolation")
		}
		if ossBusinessKey(c, other.Prefix+"/user/42") != other.Prefix+"/user/42" {
			t.Fatal("legacy reader")
		}
	}
	for _, cat := range []string{"site/logo", "stickers/derived/p/s", "project/download/automated/id", ossSharedSkinTextureCategory(), modExportMediaObjectCategory("proj", "rev", "assets/a.png")} {
		root := ossRoleRoot(c, ossPrivate)
		one := buildOSSObjectKeyForFile(root, cat, "a.png")
		two := buildOSSObjectKeyForFile(root, cat, "a.png")
		if one == two || !validOSSKey(one) || !strings.HasPrefix(one, root+"/") {
			t.Fatal(cat)
		}
	}
	for _, bad := range []string{"../key", "/key", "key//key", "key%2f", "k?x", "a\\x", "k\n", "k#x", strings.Repeat("x", 1024)} {
		if validOSSKey(bad) {
			t.Fatal(bad)
		}
	}
	if !validOSSKey(strings.Repeat("x", 1023)) || validOSSTicketKey(c, strings.Repeat("x", 1023)) {
		t.Fatal("derived byte budget")
	}
	if !isExpiringUpload("user", "project/authors/id/icons/avatar/original", "creator_avatar:author:id") || isExpiringUpload("user", "user/4/files/avatar", "avatar") {
		t.Fatal("candidate ownership")
	}
}

func TestF02Policy(t *testing.T) {
	for _, tc := range []struct{ acl, version, expiration, want string }{
		{"private", "", "", ""}, {"public-read", "", "", "unsafe_storage"}, {"private", "Enabled", "", "unsafe_storage"}, {"private", "Suspended", "", "unsafe_storage"}, {"private", "", "<Expiration><Days>5</Days></Expiration>", "unsafe_storage"},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/xml")
			q := r.URL.Query()
			switch {
			case r.Method == "HEAD":
				w.WriteHeader(403)
			case q.Has("acl"):
				fmt.Fprintf(w, "<AccessControlPolicy><AccessControlList><Grant>%s</Grant></AccessControlList></AccessControlPolicy>", tc.acl)
			case q.Has("publicAccessBlock"):
				fmt.Fprint(w, "<PublicAccessBlockConfiguration><BlockPublicAccess>true</BlockPublicAccess></PublicAccessBlockConfiguration>")
			case q.Has("versioning"):
				fmt.Fprintf(w, "<VersioningConfiguration><Status>%s</Status></VersioningConfiguration>", tc.version)
			case q.Has("lifecycle"):
				fmt.Fprintf(w, "<LifecycleConfiguration><Rule><Status>Enabled</Status><AbortMultipartUpload><Days>7</Days></AbortMultipartUpload>%s</Rule></LifecycleConfiguration>", tc.expiration)
			default:
				t.Errorf("unhandled probe %s", r.Method)
				w.WriteHeader(500)
			}
		}))
		c := f02Storage()
		c.Endpoint, c.PublicEndpoint, c.UseCName = server.URL, server.URL, true
		e := verifyOSSLifecycle(t.Context(), c)
		server.Close()
		if (e != nil && storagePolicyError(e) != tc.want) || (e == nil && tc.want != "") {
			t.Errorf("%+v got %v", tc, e)
		}
	}
	enabled := "Enabled"
	good := aliyunoss.LifecycleRule{Status: &enabled, AbortMultipartUpload: &aliyunoss.LifecycleRuleAbortMultipartUpload{Days: aliyunoss.Ptr(int32(3))}}
	bad := aliyunoss.LifecycleRule{Status: &enabled, Prefix: aliyunoss.Ptr("tenant/prod/v2"), Expiration: &aliyunoss.LifecycleRuleExpiration{}}
	for _, rs := range [][]aliyunoss.LifecycleRule{{good, bad}, {bad, good}} {
		if checkMultipartRules(rs, "tenant/prod") == nil {
			t.Fatal("destructive overlap")
		}
	}
	c := f02Storage()
	c.Endpoint = "https://removed.invalid"
	c.PublicEndpoint = "https://cdn.invalid"
	t.Setenv("MCMODS_OSS_API_HOSTS", "")
	if _, e := configuredOSSClient(c, false); OSSFailureState(e) != "origin_policy_error" {
		t.Fatal(e)
	}
	if checkPrivateDelivery(c) == nil {
		t.Fatal("unattested origin")
	}
}
func TestF02NoInlineOrStaleURL(t *testing.T) {
	cfg := f02Storage()
	s := &Server{}
	for _, suffix := range []string{".svg", ".pdf", ".png", ".zip"} {
		a, err := s.ossReceiptAccess(t.Context(), cfg, "tenant/prod/a"+suffix, "clean", "owned")
		if err != nil {
			t.Fatal(err)
		}
		link, e := url.Parse(a.URL)
		if e != nil {
			t.Fatal(e)
		}
		q := link.Query()
		if q.Get("response-content-disposition") != "attachment" || q.Get("response-content-type") != "application/octet-stream" || q.Get("response-cache-control") != "private, no-store" {
			t.Fatal("missing response overrides")
		}
	}
	for _, row := range [][2]string{{"pending", "avatar"}, {"rejected", "owned"}, {"clean", "report_evidence"}} {
		a, e := s.ossReceiptAccess(t.Context(), cfg, "private/file", row[0], row[1])
		if e != nil || a.URL != "" {
			t.Fatal(row)
		}
	}
	for _, u := range []string{"https://old.example/user/12/file", "https://bucket.oss-cn-test.aliyuncs.com/k", "https://old.invalid/x?x-oss-signature=s", "https://cdn.invalid/r/_mcmods_sealed_v1/k", "https://old.invalid/r/v2/location/k"} {
		if externalImageURL(cfg, u) {
			t.Fatal("historical reference escaped")
		}
	}
	if !externalImageURL(cfg, "https://images.example.org/avatar.png") {
		t.Fatal("external image")
	}
	cfg.failure = errors.New("configuration read failed")
	got, e := s.resolveStoredOSSImageURLsWithConfig(t.Context(), cfg, []string{"https://old.invalid/x"})
	if e != nil || got[0] != "" {
		t.Fatal("fail closed")
	}
	for _, code := range []string{"BadErrorResponse", "NoSuchBucket", "NoSuchKey"} {
		if isOSSRawObjectAbsent(&aliyunoss.ServiceError{Code: code, StatusCode: 404}) != (code == "NoSuchKey") {
			t.Fatal(code)
		}
	}
}

func TestF02DecodeAndArchiveBounds(t *testing.T) {
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 8, 8)), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := validateRasterImageBytes(buf.Bytes(), "image/jpeg"); err != nil {
		t.Fatal(err)
	}
	for _, suffix := range [][]byte{{0}, {1, 255, 217}, make([]byte, 4097)} {
		if _, e := validateRasterImageBytes(append(bytes.Clone(buf.Bytes()), suffix...), "image/jpeg"); e == nil {
			t.Fatal("trailing JPEG")
		}
	}
	if _, e := validateRasterImageBytes([]byte("<svg></svg>"), "image/png"); e == nil {
		t.Fatal("forged PNG")
	}
	if _, e := reserveRaster(t.Context(), 9000, 1, 0); e == nil {
		t.Fatal("axis cap")
	}
	if _, e := reserveRaster(t.Context(), 4096, 4096, 0); e == nil {
		t.Fatal("surface cap")
	}
	release, e := reserveMedia(t.Context(), mediaBytes)
	if e != nil {
		t.Fatal(e)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, e = reserveMedia(ctx, 1)
	release()
	if !errors.Is(e, context.Canceled) {
		t.Fatal(e)
	}
	buf.Reset()
	zw := zip.NewWriter(&buf)
	for _, name := range []string{"one.txt", "two.txt"} {
		f, e := zw.Create(name)
		if e != nil {
			t.Fatal(e)
		}
		fmt.Fprint(f, "hello")
	}
	if e = zw.Close(); e != nil {
		t.Fatal(e)
	}
	raw := buf.Bytes()
	if _, e = boundedZIP(t.Context(), bytes.NewReader(raw), int64(len(raw)), 2); e != nil {
		t.Fatal(e)
	}
	for _, offset := range []int{8, 10} {
		binary.LittleEndian.PutUint16(raw[len(raw)-22+offset:], 1)
	}
	if _, e = boundedZIP(t.Context(), bytes.NewReader(raw), int64(len(raw)), 1); e == nil {
		t.Fatal("forged count")
	}
	if boundedExportJSON([]byte(strings.Repeat("[", 25)+strings.Repeat("]", 25))) || boundedExportJSON([]byte("["+strings.Repeat("0,", 250001)+"0]"+strings.Repeat(" ", 1<<20+1))) {
		t.Fatal("unbounded projection")
	}
	if parseEmbeddedIconOreDictionary(strings.Repeat("x,", 300)) != nil {
		t.Fatal("dictionary cap")
	}
	if _, e := projectExportWavefront("p.obj", []byte("v "+strings.Repeat("0 ", 40000)), exportAssetOBJ); e == nil {
		t.Fatal("oversized line")
	}
}

func TestF02ReplicaAndOwnershipIntegration(t *testing.T) {
	f := newTEST037Fixture(t)
	raw := testTransparentPNG(t, 19)
	ticket := f.ticket(t, f.editor, waveSign, "owner.png", "image/png", "avatar", raw)
	if !strings.Contains(ticket.ObjectKey, "/raw/user/") {
		t.Fatal("raw layout")
	}
	f.put(t, ticket, raw)
	replies := f.concurrent(t, f.editor, waveComplete, []map[string]any{ticket.completion(), ticket.completion(), ticket.completion()})
	created := 0
	for _, r := range replies {
		switch r.status {
		case 201:
			created++
		case 200, 409:
		default:
			t.Fatalf("unexpected completion %d %s", r.status, r.raw)
		}
	}
	var id, count int64
	var public, key, digest string
	if e := f.db.QueryRow(f.ctx, `select f.id,f.public_id,f.object_key,f.raster_digest,(select count(*) from oss_upload_byte_bindings where upload_object_key=$1) from oss_files f join oss_upload_byte_bindings b on b.file_id=f.id where b.status='committed' and b.upload_object_key=$1`, ticket.ObjectKey).Scan(&id, &public, &key, &digest, &count); e != nil || count != 1 || created != 1 || digest != sha256Hex(raw) {
		t.Fatal(e, count, created)
	}
	if !strings.Contains(key, "/private/source/") {
		t.Fatal("wrong sealed location")
	}
	owner := f.userIDs[f.editor]
	grantTEST044Permissions(t, f.ctx, f.db, owner, "oss.write")
	f.require(t, f.editor, http.MethodPatch, "/api/v1/admin/oss/files/"+public+"/scan", map[string]any{"status": "clean", "expectedStoredSha256": strings.Repeat("0", 64)}, 409)
	usage, e := loadUserOSSFileQuotaUsage(f.ctx, f.db, owner)
	if e != nil || usage.DailySourceUsed != int64(len(raw)) {
		t.Fatal(e, usage)
	}
	if _, e = f.db.Exec(f.ctx, `update users set avatar_file_id=$1 where id=$2`, id, owner); e != nil {
		t.Fatal(e)
	}
	f.require(t, f.editor, "DELETE", "/api/v1/users/me/files", map[string]any{"objectKey": key}, 409)
	if _, e = f.db.Exec(f.ctx, `update users set avatar_file_id=null where id=$1`, owner); e != nil {
		t.Fatal(e)
	}
	if _, e = f.db.Exec(f.ctx, `update oss_files set raster_digest='' where id=$1`, id); e != nil {
		t.Fatal(e)
	}
	if _, e = resolveTrustedRasterOSSFilePublicID(f.ctx, f.db, public, ossRasterBindingScope{UploaderID: owner}); !errors.Is(e, pgx.ErrNoRows) {
		t.Fatal("unverified raster bound", e)
	}
	if e = pgx.BeginFunc(f.ctx, f.db, func(tx pgx.Tx) error { return f.server.tombstoneOSSFileTx(f.ctx, tx, id, "f02-test") }); e != nil {
		t.Fatal(e)
	}
	usage, e = loadUserOSSFileQuotaUsage(f.ctx, f.db, owner)
	if e != nil || usage.DailySourceUsed != int64(len(raw)) || usage.TotalStoredUsed != 0 {
		t.Fatal(e, usage)
	}
	worker := NewOSSDeletionWorker(f.server.cfg, f.db)
	job, e := worker.claim(f.ctx, false)
	if e != nil || job.ObjectKey != key {
		t.Fatal("ordinary class", e)
	}
	if _, e = f.db.Exec(f.ctx, `update oss_object_deletion_outbox set locked_at=now()-interval '2 days' where id=$1`, job.ID); e != nil {
		t.Fatal(e)
	}
	if e = worker.complete(f.ctx, job); !errors.Is(e, errOSSDeletionLeaseLost) {
		t.Fatal("expired owner completed", e)
	}
	if _, e = worker.recordFailure(f.ctx, job, context.DeadlineExceeded); !errors.Is(e, errOSSDeletionLeaseLost) {
		t.Fatal("expired owner failed", e)
	}
	other, e := worker.claim(f.ctx, false)
	if e != nil || other.ID != job.ID || other.LockToken == job.LockToken {
		t.Fatal(e)
	}
	if e = worker.complete(f.ctx, job); !errors.Is(e, errOSSDeletionLeaseLost) {
		t.Fatal("old token", e)
	}
	multi := f.ticket(t, f.editor, waveSign, "parts.zip", "application/zip", "owned", make([]byte, 17<<20))
	parts := multi.completion()
	parts["multipartUploadId"] = multi.Multipart.UploadID
	f.require(t, f.editor, "POST", waveComplete, parts, 502)
	var uncertain bool
	if e = f.db.QueryRow(f.ctx, `select merge_uncertain from oss_multipart_sessions where object_key=$1`, multi.ObjectKey).Scan(&uncertain); e != nil || uncertain {
		t.Fatal("pre-dispatch uncertainty", e)
	}
	abort := multi.completion()
	abort["multipartUploadId"] = multi.Multipart.UploadID
	abort["multipartAction"] = "abort"
	f.require(t, f.editor, "POST", waveComplete, abort, 200)
	if e = f.server.drainSkinInvalidations(f.ctx); e != nil {
		t.Fatal(e)
	}
}

func TestF02PhysicalAdmissionAndInventoryIntegration(t *testing.T) {
	f := newTEST037Fixture(t)
	loc := storageLocation(f.cfg.Bucket, f.cfg.Endpoint)
	if _, e := f.db.Exec(f.ctx, `insert into oss_storage_capacity(loc,used_bytes,limit_bytes) values($1,0,10)`, loc); e != nil {
		t.Fatal(e)
	}
	replies := make(chan error, 2)
	for i := range 2 {
		go func() {
			_, e := scheduleOSSUploadExpiry(f.ctx, f.db, f.cfg, ossRoleRoot(f.cfg, "exports")+fmt.Sprintf("/item-%d.zip", i), "generated-candidate", nil, 8)
			replies <- e
		}()
	}
	rejected := 0
	for range 2 {
		if e := <-replies; e != nil {
			if !writePhysicalCapacityError(httptest.NewRecorder(), e) {
				t.Fatal(e)
			}
			rejected++
		}
	}
	if rejected != 1 {
		t.Fatal("expected one rejected writer", rejected)
	}
	var key string
	if err := f.db.QueryRow(f.ctx, `select k from oss_object_inventory where loc=$1 and n=8`, loc).Scan(&key); err != nil {
		t.Fatal(err)
	}
	f.store.mu.Lock()
	f.store.objects[key] = test036Object{data: []byte("short")}
	f.store.objects[ossRoot(f.cfg.Prefix)+"/untracked"] = test036Object{data: []byte("test")}
	f.store.mu.Unlock()
	if err := f.server.reconcileOSSInventory(f.ctx); err != nil {
		t.Fatal(err)
	}
	var ok bool
	if err := f.db.QueryRow(f.ctx, `select provider_bytes=9 and untracked_bytes=4 and size_conflicts=1 and completed_at is not null and used_bytes=8 from oss_inventory_scan join oss_storage_capacity using(loc) where loc=$1`, loc).Scan(&ok); err != nil || !ok {
		t.Fatal("inventory must be observational", err)
	}
	if _, err := f.db.Exec(f.ctx, `update oss_object_deletion_outbox set status='completed',outcome='removed',deleted_at=clock_timestamp() where object_key=$1`, key); err != nil {
		t.Fatal(err)
	}
	if err := f.db.QueryRow(f.ctx, `select used_bytes=0 from oss_storage_capacity where loc=$1`, loc).Scan(&ok); err != nil || !ok {
		t.Fatal("capacity was not released", err)
	}
}

func TestF02TextureRepairAndRevocationIntegration(t *testing.T) {
	f := newTEST039Fixture(t)
	raw := test039PNG(t, 64, 64, 7)
	file := f.upload(t, f.editor, "repair.png", raw)
	if _, err := resolveTrustedRasterOSSFilePublicID(f.ctx, f.db, file, ossRasterBindingScope{UploaderID: f.userIDs[f.editor]}); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatal("private texture used as public image", err)
	}
	asset := f.asset(t, f.editor, file, "test repair", "private")
	if asset.CanUse {
		t.Fatal("pending asset usable")
	}
	f.review(t, asset.PublicID, "approved")
	profile := f.profile(t, f.editor, "F02Repair", "private")
	f.require(t, f.editor, http.MethodPut, "/api/v1/users/me/player-profiles/"+profile.PublicID+"/textures", map[string]any{"skinPublicId": asset.PublicID}, 200)
	var key string
	if err := f.db.QueryRow(f.ctx, `select object_key from skin_texture_blobs where hash=$1`, asset.TextureHash).Scan(&key); err != nil {
		t.Fatal(err)
	}
	f.store.mu.Lock()
	obj := f.store.objects[key]
	original := bytes.Clone(obj.data)
	for _, bad := range [][]byte{original[:len(original)-1], append(bytes.Clone(original), 0), make([]byte, len(original))} {
		obj.data = bad
		f.store.objects[key] = obj
		f.store.mu.Unlock()
		f.require(t, f.editor, http.MethodGet, asset.TextureURL, nil, 502)
		f.store.mu.Lock()
	}
	delete(f.store.objects, key)
	f.store.mu.Unlock()
	other := f.upload(t, f.otherEditor, "repair.png", raw)
	repaired := f.asset(t, f.otherEditor, other, "other repair", "private")
	if repaired.TextureHash != asset.TextureHash {
		t.Fatal("changed hash")
	}
	assertTEST039TextureBytes(t, f.require(t, f.editor, http.MethodGet, asset.TextureURL, nil, 200), asset.TextureHash)
	var ok bool
	if err := f.db.QueryRow(f.ctx, `select object_key<>$1 from skin_texture_blobs where hash=$2`, key, asset.TextureHash).Scan(&ok); err != nil || !ok {
		t.Fatal("no fresh copy", err)
	}
	if _, err := f.db.Exec(f.ctx, `update skin_assets set review_status='rejected' where public_id=$1`, asset.PublicID); err != nil {
		t.Fatal(err)
	}
	if err := f.server.drainSkinInvalidations(f.ctx); err != nil {
		t.Fatal(err)
	}
	if err := f.db.QueryRow(f.ctx, `select not exists(select from player_profile_textures t join skin_assets a on t.asset_id=a.id where a.public_id=$1)`, asset.PublicID).Scan(&ok); err != nil || !ok {
		t.Fatal("revoked asset remained equipped", err)
	}
}

func TestF02DeletionVersionFence(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "DELETE" {
			t.Error("marker treated as object absence")
		}
		w.Header().Set("x-oss-version-id", "second-version")
		w.Header().Set("x-oss-delete-marker", "true")
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	c := f02Storage()
	c.Endpoint = server.URL
	if e := deleteVerifiedOSSObject(t.Context(), newOSSClient(c, c.Endpoint, true), c.Bucket, "a/file.png"); !errors.Is(e, lifecycleViolation("versioned")) {
		t.Fatal(e)
	}
}
func TestF02MultipartDeadlineIntegration(t *testing.T) {
	f := newTEST037Fixture(t)
	tk := f.ticket(t, f.editor, waveSign, "late.zip", "application/zip", "owned", make([]byte, 17<<20))
	var id int64
	if err := f.db.QueryRow(f.ctx, `update oss_multipart_sessions set status='completing',locked_by='old',lease_expires_at=clock_timestamp()+interval '300 milliseconds' where object_key=$1 returning id`, tk.ObjectKey).Scan(&id); err != nil {
		t.Fatal(err)
	}
	hold, err := f.db.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer hold.Rollback(f.ctx)
	if _, err = hold.Exec(f.ctx, `select id from oss_multipart_sessions where id=$1 for update`, id); err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() {
		result <- f.server.finishOSSMultipartSettlement(f.ctx, ossMultipartSettlement{ID: id, Token: "old"}, "complete", nil)
	}()
	if _, err = hold.Exec(f.ctx, `select pg_sleep(0.4)`); err != nil {
		t.Fatal(err)
	}
	if err = hold.Commit(f.ctx); err != nil {
		t.Fatal(err)
	}
	if err = <-result; !errors.Is(err, errOSSMultipartSessionLeaseLost) {
		t.Fatal("waiter settled after deadline", err)
	}
}

func TestF02CategoryAndCapacityErrors(t *testing.T) {
	if !articleRaster("mod_text:demo:guide", "image/png") || !articleRaster("community_post", "image/webp") || articleRaster("report_evidence", "image/png") || articleRaster("comment", "image/svg+xml") {
		t.Fatal("article purpose or MIME")
	}
	for _, tc := range []struct {
		e    error
		want int
	}{{pgx.ErrNoRows, 404}, {context.DeadlineExceeded, 503}, {errors.New("private provider detail"), 503}} {
		r := httptest.NewRecorder()
		writeUploadCategoryError(r, galleryLookupFailure(tc.e))
		if r.Code != tc.want || strings.Contains(r.Body.String(), "private provider detail") {
			t.Fatal("incorrect gallery resolution", r.Code)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := reserveMedia(ctx, mediaBytes); err == nil {
		t.Fatal("cancelled media admission")
	}
	if _, err := reserveMedia(t.Context(), mediaBytes+1); err == nil {
		t.Fatal("oversize admission")
	}
}
func TestF02ExportTextConflictIntegration(t *testing.T) {
	f := newTEST037Fixture(t)
	tx, err := f.db.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(f.ctx)
	if _, err = tx.Exec(f.ctx, `create temporary table catalog_import_text_assets(revision_id text,asset_path text,asset_kind text,content_type text,sha256 text,byte_length bigint,text_content text,json_content jsonb,primary key(revision_id,asset_path)) on commit drop`); err != nil {
		t.Fatal(err)
	}
	row := exportTextAssetWrite{RevisionID: "revision", AssetPath: "sample.json", AssetKind: "json", ContentType: "application/json", Content: `{"b":2,"a":1}`, JSON: true}
	put := func() error { return persistExportTextAssets(f.ctx, tx, []exportTextAssetWrite{row}) }
	if err = put(); err != nil {
		t.Fatal(err)
	}
	row.Content = `{ "a": 1, "b": 2 }`
	if err = put(); err != nil {
		t.Fatal("canonical retry failed", err)
	}
	row.Content = `{"a":3,"b":2}`
	if err = put(); err == nil || !strings.Contains(err.Error(), "conflicting") {
		t.Fatal("different retry was accepted", err)
	}
}
func TestF02StorageDrainAndPendingScanIntegration(t *testing.T) {
	f := newTEST037Fixture(t)
	user := f.userIDs[f.editor]
	grantTEST044Permissions(t, f.ctx, f.db, user, "oss.write", "oss.read")
	var id string
	if err := f.db.QueryRow(f.ctx, `insert into oss_files(bucket,endpoint,api_endpoint,region,object_key,category,source,original_name,content_type,size_bytes,sha256,uploader_id,status,scan_status)
 values($1,$2,$2,$3,$4,'catalog','mod_metadata_import','pending.png','image/png',4,$5,$6,'pending','pending') returning public_id`, f.cfg.Bucket, f.cfg.Endpoint, f.cfg.Region, ossRoleRoot(f.cfg, ossPrivate)+"/pending.png", sha256Hex([]byte("test")), user).Scan(&id); err != nil {
		t.Fatal(err)
	}
	f.require(t, f.editor, http.MethodPatch, "/api/v1/admin/oss/files/"+id+"/scan", map[string]string{"status": "clean"}, 409)
	current, err := readOSSConfig(f.ctx, f.db, f.server.cfg.SettingsEncryptionKey)
	if err != nil {
		t.Fatal(err)
	}
	next := current
	next.Prefix = "f02-alternate"
	next.EditRevision = ossEditRevision(current)
	f.require(t, f.editor, http.MethodPut, "/api/v1/admin/config/oss", next, 409)
	after, err := readOSSConfig(f.ctx, f.db, f.server.cfg.SettingsEncryptionKey)
	if err != nil || after.revision != current.revision {
		t.Fatal("settings changed under a pending writer", err)
	}
}
