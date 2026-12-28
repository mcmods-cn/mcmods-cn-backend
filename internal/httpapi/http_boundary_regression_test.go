package httpapi

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"mcmods-cn-backend/internal/config"
	"mcmods-cn-backend/internal/security"
)

func TestBoundaryProviderProgressAndPlainSummary(t *testing.T) {
	now := time.Now()
	b := providerBreakers{now: func() time.Time { return now }, origins: map[string]*providerCircuit{}}
	for range providerFailures + 1 {
		end, err := b.beginRequest("download", true)
		if err != nil {
			t.Fatal("successful download counted as slow failure", err)
		}
		now = now.Add(2 * providerSlow)
		end(false, false)
	}
	for range providerFailures {
		end, e := b.beginRequest("download", true)
		if e != nil {
			t.Fatal(e)
		}
		end(true, false)
	}
	if _, e := b.beginRequest("download", true); !errors.Is(e, errProviderCoolingDown) {
		t.Fatal("failed downloads did not open circuit")
	}
	for md, want := range map[string]string{"# 示例 [文档](https://example.org) **标题** ![图](pic.png)": "示例 文档 标题 图", "_text_ [link][reference]": "text link", "": ""} {
		if got := markdownSummary(md); got != want {
			t.Fatalf("summary %q -> %q want %q", md, got, want)
		}
	}
	if _, err := config.TrustedNetworks([]string{"192.0.2.1", "invalid"}); err == nil {
		t.Fatal("invalid trust list partly applied")
	}
	valid, e := config.TrustedNetworks([]string{"192.0.2.1", "2001:db8::/64"})
	if e != nil || !networkContainsIP(valid, "2001:db8::2") || networkContainsIP(valid, "192.0.2.2") {
		t.Fatal("proxy networks", e)
	}
	for _, n := range []int{0, 721, 1 << 30} {
		if validLauncherTTLs(yggdrasilSettingsPayload{TokenTTLHours: n, JoinTTLSeconds: 60}) {
			t.Fatal("invalid ttl", n)
		}
	}
}

