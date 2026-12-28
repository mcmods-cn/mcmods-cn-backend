package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"mcmods-cn-backend/internal/antiabuse"
	"mcmods-cn-backend/internal/security"
)

const projectTestCDN = "https://cdn.modrinth.com/data/m3kaN1sm/icon.webp"

func submissionFixture(t *testing.T) test016FileFixture {
	t.Helper()
	f := newTEST016FileFixture(t)
	grantTEST044Permissions(t, f.ctx, f.db, f.userIDs[f.editor], "admin.*")
	cfg := f.server.ossConfigFromSettings(f.ctx)
	// Keep the mock API on loopback. Canonical public references require HTTPS.
	cfg.PublicEndpoint = "https://storage.example.test"
	raw, err := f.server.sealSystemSetting(cfg)
	if err != nil {
		t.Fatal(err)
	}
	f.execProject(t, "update system_settings set value=$1::jsonb where key='oss.aliyun'", raw)
	return f
}

func protectSubmissions(t *testing.T, f *test016FileFixture) {
	t.Helper()
	cfg := f.server.cfg
	cfg.AntiAbuse.Enabled = true
	cfg.AntiAbuse.FormTokenTTL = 30 * time.Minute
	s := NewServer(f.ctx, cfg, f.db, nil, nil, nil, nil)
	t.Cleanup(func() {
		if err := s.Shutdown(f.ctx); err != nil {
			t.Error(err)
		}
		s.cache.Close()
	})
	f.server = s
	f.origin = httptest.NewServer(s)
	t.Cleanup(f.origin.Close)
}

func importedMod(slug string) createModRequest {
	return createModRequest{SiteID: slug, PrimaryName: "Mekanism", Summary: "Machine workshop " + slug, Environment: "bothRequired", PrimaryCategory: "technology", OfficialStatus: "active", SourceStatus: "open", License: "MIT", SubmissionMethod: "modrinth", ModrinthProjectID: "m3kaN1sm", IconURL: projectTestCDN}
}

func projectTestProvider(t *testing.T, handler roundTripFunc) {
	orig := http.DefaultTransport
	tr := orig.(*http.Transport).Clone()
	tr.Protocols = new(http.Protocols)
	tr.Protocols.SetHTTP1(true)
	tr.RegisterProtocol("https", handler)
	http.DefaultTransport = tr
	t.Cleanup(func() { http.DefaultTransport = orig; tr.CloseIdleConnections() })
}

func projectTestForm(t *testing.T, f test016FileFixture, path string) string {
	t.Helper()
	token := decodeTEST022Data[antiabuse.FormToken](t, f.require(t, f.editor, "GET", "/api/v1/anti-abuse/form-token?action=review.submit&object="+path, nil, 200))
	if token.Token == "" {
		t.Fatal("no form token")
	}
	return token.Token
}

func postTestMod(f test016FileFixture, mod createModRequest, key, token string) (int, []byte) {
	return postTestProject(f, f.editor, "/api/v1/mods", mod, key, token)
}

func postTestProject(f test016FileFixture, actor, path string, body any, key, token string) (int, []byte) {
	raw, err := json.Marshal(body)
	if err != nil {
		return 0, []byte(err.Error())
	}
	r, err := http.NewRequestWithContext(f.ctx, "POST", f.origin.URL+path, bytes.NewReader(raw))
	if err != nil {
		return 0, []byte(err.Error())
	}
	r.Header.Set("Authorization", "Bearer "+actor)
	r.Header.Set("User-Agent", "Mozilla/5.0")
	r.Header.Set("Idempotency-Key", key)
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-Anti-Abuse-Form", token)
	res, err := f.origin.Client().Do(r)
	if err != nil {
		return 0, []byte(err.Error())
	}
	defer res.Body.Close()
	data, err := io.ReadAll(res.Body)
	if err != nil {
		return 0, []byte(err.Error())
	}
	return res.StatusCode, data
}

func requireTestMod(t *testing.T, f test016FileFixture, mod createModRequest, key, token string, status int, code string) []byte {
	t.Helper()
	got, data := postTestMod(f, mod, key, token)
	var reply apiResponse
	if got != status || json.Unmarshal(data, &reply) != nil || reply.Code != code || bytes.Contains(data, []byte("riskScore")) {
		t.Fatalf("expected %d %s, got %d %.600s", status, code, got, data)
	}
	return data
}

