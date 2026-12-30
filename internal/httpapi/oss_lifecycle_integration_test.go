package httpapi

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestOSSFirstSaveDeliveryOriginIntegration(t *testing.T) {
	f := newTEST037Fixture(t)
	uid := f.userIDs[f.editor]
	grantTEST044Permissions(t, f.ctx, f.db, uid, "oss.read", "oss.write")
	if _, err := f.db.Exec(f.ctx, "delete from system_settings where key='oss.aliyun'"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MCMODS_OSS_PRIVATE_ORIGINS", "")
	const route = "/api/v1/admin/config/oss"
	var visits, writes atomic.Int32
	var mode atomic.Int32
	storage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		visits.Add(1)
		if r.URL.Query().Has("lifecycle") {
			w.Header().Set("Content-Type", "application/xml")
			if r.Method == "PUT" {
				writes.Add(1)
				w.WriteHeader(200)
				return
			}
			if writes.Load() == 0 {
				w.WriteHeader(404)
				io.WriteString(w, "<Error><Code>NoSuchLifecycle</Code></Error>")
				return
			}
			io.WriteString(w, lifecycleDocument("<Rule><Filter><Prefix>mcmods/</Prefix></Filter><Status>Enabled</Status>"+s3AbortXML+"</Rule>"))
			return
		}
		if mode.Load() == 1 && r.URL.Query().Has("acl") {
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(403)
			io.WriteString(w, "<Error><Code>AccessDenied</Code><Message>private-provider-detail</Message></Error>")
			return
		}
		if !servePrivateBucketProbe(w, r) {
			t.Error("unexpected provider request")
			w.WriteHeader(400)
		}
	}))
	defer storage.Close()

	before, err := readOSSConfig(f.ctx, f.db, f.server.cfg.SettingsEncryptionKey)
	if err != nil || before.Enabled || before.PublicEndpoint != "" {
		t.Fatal("unexpected new installation defaults")
	}
	cfg := f.cfg
	cfg.Endpoint, cfg.PublicEndpoint = storage.URL, legacyOSSDisplayOrigin
	cfg.EditRevision = ossEditRevision(before)
	cfg.AccessKeyID, cfg.AccessKeySecret = newExportID(), newExportID()
	// Reproduce the deployed pre-provider failure on the old normalized input.
	if err := verifyOSSLifecycle(f.ctx, cfg); err != lifecycleViolation("unattested_delivery_origin") || visits.Load() != 0 {
		t.Fatal("failed to reproduce pre-provider delivery rejection")
	}
	check := func(raw []byte, fields ...string) {
		t.Helper()
		for _, s := range []string{cfg.AccessKeyID, cfg.AccessKeySecret, "private-provider-detail"} {
			if s != "" && bytes.Contains(raw, []byte(s)) {
				t.Fatal("response reflected sensitive data")
			}
		}
		for _, field := range fields {
			if !bytes.Contains(raw, []byte(field)) {
				t.Fatalf("missing response field %s", field)
			}
		}
	}
	custom := cfg
	custom.PublicEndpoint = "https://other.invalid"
	check(f.require(t, f.editor, "PUT", route, custom, 503), `"stage":"lifecycle"`, `"reason":"unattested_delivery_origin"`, `"unchanged":true`, "MCMODS_OSS_PRIVATE_ORIGINS")
	if visits.Load() != 0 {
		t.Fatal("unapproved origin reached provider")
	}
	check(f.require(t, f.editor, "PUT", route, cfg, 503), `"providerStatus":404`, `"reason":"missing"`, `"operation":"get_lifecycle"`)
	if writes.Load() != 0 {
		t.Fatal("implicit bucket write")
	}
	init := bucketLifecycleRequest{Provider: "aliyun", Endpoint: cfg.Endpoint, Region: cfg.Region, Bucket: cfg.Bucket, Prefix: cfg.Prefix,
		AccessKeyID: cfg.AccessKeyID, AccessKeySecret: cfg.AccessKeySecret, InitializeIfMissing: true}
	f.require(t, f.denied, "POST", route+"/lifecycle", init, 403)
	if writes.Load() != 0 {
		t.Fatal("unauthorized provider write")
	}
	check(f.require(t, f.editor, "POST", route+"/lifecycle", init, 200), `"initialized":true`, `"settingsChanged":false`)
	check(f.require(t, f.editor, "POST", route+"/lifecycle", init, 200), `"initialized":false`)
	if writes.Load() != 1 {
		t.Fatal("existing policy overwritten")
	}
	if current, e := readOSSConfig(f.ctx, f.db, f.server.cfg.SettingsEncryptionKey); e != nil || current.revision != before.revision {
		t.Fatal("initialization changed settings")
	}
	check(f.require(t, f.editor, "PUT", route, cfg, 200), `"publicEndpoint":"`+storage.URL+`"`, `"hasAccessKeySecret":true`)
	saved, err := readOSSConfig(f.ctx, f.db, f.server.cfg.SettingsEncryptionKey)
	if err != nil || !saved.Enabled || saved.PublicEndpoint != storage.URL || len(saved.DeliveryAliases) != 0 || saved.revision == before.revision {
		t.Fatal("first save did not persist verified origin")
	}
	check(f.require(t, f.editor, "GET", route, nil, 200), `"accessKeyId":"`+maskedOSSIdentity+`"`)
	next := saved
	next.EditRevision = ossEditRevision(saved)
	next.AccessKeyID, next.AccessKeySecret = maskedOSSIdentity, ""
	next.DownloadURLTTLMinutes = 14
	mode.Store(1)
	check(f.require(t, f.editor, "PUT", route, next, 503), `"reason":"access_denied"`, `"operation":"acl"`, `"providerCode":"AccessDenied"`, `"providerStatus":403`)
	if current, e := readOSSConfig(f.ctx, f.db, f.server.cfg.SettingsEncryptionKey); e != nil || current.revision != saved.revision {
		t.Fatal("rejected save changed stored revision")
	}
	mode.Store(0)
	check(f.require(t, f.editor, "PUT", route, next, 200), `"downloadUrlTtlMinutes":14`)
	if err := NewOSSMultipartCleanupWorker(f.server.cfg, f.db).ValidateBucketLifecycle(f.ctx); err != nil || writes.Load() != 1 {
		t.Fatal("read-only worker validation failed")
	}
}