func TestBoundaryPermissionCatalogRetryAndRoleArchive(t *testing.T) {
	f := newTEST013Fixture(t)
	run := func(q string, args ...any) {
		t.Helper()
		if _, err := f.db.Exec(f.ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	run(`alter table permissions add constraint fail_registration check(code<>'wave.register') not valid`)
	ctx, cancel := context.WithCancel(f.ctx)
	defer cancel()
	s := &Server{db: f.db}
	s.startPermissionRegistration(ctx, []string{"wave.register"})
	if s.permissionCatalogMissing.Load() != 1 || s.permissionCatalogFailures.Load() != 1 {
		t.Fatal("missing catalog not observable")
	}
	run("alter table permissions drop constraint fail_registration")
	select {
	case <-s.registrationDone:
	case <-time.After(8 * time.Second):
		t.Fatal("catalog retry did not recover")
	}
	var present bool
	if e := f.db.QueryRow(ctx, `select exists(select from permissions where code='wave.register')`).Scan(&present); e != nil || !present || s.permissionCatalogMissing.Load() != 0 {
		t.Fatal("catalog retry", e)
	}
	grantTEST044Permissions(t, ctx, f.db, f.userIDs[f.reviewer], "permission.write")
	run(`insert into roles(code,name) values('archive_me','Expired')`)
	run(`insert into user_role_bindings(user_id,role_id,source,source_key) select $1,id,'manual','' from roles where code='archive_me'`, f.userIDs[f.denied])
	raw := f.require(t, f.reviewer, "DELETE", "/api/v1/admin/roles/archive_me", nil, 409)
	if !bytes.Contains(raw, []byte("bindingsBySource")) {
		t.Fatal("missing role dependency breakdown")
	}
	run(`update user_role_bindings set expires_at=clock_timestamp()-interval '1 second' where role_id=(select id from roles where code='archive_me')`)
	f.require(t, f.reviewer, "DELETE", "/api/v1/admin/roles/archive_me", nil, 200)
	if e := f.db.QueryRow(ctx, `select exists(select from permission_audit_logs a where action='delete_role' and to_jsonb(a)::text like '%expiredBindings%')`).Scan(&present); e != nil || !present {
		t.Fatal("no archive", e)
	}
}

func TestBoundaryAvatarMetadataAndStorageHealth(t *testing.T) {
	f := newTEST039Fixture(t)
	png := test039PNG(t, 64, 64, 31)
	id := f.uploadRaster(t, f.editor, "verified.png", "avatar", png)
	var animated *bool
	var digest string
	if e := f.db.QueryRow(f.ctx, `select png_animated,png_checked_digest from oss_files where public_id=$1 and stored_sha256=png_checked_digest`, id).Scan(&animated, &digest); e != nil || animated == nil || *animated || len(digest) != 64 {
		t.Fatal("missing trusted metadata", e)
	}
	grantTEST044Permissions(t, f.ctx, f.db, f.userIDs[f.editor], "user.avatar.update")
	reads := f.store.objectReads.Load()
	for range 2 {
		f.require(t, f.editor, "PUT", "/api/v1/users/me/profile-settings", map[string]string{"avatarFileId": id}, 200)
	}
	if reads != f.store.objectReads.Load() {
		t.Fatal("re-read verified image")
	}
	f.require(t, f.editor, "PUT", "/api/v1/users/me/profile-settings", map[string]any{"avatarFileId": id, "clearAvatar": true}, 400)
	// A validating provider must not hold quota readers on its probe mutex.
	gate := new(config.OSSAvailability)
	gate.Publish("checking", [32]byte{})
	cfg := f.server.cfg
	cfg.OSSGate = gate
	server := &Server{cfg: cfg, db: f.db, cache: f.server.cache}
	gate.Check.Lock()
	defer gate.Check.Unlock()
	result := make(chan *httptest.ResponseRecorder, 6)
	for range 6 {
		go func() {
			w := httptest.NewRecorder()
			req := httptest.NewRequestWithContext(context.WithValue(f.ctx, claimsContextKey, security.Claims{Subject: f.userIDs[f.editor]}), "GET", "/api/v1/users/me/files/quota", nil)
			server.userOSSFileQuota(w, req)
			result <- w
		}()
	}
	for range 6 {
		select {
		case w := <-result:
			var v struct {
				Data struct {
					StorageAvailable  bool
					StorageState      string
					RetryAfter        int
					AllowedExtensions []string
				}
			}
			if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &v) != nil || v.Data.StorageAvailable || v.Data.StorageState != "checking" || v.Data.RetryAfter != 15 || v.Data.AllowedExtensions == nil {
				t.Fatal("quota during storage probe", w.Code, w.Body)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("quota blocked on health check")
		}
	}
	if fileMatchesConfig(f.cfg, "other", f.cfg.Endpoint, f.cfg.Region) || fileMatchesConfig(f.cfg, f.cfg.Bucket, "https://other.invalid", f.cfg.Region) || !fileMatchesConfig(f.cfg, f.cfg.Bucket, f.cfg.Endpoint, f.cfg.Region) {
		t.Fatal("location mismatch")
	}
}

func TestBoundaryOAuthStateChoiceAndErrors(t *testing.T) {
	f := newTEST013Fixture(t)
	s := f.origin.Config.Handler.(*Server)
	cfg := oauthProviderConfig{Enabled: true, ClientID: "synthetic-id", ClientSecret: "secret", RedirectURI: "https://example.invalid/callback"}
	for _, patch := range []bool{true, false} {
		for _, input := range []string{"null", "{}", `{"enabled":null}`, `{"clientId":null}`} {
			if _, err := applyOAuthProviderUpdate(json.RawMessage(input), cfg, patch); err == nil {
				t.Fatal("destructive update accepted", patch, input)
			}
		}
	}
	for _, reason := range []string{"cancelled", "provider", "disabled", "conflict"} {
		req := httptest.NewRequest("GET", "/callback", nil)
		req.Header.Set("Accept", "text/html")
		w := httptest.NewRecorder()
		oauthFailure(w, req, "https://site.example", reason, "/safe", 400)
		if w.Code != 302 || !strings.HasPrefix(w.Header().Get("Location"), "https://site.example/login?") || !strings.Contains(w.Header().Get("Location"), "oauthError="+reason) {
			t.Fatal("unexpected navigation", w.Header())
		}
	}
	req := httptest.NewRequestWithContext(f.ctx, "GET", "/", nil)
	state, _ := randomState()
	p := oauthProviderProfile{Provider: "wechat", ProviderUserID: "app:open", UnionID: "union"}
	w := httptest.NewRecorder()
	if !s.saveOAuthFlow(w, req, "wechat", cfg, state, oauthFlow{next: "/safe", choice: &p}) {
		t.Fatal(w.Code, w.Body)
	}
	req.AddCookie(w.Result().Cookies()[0])
	flow, e := s.takeOAuthFlow(httptest.NewRecorder(), req, "wechat", cfg, state, true)
	if e != nil || flow.next != "/safe" || flow.bind != nil || flow.choice == nil || flow.choice.ProviderUserID != p.ProviderUserID || flow.choice.UnionID != p.UnionID {
		t.Fatal("choice lost identity", e)
	}
}

func BenchmarkBoundaryCompression(b *testing.B) {
	for _, n := range []int{24, 4096} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			req := httptest.NewRequest(http.MethodGet, "/api/test", nil)
			req.Header.Set("Accept-Encoding", "gzip")
			payload := strings.Repeat("x", n)
			h := (&Server{}).compression(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { writeJSON(w, 200, payload) }))
			b.ReportAllocs()
			for b.Loop() {
				h.ServeHTTP(httptest.NewRecorder(), req)
			}
		})
	}
}