func TestProjectSubmissionRetryAndReceiptIntegration(t *testing.T) {
	f := submissionFixture(t)
	// Isolate credential replay and receipt recovery from account-age and
	// throughput limits, which have separate HTTP coverage.
	f.execProject(t, "update users set email_verified=true, created_at=now()-interval '30 days' where id=$1", f.userIDs[f.editor])
	protectSubmissions(t, &f)
	settings, err := f.server.antiAbuse.Settings(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	policy := settings.Policies["review.submit"]
	policy.BurstLimit, policy.ObjectLimit = 20, 20
	settings.Policies["review.submit"] = policy
	if _, err = f.server.antiAbuse.SaveSettings(f.ctx, settings, f.userIDs[f.editor], false); err != nil {
		t.Fatal(err)
	}
	const path = "/api/v1/mods"
	token := func() string { return projectTestForm(t, f, path) }
	var calls atomic.Int32
	entered, release := make(chan struct{}), make(chan struct{})
	sample := projectIconSamples(t)["alpha.webp"]
	projectTestProvider(t, func(req *http.Request) (*http.Response, error) {
		if req.URL.String() != projectTestCDN {
			return nil, errors.New("unexpected origin")
		}
		status := 200
		switch calls.Add(1) {
		case 1:
			status = 502
		case 2:
			close(entered)
			select {
			case <-release:
			case <-req.Context().Done():
				return nil, req.Context().Err()
			}
		}
		return &http.Response{Request: req, StatusCode: status, Body: io.NopCloser(bytes.NewReader(sample)), Header: http.Header{"Content-Type": {"image/webp"}}}, nil
	})
	mod := importedMod("retry-machine")
	first := token()
	requireTestMod(t, f, mod, "one", first, 502, "PROJECT_IMAGE_FETCH_FAILED")
	requireTestMod(t, f, mod, "one", first, 409, "FORM_TOKEN_INVALID")
	requireTestMod(t, f, mod, "one", projectTestForm(t, f, "/api/v1/modpacks"), 409, "FORM_TOKEN_INVALID")
	expired := token()
	f.execProject(t, "update anti_abuse_challenges set issued_at=now()-interval '31 minutes',expires_at=now()-interval '1 second' where public_id=$1", strings.Split(expired, ".")[0])
	requireTestMod(t, f, mod, "one", expired, 409, "FORM_TOKEN_INVALID")
	second := token()
	done := make(chan string, 1)
	go func() {
		status, data := postTestMod(f, mod, "one", second)
		if status != 201 || !bytes.Contains(data, []byte(`"reviewStatus":"approved"`)) {
			done <- fmt.Sprintf("creation HTTP %d %.500s", status, data)
		} else {
			done <- ""
		}
	}()
	select {
	case <-entered:
	case message := <-done:
		t.Fatal("retry did not reach provider", message)
	case <-time.After(8 * time.Second):
		t.Fatal("retry stuck")
	}
	func() {
		defer close(release)
		requireTestMod(t, f, mod, "different", token(), 409, "duplicate_content")
	}()
	if msg := <-done; msg != "" {
		t.Fatal(msg)
	}
	raw := requireTestMod(t, f, mod, "one", token(), 200, "")
	if !bytes.Contains(raw, []byte(`"replayed":true`)) || !bytes.Contains(raw, []byte(`"uniqueId"`)) || calls.Load() != 2 {
		t.Fatalf("bad replay %s calls=%d", raw, calls.Load())
	}
	requireTestMod(t, f, mod, "another", token(), 409, "duplicate_content")
	mod.Summary = "different"
	requireTestMod(t, f, mod, "one", token(), 409, "IDEMPOTENCY_KEY_CONFLICT")
	var count int
	if err := f.db.QueryRow(f.ctx, `select count(*) from mods m join oss_files f on m.icon_url='https://storage.example.test/'||f.object_key where m.slug='retry-machine' and f.status='active' and f.scan_status='clean' and f.source='mod_metadata_import'`).Scan(&count); err != nil || count != 1 {
		t.Fatal(count, err)
	}
}

func TestProjectStorageDisabledAndTokenOutageIntegration(t *testing.T) {
	f := submissionFixture(t)
	f.execProject(t, "delete from system_settings where key='oss.aliyun'")
	protectSubmissions(t, &f)
	const path = "/api/v1/mods"
	mod := importedMod("no-storage")
	if data := f.require(t, f.denied, "POST", path, mod, 403); !bytes.Contains(data, []byte("PROJECT_CREATE_FORBIDDEN")) {
		t.Fatal(string(data))
	}
	raw := f.require(t, f.editor, "POST", "/api/v1/users/me/oss/uploads/presign", map[string]any{}, 503)
	if !bytes.Contains(raw, []byte("OSS_STORAGE_DISABLED")) {
		t.Fatal(string(raw))
	}
	for i := 0; i < 2; i++ {
		data := requireTestMod(t, f, mod, "off", projectTestForm(t, f, path), 422, "PROJECT_IMAGE_STORAGE_DISABLED")
		if !bytes.Contains(data, []byte("unconfigured")) || !bytes.Contains(data, []byte(`"canRemoveIcon":true`)) {
			t.Fatal(string(data))
		}
	}
	mod.IconURL = ""
	requireTestMod(t, f, mod, "removed", projectTestForm(t, f, path), 201, "")
	var icon string
	if err := f.db.QueryRow(f.ctx, "select icon_url from mods where slug='no-storage'").Scan(&icon); err != nil || icon != "" {
		t.Fatal(icon, err)
	}
	token := projectTestForm(t, f, path)
	f.execProject(t, "alter table anti_abuse_challenges rename to unavailable_challenges")
	requireTestMod(t, f, mod, "different", token, 503, "FORM_TOKEN_UNAVAILABLE")
	f.execProject(t, "alter table unavailable_challenges rename to anti_abuse_challenges")
}

func uploadProjectIcon(t *testing.T, f test016FileFixture, name, source string, data []byte) string {
	t.Helper()
	const base = "/api/v1/users/me/oss/uploads/"
	req := test016UploadBody(name, data)
	req.Source, req.Category, req.ContentType = source, source, http.DetectContentType(data)
	raw := f.require(t, f.editor, "POST", base+"presign", req, 200)
	ticket := decodeTEST022Data[test016Upload](t, raw)
	if !ticket.UploadRequired || !strings.HasPrefix(ticket.URL, f.provider.URL+"/") {
		t.Fatal("expected loopback PUT")
	}
	r, err := http.NewRequestWithContext(f.ctx, ticket.Method, ticket.URL, bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range ticket.Headers {
		r.Header.Set(k, v)
	}
	res, err := f.provider.Client().Do(r)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatal(res.StatusCode)
	}
	complete := decodeTEST022Data[ossCompleteUploadRequest](t, raw)
	file := decodeTEST022Data[struct {
		StorageURL string `json:"storageUrl"`
		Scan       string `json:"scanStatus"`
	}](t, f.require(t, f.editor, "POST", base+"complete", complete, 201))
	if file.Scan != "clean" || !strings.HasPrefix(file.StorageURL, "https://storage.example.test/") {
		t.Fatal(file)
	}
	return file.StorageURL
}

func TestProjectUploadBindingAndImportKindsIntegration(t *testing.T) {
	f := submissionFixture(t)
	samples := projectIconSamples(t)
	for name, data := range samples {
		slug := "crop-" + strings.TrimSuffix(name, filepath.Ext(name))
		mod := importedMod(slug)
		mod.IconURL = uploadProjectIcon(t, f, name, "mod_icon:mekanism", data)
		f.require(t, f.editor, "POST", "/api/v1/mods", mod, 201)
		if name != "alpha.webp" {
			continue
		}
		key := strings.TrimPrefix(mod.IconURL, "https://storage.example.test/")
		cfg := f.server.ossConfigFromSettings(f.ctx)
		authorized := func(actor int64, kind string, want bool) {
			t.Helper()
			tx, err := f.db.Begin(f.ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(f.ctx)
			_, err = validateCreationIcon(f.ctx, tx, cfg, mod.IconURL, "modrinth", kind, "draft", actor)
			if (err == nil) != want {
				t.Fatalf("owner %d purpose %s: %v", actor, kind, err)
			}
		}
		authorized(f.userIDs[f.otherEditor], "mod", false)
		authorized(f.userIDs[f.editor], "modpack", false)
		f.execProject(t, "update oss_files set scan_status='pending' where object_key=$1", key)
		authorized(f.userIDs[f.editor], "mod", false)
		f.execProject(t, "update oss_files set scan_status='clean',status='deleted' where object_key=$1", key)
		authorized(f.userIDs[f.editor], "mod", false)
	}
	pack := bug029ValidModpackRequest()
	pack.PackType, pack.PackagingMethod, pack.SubmissionMethod = "native", "other", "modrinth"
	pack.IconURL = uploadProjectIcon(t, f, "alpha.webp", "modpack_icon:draft", samples["alpha.webp"])
	f.require(t, f.editor, "POST", "/api/v1/modpacks", pack, 201)
	for _, kind := range simpleProjectTypeValues() {
		draft := projectCreationTestSnapshot(kind, "upload-"+stringsForSiteID(kind), simpleProjectImportProvider(kind))
		draft.IconURL = uploadProjectIcon(t, f, "crop.png", "simple_project_icon:"+kind+":draft", samples["crop.png"])
		f.require(t, f.editor, "POST", "/api/v1/content-projects/"+kind, draft, 201)
	}
}

func TestProjectCreateAuthorityRecheckedIntegration(t *testing.T) {
	f := submissionFixture(t)
	actorID := f.userIDs[f.editor]
	grants := []string{"project.create", "modpack.create", "project.create.plugin"}
	grantTEST044Permissions(t, f.ctx, f.db, actorID, grants...)
	f.execProject(t, `update user_permissions set allow=false where user_id=$1 and permission_id in(select id from permissions where code=any($2))`, actorID, grants)
	for _, path := range []string{"/api/v1/mods", "/api/v1/modpacks", "/api/v1/content-projects/plugin"} {
		if !bytes.Contains(f.require(t, f.editor, "POST", path, map[string]any{}, 403), []byte("PROJECT_CREATE_FORBIDDEN")) {
			t.Fatal(path)
		}
	}
	claims, err := security.ParseToken(f.server.cfg.JWTSecret, f.editor)
	if err != nil {
		t.Fatal(err)
	}
	claims.Subject = actorID
	claims.PermissionRules = []security.PermissionRule{{Code: "admin.*", Allow: true}}
	tx, err := f.db.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(f.ctx)
	for _, kind := range []string{"mod", "modpack", "plugin"} {
		if _, _, err := (projectCreationCommand{claims: claims}).authorize(f.ctx, tx, kind); !errors.Is(err, errAutomationPermissionDenied) {
			t.Fatal(kind, err)
		}
	}
}

func TestRealtimeNavigationReleaseAndExpiryIntegration(t *testing.T) {
	f := newTEST013Fixture(t)
	first := openTEST023Stream(t, f.ctx, f.origin, f.editor)
	second := openTEST023Stream(t, f.ctx, f.origin, f.editor)
	// Simulate an overlapping navigation, waiting until the replacement
	// actually encountered the still-owned session quota.
	released := make(chan bool, 1)
	go func() {
		deadline := time.After(3 * time.Second)
		for len(realtimeReconnects) == 0 {
			select {
			case <-deadline:
				released <- false
				return
			case <-time.After(time.Millisecond):
			}
		}
		second.cancel()
		released <- true
	}()
	replacement := openTEST023Stream(t, f.ctx, f.origin, f.editor)
	if !<-released {
		t.Fatal("missing overlap")
	}
	replacement.close(t)
	first.close(t)
	for range 4 {
		openTEST023Stream(t, f.ctx, f.origin, f.editor).close(t)
	}
	store := &postgresRealtimeLeaseCoordinator{db: f.db}
	peer := &postgresRealtimeLeaseCoordinator{db: f.db}
	ctx, cancel := context.WithTimeout(f.ctx, 5*time.Second)
	defer cancel()
	for i, expected := range []bool{true, true, false} {
		got, err := store.Acquire(ctx, fmt.Sprint("expired-", i), f.userIDs[f.editor], "isolated-session")
		if err != nil || got != expected {
			t.Fatal(i, got, err)
		}
	}
	f.execProject(t, "update realtime_connection_leases set expires_at=clock_timestamp()-interval '1 second' where lease_id='expired-0'")
	if ok, err := peer.Acquire(ctx, "replacement", f.userIDs[f.editor], "isolated-session"); err != nil || !ok {
		t.Fatal(ok, err)
	}
	store.Release("expired-0")
	if ok, err := peer.Acquire(ctx, "excess", f.userIDs[f.editor], "isolated-session"); err != nil || ok {
		t.Fatal(ok, err)
	}
}

func TestWaveTwoAdminLifecycleAndFavoriteReadIntegration(t *testing.T) {
	f := submissionFixture(t)
	protectSubmissions(t, &f)
	var days atomic.Int32
	days.Store(21)
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !r.URL.Query().Has("lifecycle") {
			if servePrivateBucketProbe(w, r) {
				return
			}
			w.WriteHeader(403)
			return
		}
		w.Header().Set("Content-Type", "application/xml")
		fmt.Fprintf(w, "<LifecycleConfiguration><Rule><Status>Enabled</Status><Prefix></Prefix><AbortMultipartUpload><Days>%d</Days></AbortMultipartUpload></Rule></LifecycleConfiguration>", days.Load())
	}))
	defer provider.Close()
	const path = "/api/v1/admin/config/oss"
	original := f.server.ossConfigFromSettings(f.ctx)
	cfg := original
	cfg.EditRevision = ossEditRevision(original)
	cfg.Endpoint = provider.URL
	cfg.PublicEndpoint = provider.URL
	cfg.AccessKeySecret = "secret-marker"
	raw := f.require(t, f.editor, "PUT", path, cfg, 503)
	if !bytes.Contains(raw, []byte(`"reason":"days"`)) || bytes.Contains(raw, []byte("secret-marker")) || f.server.ossConfigFromSettings(f.ctx).revision != original.revision {
		t.Fatalf("failed save: %s", raw)
	}
	days.Store(3)
	if body := f.require(t, f.editor, "PUT", path, cfg, 200); bytes.Contains(body, []byte("secret-marker")) || f.server.ossConfigFromSettings(f.ctx).Endpoint != provider.URL {
		t.Fatal("unexpected saved configuration")
	}
	f.require(t, f.editor, "PUT", path, cfg, 409)
	const summary = "/api/v1/users/me/favorites/summary"
	query := favoriteMembershipSummaryRequest{EntityType: "mod", EntityPublicIDs: []string{f.modCode}}
	f.require(t, "", "POST", summary, query, 401)
	for range 12 {
		f.require(t, f.denied, "POST", summary, query, 200)
	}
	query.EntityPublicIDs = make([]string, 101)
	f.require(t, f.denied, "POST", summary, query, 400)
	// This fresh user's three favorite writes must still reach the handler.
	for range 3 {
		f.require(t, f.denied, "PUT", "/api/v1/users/me/favorites", map[string]any{"invalid": 1}, 400)
	}
	f.require(t, f.denied, "PUT", "/api/v1/users/me/favorites", map[string]any{"invalid": 1}, 429)
}

