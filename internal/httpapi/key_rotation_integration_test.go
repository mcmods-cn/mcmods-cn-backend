package httpapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"mcmods-cn-backend/internal/config"
	"mcmods-cn-backend/internal/database"
	"mcmods-cn-backend/internal/querycache"
	"mcmods-cn-backend/internal/security"
)

func TestRepairDocumentKeyRotation(t *testing.T) {
	before := config.Config{SettingsEncryptionKey: "old-settings-key-rotation-fixture-for-repair"}
	after := config.Config{SettingsEncryptionKey: "new-settings-key-rotation-fixture-for-repair", SettingsEncryptionKeyPrevious: before.SettingsEncryptionKey}
	old := NewCreatorAvatarDraftRepairTool(before, nil)
	next := NewCreatorAvatarDraftRepairTool(after, nil)
	plan := CreatorAvatarDraftRepairPlan{FormatVersion: 1, CreatedAt: time.Now().UTC()}
	mac, err := old.integrity("plan", plan)
	if err != nil || !next.verifyIntegrity("plan", plan, mac) || next.verifyIntegrity("recovery", plan, mac) {
		t.Fatal("previous repair document MAC or purpose binding failed")
	}
	mac, err = next.integrity("plan", plan)
	if err != nil || old.verifyIntegrity("plan", plan, mac) || !next.verifyIntegrity("plan", plan, mac) {
		t.Fatal("new repair document was not signed by current key")
	}
	plan.CreatedAt = time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)
	if _, err := next.integrity("plan", plan); err == nil || next.verifyIntegrity("plan", plan, mac) {
		t.Fatal("unencodable plan accepted")
	}
}

func TestKeyRotationPreservesDatabaseAuthorityIntegration(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	pool := newOCT02IsolatedDatabase(t, ctx)
	cache := querycache.New(config.RedisConfig{})
	defer cache.Close()
	old := &Server{db: pool, cache: cache, cfg: config.Config{
		JWTSecret:             "synthetic-jwt-original-key-for-key-rotation",
		SettingsEncryptionKey: "synthetic-settings-original-key-for-key-rotation",
	}}
	next := &Server{db: pool, cache: cache, cfg: config.Config{
		JWTSecret: "synthetic-jwt-replacement-key-for-key-rotation", JWTSecretPrevious: old.cfg.JWTSecret,
		SettingsEncryptionKey: "synthetic-settings-replacement-key-for-key-rotation", SettingsEncryptionKeyPrevious: old.cfg.SettingsEncryptionKey,
	}}
	actor := newCurrentWriteTestActor(t, ctx, pool, "key-rotation", "admin.config.write", "mail.write")
	token, err := security.SignToken(old.cfg.JWTSecret, actor)
	if err != nil {
		t.Fatal(err)
	}
	issue := httptest.NewRecorder()
	old.issueSiteLogoUploadAuthorization(issue, httptest.NewRequestWithContext(context.WithValue(ctx, claimsContextKey, actor), http.MethodPost, "/", nil))
	delegation := decodeTEST022Data[struct{ Authorization string }](t, issue.Body.Bytes()).Authorization
	if c, err := next.parseSiteLogoUploadAuthorization(delegation); err != nil || c.SessionID != actor.SessionID {
		t.Fatalf("old delegated logo credential failed: %v", err)
	}
	request := func(optional bool, want int, allowed bool) {
		t.Helper()
		endpoint := func(w http.ResponseWriter, r *http.Request) {
			if claimsAllow(currentClaims(r), "admin.config.write") != allowed {
				t.Fatal("request used stale permissions")
			}
			w.WriteHeader(http.StatusNoContent)
		}
		handler := next.requireAuth(endpoint)
		if optional {
			handler = next.optionalAuth(endpoint)
		}
		w := performTEST044Request(ctx, handler, token, http.MethodGet, "/", "", nil)
		if w.Code != want {
			t.Fatalf("optional=%t got %d want %d", optional, w.Code, want)
		}
		if want == http.StatusNoContent && w.Header().Get(authStateHeader) == "" {
			for _, h := range []string{permissionVersionHeader, rbacVersionHeader, projectACLVersionHeader} {
				if w.Header().Get(h) == "" {
					t.Fatalf("missing %s", h)
				}
			}
		}
	}
	request(false, 204, true)
	request(true, 204, true)
	if _, err := pool.Exec(ctx, `delete from user_permissions where user_id=$1 and permission_id=(select id from permissions where code='admin.config.write')`, actor.Subject); err != nil {
		t.Fatal(err)
	}
	request(false, 204, false)

	for name, value := range map[string]any{
		"nats.config": config.NATSConfig{URL: "nats://queue.invalid:4222", Token: "queue-secret"},
		"ai.config":   aiConfigPayload{Providers: []aiProviderConfig{{Code: "test", APIKey: "provider-secret"}}},
		"oss.aliyun":  ossConfigPayload{AccessKeySecret: "oss-secret"},
		"mail.smtp":   mailConfigPayload{Host: "smtp.example.test", Port: 587, Username: "fixture", Password: "mail-secret", From: "test@example.test"},
	} {
		sealed, err := old.sealSystemSetting(value)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `insert into system_settings(key,value) values($1,$2::jsonb) on conflict(key) do update set value=excluded.value`, name, sealed); err != nil {
			t.Fatal(err)
		}
	}
	if cfg, err := database.LoadNATSConfig(ctx, pool, config.NATSConfig{}, next.cfg.SettingsEncryptionKey, next.cfg.SettingsEncryptionKeyPrevious); err != nil || cfg.Token != "queue-secret" {
		t.Fatalf("NATS failed to read old settings: %v", err)
	}
	if cfg := next.aiConfigFromSettings(ctx); len(cfg.Providers) != 1 || cfg.Providers[0].APIKey != "provider-secret" {
		t.Fatal("AI failed to read old settings")
	}
	if cfg, err := next.ossConfigFromSettingsStrictWithQueryer(ctx, pool); err != nil || cfg.AccessKeySecret != "oss-secret" {
		t.Fatalf("OSS failed to read old settings: %v", err)
	}
	mail, err := next.mailConfigFromSettings(ctx)
	if err != nil || mail.Password != "mail-secret" {
		t.Fatalf("SMTP failed to read old settings: %v", err)
	}
	mail.Password = ""
	if _, err := next.saveMailConfig(ctx, mailSettingsChange{mailConfigPayload: mail, ExpectedRevision: &mail.revision}, actor); err != nil {
		t.Fatal(err)
	}
	if _, err := old.mailConfigFromSettings(ctx); err == nil {
		t.Fatal("old-only instance could open resealed settings")
	}
	next.cfg.SettingsEncryptionKeyPrevious = ""
	if cfg, err := next.mailConfigFromSettings(ctx); err != nil || cfg.Password != "mail-secret" {
		t.Fatalf("new key did not preserve the password: %v", err)
	}
	if _, err := next.ossConfigFromSettingsStrictWithQueryer(ctx, pool); err == nil {
		t.Fatal("retired settings key could still decrypt old ciphertext")
	}
	if _, err := pool.Exec(ctx, `update auth_sessions set revoked_at=now() where user_id=$1`, actor.Subject); err != nil {
		t.Fatal(err)
	}
	request(false, 401, false)
	request(true, 204, false)
	next.cfg.JWTSecretPrevious = ""
	if _, err := next.parseSiteLogoUploadAuthorization(delegation); err == nil {
		t.Fatal("retired delegation key still accepted")
	}
}