func TestBoundaryPresenceFailureReleasesLongLease(t *testing.T) {
	f := newTEST013Fixture(t)
	s := f.origin.Config.Handler.(*Server)
	uid := f.userIDs[f.editor]
	claims, err := security.ParseToken(s.cfg.JWTSecret, f.editor, s.cfg.JWTSecretPrevious)
	if err != nil {
		t.Fatal(err)
	}
	claims.Subject = uid
	heartbeat := func() {
		t.Helper()
		r := httptest.NewRequestWithContext(context.WithValue(f.ctx, claimsContextKey, claims), "POST", "/api/v1/site/presence", strings.NewReader("{}"))
		w := httptest.NewRecorder()
		s.touchSitePresence(w, r)
		if w.Code != 200 {
			t.Fatal("presence must survive snapshot trouble", w.Code, w.Body)
		}
	}
	if _, err = f.db.Exec(f.ctx, "alter table user_presence_sessions add constraint reject_snapshot check(false) not valid"); err != nil {
		t.Fatal(err)
	}
	failures := presenceSnapshotFailures.Load()
	heartbeat()
	heartbeat()
	if got := presenceSnapshotFailures.Load(); got != failures+1 {
		t.Fatalf("snapshot backoff failures=%d", got-failures)
	}
	lease, claimed, e := s.cache.ClaimThrottleLease(f.ctx, fmt.Sprintf("presence-snapshot:%d:%s", uid, hex.EncodeToString(security.SessionFingerprint(claims.SessionID))), time.Minute)
	if e != nil || !claimed {
		t.Fatal("failed snapshot consumed long lease", e)
	}
	if err := lease.Release(f.ctx); err != nil {
		t.Fatal(err)
	}
}