func TestWaveTwoImportOutcomesIntegration(t *testing.T) {
	f := submissionFixture(t)
	var calls atomic.Int32
	sample := projectIconSamples(t)["alpha.webp"]
	projectTestProvider(t, func(req *http.Request) (*http.Response, error) {
		if req.URL.Host != "cdn.modrinth.com" {
			t.Errorf("followed untrusted host %s", req.URL.Host)
			return nil, errors.New("unexpected host")
		}
		calls.Add(1)
		res := &http.Response{Request: req, StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(sample))}
		switch req.URL.Path {
		case "/redirect":
			res.StatusCode = 302
			res.Header.Set("Location", "https://127.0.0.1/private")
		case "/large":
			res.Body = io.NopCloser(bytes.NewReader(make([]byte, maxExternalModIconBytes+1)))
		case "/corrupt":
			res.Body = io.NopCloser(strings.NewReader("not an image"))
		case "/missing":
			res.StatusCode = 404
		case "/offline":
			return nil, errors.New("secret-marker")
		}
		return res, nil
	})
	check := func(path string, body any, status int, want, stage string) {
		t.Helper()
		data := f.require(t, f.editor, "POST", path, body, status)
		var reply struct {
			Code    string
			Details struct {
				Stage         string
				Fields        []string
				CanRemoveIcon bool
			}
		}
		if json.Unmarshal(data, &reply) != nil || reply.Code != want || reply.Details.Stage != stage || !reply.Details.CanRemoveIcon || len(reply.Details.Fields) != 1 || reply.Details.Fields[0] != "iconUrl" || bytes.Contains(data, []byte("secret-marker")) {
			t.Fatalf("%s want %s/%s received %.450s", path, want, stage, data)
		}
	}
	mod := importedMod("blocked-machine")
	for _, tc := range []struct{ url, stage string }{
		{"https://cdn.modrinth.com.evil.test/a", "url"},
		{"https://cdn.modrinth.com/redirect", "redirect"},
		{"https://cdn.modrinth.com/large", "size"},
		{"https://cdn.modrinth.com/corrupt", "decode"},
	} {
		mod.IconURL = tc.url
		check("/api/v1/mods", mod, 422, "PROJECT_IMAGE_INVALID", tc.stage)
	}
	if calls.Load() != 3 {
		t.Fatalf("requests %d", calls.Load())
	}
	mod.IconURL = "https://cdn.modrinth.com/offline"
	check("/api/v1/mods", mod, 502, "PROJECT_IMAGE_FETCH_FAILED", "request")
	pack := bug029ValidModpackRequest()
	pack.PackType, pack.PackagingMethod, pack.SubmissionMethod = "native", "other", "modrinth"
	forms := func(url string, status int, code, stage string) {
		pack.IconURL = url
		check("/api/v1/modpacks", pack, status, code, stage)
		for _, kind := range simpleProjectTypeValues() {
			draft := projectCreationTestSnapshot(kind, "failed-"+stringsForSiteID(kind), simpleProjectImportProvider(kind))
			draft.IconURL = url
			check("/api/v1/content-projects/"+kind, draft, status, code, stage)
		}
	}
	forms("https://cdn.modrinth.com/missing", 502, "PROJECT_IMAGE_FETCH_FAILED", "response")
	draft := projectCreationTestSnapshot("plugin", "adopt-plugin", "modrinth")
	draft.IconURL = projectTestCDN
	f.require(t, f.editor, "POST", "/api/v1/content-projects/plugin", draft, 201)
	var adopted bool
	err := f.db.QueryRow(f.ctx, `select exists(select from simple_projects p join oss_files f on p.icon_url='https://storage.example.test/'||f.object_key where p.slug='adopt-plugin' and f.source='plugin_metadata_import' and not exists(select from oss_object_deletion_outbox o where o.oss_file_id=f.id))`).Scan(&adopted)
	if err != nil || !adopted {
		t.Fatal("simple project mirror was not adopted", err)
	}
	cfg := f.server.ossConfigFromSettings(f.ctx)
	save := func() {
		raw, err := f.server.sealSystemSetting(cfg)
		if err != nil {
			t.Fatal(err)
		}
		f.execProject(t, "update system_settings set value=$1::jsonb where key='oss.aliyun'", raw)
	}
	cfg.Enabled = false
	save()
	before := calls.Load()
	forms(projectTestCDN, 422, "PROJECT_IMAGE_STORAGE_DISABLED", "disabled")
	if calls.Load() != before {
		t.Fatal("fetched with storage disabled")
	}
	pack.IconURL = ""
	f.require(t, f.editor, "POST", "/api/v1/modpacks", pack, 201)
	pack.SiteID, pack.SubmissionMethod = "manual-pack", "manual"
	f.require(t, f.editor, "POST", "/api/v1/modpacks", pack, 201)
	unavailable := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(403) }))
	defer unavailable.Close()
	cfg.Enabled = true
	cfg.Endpoint = unavailable.URL
	save()
	mod.IconURL = projectTestCDN
	check("/api/v1/mods", mod, 503, "PROJECT_IMAGE_STORAGE_UNAVAILABLE", "store")
	f.execProject(t, "update system_settings set value='null'::jsonb where key='oss.aliyun'")
	check("/api/v1/mods", mod, 503, "PROJECT_IMAGE_STORAGE_UNAVAILABLE", "configuration")
	if raw := f.require(t, f.editor, "POST", "/api/v1/users/me/oss/uploads/presign", map[string]any{}, 503); !bytes.Contains(raw, []byte("OSS_STORAGE_UNAVAILABLE")) {
		t.Fatal(string(raw))
	}
}

