package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"mcmods-cn-backend/internal/config"
	"mcmods-cn-backend/internal/security"
)

func TestOCT02OSSConfigReadFailureCannotEraseSavedCredentialsIntegration(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	pool := newOCT02IsolatedDatabase(t, ctx)
	var actor int64
	if err := pool.QueryRow(ctx, `insert into users(username,email,password_hash) values('oss-config-reader','oss-config-reader@example.invalid','unused') returning id`).Scan(&actor); err != nil {
		t.Fatal(err)
	}
	grantTEST044Permissions(t, ctx, pool, actor, "oss.write")
	claims := security.Claims{Subject: actor, SessionID: newExportID(), ExpiresAt: time.Now().Add(time.Hour).Unix()}
	if err := pool.QueryRow(ctx, `select public_id,auth_version from users where id=$1`, actor).Scan(&claims.PublicSubject, &claims.AuthVersion); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `insert into auth_sessions(session_hash,user_id,auth_version,expires_at) values($1,$2,$3,now()+interval '1 hour')`, security.SessionFingerprint(claims.SessionID), actor, claims.AuthVersion); err != nil {
		t.Fatal(err)
	}
	server := &Server{db: pool, cfg: config.Config{SettingsEncryptionKey: "synthetic-good-settings-key-32-characters"}}
	stored := ossConfigPayload{Enabled: true, Region: "cn-test", Endpoint: "https://oss.example.invalid", Bucket: "synthetic", AccessKeyID: "synthetic-access-id", AccessKeySecret: "synthetic-saved-secret", SecurityToken: "synthetic-saved-token"}
	raw, err := server.sealSystemSetting(stored)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `insert into system_settings(key,value) values('oss.aliyun',$1::jsonb) on conflict(key) do update set value=excluded.value`, raw); err != nil {
		t.Fatal(err)
	}
	var before []byte
	if err = pool.QueryRow(ctx, `select value from system_settings where key='oss.aliyun'`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	current, err := readOSSConfig(ctx, pool, server.cfg.SettingsEncryptionKey)
	if err != nil {
		t.Fatal(err)
	}
	server.cfg.SettingsEncryptionKey = "synthetic-wrong-settings-key-32-characters"
	response := httptest.NewRecorder()
	server.getOSSConfig(response, httptest.NewRequest(http.MethodGet, "/api/v1/admin/oss/config", nil).WithContext(ctx))
	if response.Code != http.StatusServiceUnavailable {
		t.Errorf("unreadable stored configuration GET status=%d want503", response.Code)
	}
	payload, _ := json.Marshal(ossConfigPayload{EditRevision: ossEditRevision(current), Enabled: false, Region: stored.Region, Endpoint: stored.Endpoint, Bucket: stored.Bucket, AccessKeyID: stored.AccessKeyID})
	request := httptest.NewRequest(http.MethodPut, "/api/v1/admin/oss/config", bytes.NewReader(payload)).WithContext(context.WithValue(ctx, claimsContextKey, claims))
	response = httptest.NewRecorder()
	server.updateOSSConfig(response, request)
	if response.Code != http.StatusServiceUnavailable {
		t.Errorf("unreadable config PUT status=%d want503", response.Code)
	}
	if strings.Contains(response.Body.String(), "synthetic-") || strings.Contains(response.Body.String(), "cipher") {
		t.Error("secret or encryption internals disclosed")
	}
	var after []byte
	if err = pool.QueryRow(ctx, `select value from system_settings where key='oss.aliyun'`).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("failed configuration read overwrote saved credentials")
	}
	server.cfg.SettingsEncryptionKey = "synthetic-good-settings-key-32-characters"
	request = httptest.NewRequest(http.MethodPut, "/api/v1/admin/oss/config", bytes.NewReader(payload)).WithContext(context.WithValue(ctx, claimsContextKey, claims))
	response = httptest.NewRecorder()
	server.updateOSSConfig(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("recovered config PUT status=%d", response.Code)
	}
	if err = pool.QueryRow(ctx, `select value from system_settings where key='oss.aliyun'`).Scan(&after); err != nil {
		t.Fatal(err)
	}
	var retained ossConfigPayload
	if err = server.openSystemSetting(after, &retained); err != nil || retained.Enabled || retained.AccessKeySecret != stored.AccessKeySecret || retained.SecurityToken != stored.SecurityToken {
		t.Fatalf("recovered save lost retained credentials or enabled state; error=%v", err)
	}
}

func TestOSSHealthClassificationsAndCapabilityGuardIntegration(t *testing.T) {
	f := newTEST037Fixture(t)
	cfg := f.server.cfg
	cfg.OSSGate = new(config.OSSAvailability)
	w := NewOSSMultipartCleanupWorker(cfg, f.db)
	check := func(ctx context.Context, want string, fail bool) {
		t.Helper()
		err := w.ValidateBucketLifecycle(ctx)
		h := cfg.OSSGate.Health()
		if (err != nil) != fail || h.State != want || h.Blocked() != fail || fail && OSSFailureState(err) != want {
			t.Fatalf("%s health=%v err=%v", want, h, err)
		}
	}
	check(f.ctx, "ready", false)
	canceled, cancel := context.WithCancel(f.ctx)
	cancel()
	check(canceled, "read_error", true)
	put := func(data any) {
		raw, err := f.server.sealSystemSetting(data)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = f.db.Exec(f.ctx, "update system_settings set value=$1::jsonb where key='oss.aliyun'", raw); err != nil {
			t.Fatal(err)
		}
	}
	for _, doc := range []any{nil, map[string]any{}, map[string]any{"enabled": nil}} {
		put(doc)
		check(f.ctx, "decrypt_error", true)
	}
	incomplete := f.cfg
	incomplete.AccessKeySecret = ""
	put(incomplete)
	check(f.ctx, "lifecycle_policy_error", true)
	if err := w.Start(f.ctx); err == nil {
		t.Fatal("strict initialization accepted incomplete OSS credentials")
	}
	// The dependency gate lives on concrete method/path registrations.
	// Exercise those real routes, including auth admission for non-OSS traffic.
	s := &Server{cfg: cfg, mux: http.NewServeMux(), db: f.db}
	s.routes()
	for _, probe := range []struct {
		method, path string
		blocked      bool
	}{
		{"POST", "/api/v1/users/me/oss/uploads/presign", true},
		{"POST", "/api/v1/mods/sample/catalog-imports/uploads/presign", true},
		{"GET", "/api/v1/admin/config/oss", false},
		{"POST", "/api/v1/community/posts", false},
	} {
		rr := httptest.NewRecorder()
		s.mux.ServeHTTP(rr, httptest.NewRequest(probe.method, probe.path, nil))
		if probe.blocked {
			if rr.Code != 503 || rr.Header().Get("Retry-After") != "15" || !strings.Contains(rr.Body.String(), "lifecycle_policy_error") {
				t.Fatalf("gate %s HTTP %d: %s", probe.path, rr.Code, rr.Body.String())
			}
		} else if rr.Code != 401 {
			t.Fatalf("unrelated route failed before authentication %s HTTP %d", probe.path, rr.Code)
		}
	}
	put(ossConfigPayload{Enabled: false})
	check(f.ctx, "disabled", false)
	if _, err := f.db.Exec(f.ctx, "delete from system_settings where key='oss.aliyun'"); err != nil {
		t.Fatal(err)
	}
	check(f.ctx, "unconfigured", false)
}