func TestOSSFirstSaveOriginPolicy(t *testing.T) {
	t.Setenv("MCMODS_OSS_PRIVATE_ORIGINS", "")
	for _, origin := range []string{"", legacyOSSDisplayOrigin, strings.ToUpper(legacyOSSDisplayOrigin) + "/"} {
		cfg := f02Storage()
		cfg.PublicEndpoint = origin
		cfg.Region = "oss-cn-test"
		if err := prepareOSSSettings(&cfg, defaultOSSConfig(), "production"); err != nil || cfg.Region != "cn-test" || cfg.PublicEndpoint != cfg.Endpoint || checkPrivateDelivery(cfg) != nil {
			t.Fatal("unattested default was used")
		}
	}
	current := f02Storage()
	bucketOrigin := current
	bucketOrigin.PublicEndpoint = "https://test-bucket.oss-cn-test.aliyuncs.com"
	if checkPrivateDelivery(bucketOrigin) != nil {
		t.Fatal("rejected the verified bucket origin")
	}
	bucketOrigin.PublicEndpoint = "https://wrong-bucket.oss-cn-test.aliyuncs.com"
	if checkPrivateDelivery(bucketOrigin) == nil {
		t.Fatal("trusted an unrelated bucket")
	}
	region, endpoint := nativeOSSAddress("oss-cn-test", "test-bucket.oss-cn-test-internal.aliyuncs.com", current.Bucket)
	if region != "cn-test" || endpoint != "https://oss-cn-test-internal.aliyuncs.com" {
		t.Fatal("virtual host would duplicate the bucket")
	}
	other := current
	other.Endpoint = "wrong.oss-cn-test.aliyuncs.com"
	if prepareOSSSettings(&other, defaultOSSConfig(), "production") == nil {
		t.Fatal("accepted another bucket host")
	}
	current.PublicEndpoint = legacyOSSDisplayOrigin
	next := current
	if err := prepareOSSSettings(&next, current, "production"); err != nil || checkPrivateDelivery(next) == nil {
		t.Fatal("an existing separate origin bypassed attestation")
	}
	t.Setenv("MCMODS_OSS_PRIVATE_ORIGINS", legacyOSSDisplayOrigin)
	if err := prepareOSSSettings(&next, defaultOSSConfig(), "production"); err != nil || next.PublicEndpoint != legacyOSSDisplayOrigin || checkPrivateDelivery(next) != nil {
		t.Fatal("attested origin lost")
	}
}