func TestWaveTwoMissingPUTIntegration(t *testing.T) {
	f := submissionFixture(t)
	const base = "/api/v1/users/me/oss/uploads/"
	data := projectIconSamples(t)["crop.png"]
	req := test016UploadBody("blocked.png", data)
	req.Source, req.Category, req.ContentType = "mod_icon:draft", "mod_icon:draft", "image/png"
	issue := f.require(t, f.editor, "POST", base+"presign", req, 200)
	complete := decodeTEST022Data[ossCompleteUploadRequest](t, issue)
	raw := f.require(t, f.editor, "POST", base+"complete", complete, 409)
	if !bytes.Contains(raw, []byte("OSS_UPLOAD_OBJECT_MISSING")) || !bytes.Contains(raw, []byte("reupload")) {
		t.Fatal(string(raw))
	}
	var state string
	if err := f.db.QueryRow(f.ctx, "select state from oss_upload_intents where object_key=$1", complete.ObjectKey).Scan(&state); err != nil || state != "issued" {
		t.Fatal(state, err)
	}
}

func TestWaveTwoRoleAdminAndReceiptIntegration(t *testing.T) {
	f := submissionFixture(t)
	mod := importedMod("role-admin")
	mod.IconURL = ""
	const path = "/api/v1/mods"
	f.require(t, f.denied, "POST", path, mod, 403)
	// Grant only the wildcard via a role. This user has no direct create grant.
	f.execProject(t, `insert into roles(code,name,description,weight) values('submission_admin','Role admin','Integration',100)`)
	f.execProject(t, `insert into role_permissions(role_id,permission_id,allow) select r.id,p.id,true from roles r,permissions p where r.code='submission_admin' and p.code='admin.*'`)
	f.execProject(t, `insert into user_role_bindings(user_id,role_id,source,source_key) select $1,id,'manual','' from roles where code='submission_admin'`, f.userIDs[f.denied])
	pack := bug029ValidModpackRequest()
	pack.PackType, pack.PackagingMethod, pack.SubmissionMethod = "native", "other", "manual"
	draft := projectCreationTestSnapshot("plugin", "role-plugin", "manual")
	for _, tc := range []struct {
		path string
		body any
	}{
		{path, mod}, {"/api/v1/modpacks", pack}, {"/api/v1/content-projects/plugin", draft},
	} {
		var revision string
		for _, want := range []int{201, 200} {
			status, body := postTestProject(f, f.denied, tc.path, tc.body, "shared-by-kind", "")
			var reply struct {
				Data struct {
					ReviewStatus, SubmissionRevisionID string
					Replayed                           bool
				}
			}
			if status != want || json.Unmarshal(body, &reply) != nil || reply.Data.ReviewStatus != "approved" || reply.Data.SubmissionRevisionID == "" || reply.Data.Replayed != (want == 200) || want == 200 && reply.Data.SubmissionRevisionID != revision {
				t.Fatalf("path %s status %d want %d %.500s", tc.path, status, want, body)
			}
			revision = reply.Data.SubmissionRevisionID
		}
	}
	f.execProject(t, `delete from user_role_bindings where user_id=$1 and role_id=(select id from roles where code='submission_admin')`, f.userIDs[f.denied])
	if status, body := postTestProject(f, f.denied, path, mod, "shared-by-kind", ""); status != 403 || !bytes.Contains(body, []byte("PROJECT_CREATE_FORBIDDEN")) {
		t.Fatalf("replay after revocation returned %d %.300s", status, body)
	}
}