func TestBoundaryLauncherCredentialSiteErrors(t *testing.T) {
	f := newTEST013Fixture(t)
	s := f.origin.Config.Handler.(*Server)
	uid := f.userIDs[f.editor]
	grantTEST044Permissions(t, f.ctx, f.db, uid, "skin.launcher.login")
	check := func(ctx context.Context, code string) {
		t.Helper()
		ctx = context.WithValue(ctx, claimsContextKey, security.Claims{Subject: uid})
		req := httptest.NewRequestWithContext(ctx, http.MethodPut, "/api/v1/users/me/launcher-credential", strings.NewReader(`{"password":"launcher-example"}`))
		req.Header.Set("Content-Type", "application/json")
		out := httptest.NewRecorder()
		s.launcherCredential(out, req)
		var payload apiResponse
		if json.Unmarshal(out.Body.Bytes(), &payload) != nil || out.Code != 503 || payload.Code != code || payload.RetryAfter != 1 || out.Header().Get("Retry-After") != "1" {
			t.Fatalf("site credential error %d %s", out.Code, out.Body)
		}
	}
	ctx, cancel := context.WithCancel(f.ctx)
	cancel()
	check(ctx, "AUTH_UNAVAILABLE")
	if s.cache.Enabled() {
		t.Fatal("expected disabled shared cache in this fixture")
	}
	for _, err := range []error{s.refreshAuthVersion(ctx, uid), s.refreshPermissionVersion(ctx, uid), s.refreshRBACVersion(ctx), s.refreshProjectACLVersion(ctx)} {
		if err != nil {
			t.Fatal("disabled publisher read database", err)
		}
	}
	n := credentialCapacity()
	if !credentialSlots.TryAcquire(n) {
		t.Fatal("credential slots in use")
	}
	defer credentialSlots.Release(n)
	check(f.ctx, "AUTH_BUSY")
}

func TestBoundaryComparisonWildcardAndNumericRules(t *testing.T) {
	f := newTEST013Fixture(t)
	if _, err := f.db.Exec(f.ctx, `insert into roles(code,name,weight) values('compare_a','A',210),('compare_b','B',220);
 insert into permissions(code,module,name) values('compare.*','compare','All'),('compare.read','compare','Read'),
 ('compare.storage.<num>','compare','Storage'),('compare.storage.5','compare','Five');
 insert into role_permissions(role_id,permission_id,allow) select r.id,p.id,true from roles r,permissions p
 where (r.code='compare_a' and p.code='compare.*') or (r.code='compare_b' and p.code='compare.storage.5')`); err != nil {
		t.Fatal(err)
	}
	call := func(right string) map[string]permissionComparisonRow {
		t.Helper()
		req := permissionComparisonRequest{Left: permissionComparisonSelection{Kind: "role", Code: "compare_a"}, Right: permissionComparisonSelection{Kind: "role", Code: right}}
		got := decodeTEST022Data[struct{ Rows []permissionComparisonRow }](t, f.require(t, f.editor, "POST", "/api/v1/permissions/compare", req, 200))
		result := make(map[string]permissionComparisonRow)
		for _, v := range got.Rows {
			result[v.Code] = v
		}
		return result
	}
	rows := call("compare_b")
	row := rows["compare.read"]
	if row.Left != nil || row.Right != nil || !row.LeftAllowed || row.RightAllowed || row.LeftEffective == nil || row.LeftEffective.Code != "compare.*" || row.LeftEffective.Source == "" || row.LeftEffective.Priority != 210 {
		t.Fatalf("unexplained wildcard: %+v", row)
	}
	quota := rows["compare.storage.5"]
	if quota.RightValue == nil || *quota.RightValue != 5 || quota.LeftValue == nil || *quota.LeftValue != maxPermissionValue {
		t.Fatalf("wrong quota: %+v", quota)
	}
	if row = call("compare_a")["compare.read"]; !row.LeftAllowed || !row.RightAllowed {
		t.Fatalf("identical choices diverged: %+v", row)
	}
}

func TestBoundaryTiedCatalogPublicTargets(t *testing.T) {
	f := newTEST013Fixture(t)
	s := f.origin.Config.Handler.(*Server)
	var id int64
	var pid string
	if err := f.db.QueryRow(f.ctx, `insert into catalog_entities(identity_key,entity_type,status) values('tied-public-source','resource','active') returning id,public_id`).Scan(&id, &pid); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.Exec(f.ctx, `insert into game_resources(entity_id,kind_code,canonical_id,namespace,resource_path)
 values($1,'minecraft.item','example:tied','example','tied')`, id); err != nil {
		t.Fatal(err)
	}
	versions := map[string]string{}
	for _, label := range []string{"Source A", "Source B"} {
		version := f.version(t, f.editor, "test013-mod", label)
		rev := oct02CInsertPublishedExportRevision(t, f, version.PublicID)
		versions[rev] = version.PublicID
		if _, err := f.db.Exec(f.ctx, `insert into resource_import_snapshots(id,resource_id,revision_id,registry) values($1,$2,$3,'items')`, newExportID(), id, rev); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.db.Exec(f.ctx, `update catalog_import_revisions set activated_at='2026-01-05', created_at='2026-01-01' where mod_id=$1`, f.modID); err != nil {
		t.Fatal(err)
	}
	var hi, lo string
	if err := f.db.QueryRow(f.ctx, `select max(id),min(id) from catalog_import_revisions where mod_id=$1`, f.modID).Scan(&hi, &lo); err != nil || hi == lo {
		t.Fatalf("fixture tie %q %q %v", hi, lo, err)
	}
	check := func(rev string) {
		t.Helper()
		target, err := s.catalogPublicTarget(f.ctx, "resource", id, pid)
		if err != nil || versions[rev] == "" || !strings.HasSuffix(target, "?version="+versions[rev]) {
			t.Fatalf("wrong target %s for %s: %v", target, rev, err)
		}
	}
	check(hi)
	if _, err := f.db.Exec(f.ctx, `update catalog_import_revisions set created_at='2026-01-03' where id=$1`, lo); err != nil {
		t.Fatal(err)
	}
	check(lo)
}

func TestBoundaryQuotaPriorityAndSentinel(t *testing.T) {
	for _, tc := range []struct {
		name  string
		rules []security.PermissionRule
		want  int32
	}{
		{"invalid negative alias", []security.PermissionRule{{Code: "limit.-01", Allow: true}}, 0},
		{"unlimited sentinel", []security.PermissionRule{{Code: "limit.-1", Allow: true}}, maxPermissionValue},
		{"equal priority exact", []security.PermissionRule{{Code: "limit.*", Priority: 1}, {Code: "limit.7", Priority: 1, Allow: true}}, 7},
		{"strong deny", []security.PermissionRule{{Code: "limit.*", Priority: 2}, {Code: "limit.7", Priority: 1, Allow: true}}, 0},
		{"tied deny", []security.PermissionRule{{Code: "limit.5", Allow: true}, {Code: "limit.9", Allow: true}, {Code: "limit.9"}}, 5},
		{"higher grant", []security.PermissionRule{{Code: "limit.9", Priority: 2, Allow: true}, {Code: "limit.9", Priority: 1}}, 9},
	} {
		if got := permissionRulesNumericValue(tc.rules, "limit."); got != tc.want {
			t.Errorf("%s: got %d, want %d", tc.name, got, tc.want)
		}
	}
}

func BenchmarkBoundaryNumericRules(b *testing.B) {
	for _, n := range []int{64, 2048} {
		entries := make([]security.PermissionRule, 0, n)
		for i := 1; i <= n; i++ {
			entries = append(entries, security.PermissionRule{Code: fmt.Sprintf("limit.%d", i), Allow: true})
		}
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if got := permissionRulesNumericValue(entries, "limit"); got != int32(n) {
					b.Fatal(got)
				}
			}
		})
	}
}
