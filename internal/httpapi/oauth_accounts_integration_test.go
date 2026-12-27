package httpapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"mcmods-cn-backend/internal/security"
)

const (
	oauthMePath       = "/api/v1/users/me/oauth-identities"
	oauthGitHubPath   = "/api/v1/auth/oauth/github/"
	oauthSettingsPath = "/user?section=settings"
)

type oauthAccountFixture struct {
	test013Fixture
	server        *Server
	cfg           oauthConfigPayload
	exchanges     atomic.Int32
	beforeProfile func()
}

func newOAuthAccountFixture(t *testing.T) *oauthAccountFixture {
	t.Helper()
	base := newTEST013Fixture(t)
	f := &oauthAccountFixture{test013Fixture: base, server: base.origin.Config.Handler.(*Server)}
	f.cfg.Providers = make(map[string]oauthProviderConfig)
	for provider := range supportedOAuthProviders {
		f.cfg.Providers[provider] = oauthProviderConfig{
			Enabled: provider != "qq", ClientID: "client-" + provider, ClientSecret: "synthetic-secret",
			RedirectURI: "https://site.example/api/v1/auth/oauth/" + provider + "/callback",
		}
	}
	f.saveConfig(t)
	oldClient := oauthHTTPClient
	t.Cleanup(func() { oauthHTTPClient = oldClient })
	// Only these two pinned requests are allowed. In particular the authenticated
	// link cannot use GitHub's optional email lookup to select a local account.
	oauthHTTPClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		var body string
		switch r.URL.Host + r.URL.Path {
		case "github.com/login/oauth/access_token":
			f.exchanges.Add(1)
			if r.Method != "POST" || r.FormValue("client_id") != "client-github" || r.FormValue("client_secret") != "synthetic-secret" ||
				r.FormValue("redirect_uri") != "https://site.example/api/v1/auth/oauth/github/callback" {
				return nil, errors.New("invalid fixture code exchange")
			}
			switch r.FormValue("code") {
			case "first", "second":
				body = fmt.Sprintf(`{"access_token":"fixture-%s","scope":"read:user user:email"}`, r.FormValue("code"))
			default:
				body = `{"error":"failed","error_description":"sensitive-provider-error"}`
			}
		case "api.github.com/user":
			if f.beforeProfile != nil {
				f.beforeProfile()
			}
			switch r.Header.Get("Authorization") {
			case "Bearer fixture-first":
				body = `{"id":73148621,"login":"Fern","avatar_url":"https://private.example/image"}`
			case "Bearer fixture-second":
				body = `{"id":73148622,"login":"Maple"}`
			default:
				return nil, errors.New("invalid fixture token")
			}
		default:
			return nil, errors.New("unexpected OAuth fixture request")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header), Request: r}, nil
	})}
	return f
}

func (f *oauthAccountFixture) saveConfig(t *testing.T) {
	t.Helper()
	raw, err := f.server.sealSystemSetting(f.cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.db.Exec(f.ctx, `insert into system_settings(key,value) values('auth.oauth',$1::jsonb)
		on conflict(key) do update set value=excluded.value`, raw); err != nil {
		t.Fatal(err)
	}
}

func (f *oauthAccountFixture) newSession(t *testing.T, id int64) string {
	t.Helper()
	var user loginAccount
	if err := f.db.QueryRow(f.ctx, `select id,public_id,auth_version from users where id=$1`, id).Scan(&user.ID, &user.PublicID, &user.authVersion); err != nil {
		t.Fatal(err)
	}
	session, err := f.server.issueToken(f.ctx, f.db, user)
	if err != nil {
		t.Fatal(err)
	}
	f.userIDs[session.token] = id
	return session.token
}

// Exercise the mounted server, including cookie auth, origin and session checks.
// A recorder lets us examine the redirect without following it to a provider.
func (f *oauthAccountFixture) request(token, method, path string, state *http.Cookie, origin string) *httptest.ResponseRecorder {
	req := httptest.NewRequestWithContext(f.ctx, method, path, nil)
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	if token != "" {
		req.AddCookie(&http.Cookie{Name: authSessionCookieName, Value: token})
	}
	if state != nil {
		req.AddCookie(state)
	}
	w := httptest.NewRecorder()
	f.server.ServeHTTP(w, req)
	return w
}

type bindAttempt struct {
	state  string
	cookie *http.Cookie
}

func (f *oauthAccountFixture) start(t *testing.T, token string) bindAttempt {
	t.Helper()
	out := f.request(token, "GET", oauthGitHubPath+"start?intent=bind&next="+url.QueryEscape(oauthSettingsPath), nil, "")
	target, err := url.Parse(out.Header().Get("Location"))
	if err != nil || out.Code != 302 || target.Scheme != "https" || target.Host != "github.com" || target.Query().Get("client_id") != "client-github" {
		t.Fatalf("start status=%d: %s %v", out.Code, out.Body, err)
	}
	state := target.Query().Get("state")
	cookies := out.Result().Cookies()
	if len(state) != 32 || len(cookies) != 1 || cookies[0].Name != oauthStateCookie(state) || !cookies[0].HttpOnly ||
		cookies[0].SameSite != http.SameSiteLaxMode || cookies[0].MaxAge != 600 || !strings.Contains(out.Header().Get("Cache-Control"), "no-store") {
		t.Fatal("bind start did not issue a private per-flow cookie")
	}
	var matches bool
	if err := f.db.QueryRow(f.ctx, `select provider='github' and client_id='client-github' and browser_hash=$2 and next_path=$3
		and profile->>'intent'='bind' and (profile->>'user_id')::bigint=$4 and length(profile->>'session_hash')=64
		and expires_at>now() from oauth_flows where flow_hash=$1`, proofDigest(state), proofDigest(cookies[0].Value), oauthSettingsPath, f.userIDs[token]).Scan(&matches); err != nil || !matches {
		t.Fatalf("wrong persisted bind intent: %v", err)
	}
	return bindAttempt{state, cookies[0]}
}

func (f *oauthAccountFixture) callback(token string, attempt bindAttempt, code string) *httptest.ResponseRecorder {
	// Attempt to override the operation and destination using the untrusted callback.
	path := oauthGitHubPath + "callback?state=" + attempt.state + "&code=" + code + "&intent=login&next=%2Fwrong"
	return f.request(token, "GET", path, attempt.cookie, "")
}

func (f *oauthAccountFixture) result(t *testing.T, out *httptest.ResponseRecorder) string {
	t.Helper()
	target, err := url.Parse(out.Header().Get("Location"))
	if err != nil || out.Code != 302 || target.Scheme+"://"+target.Host != f.server.cfg.FrontendOrigin || target.Path != "/user" ||
		target.Query().Get("section") != "settings" || len(target.Query()) != 2 || !strings.Contains(out.Header().Get("Cache-Control"), "no-store") {
		t.Fatalf("unexpected callback status=%d location=%v body=%s", out.Code, target, out.Body)
	}
	cookies := out.Result().Cookies()
	if len(cookies) != 1 || !strings.HasPrefix(cookies[0].Name, "mcmods_oauth_state_") || cookies[0].MaxAge >= 0 {
		t.Fatal("bind callback must only clear the state cookie")
	}
	if reason := target.Query().Get("oauth_bind_error"); reason != "" {
		return reason
	}
	if target.Query().Get("oauth_bound") != "github" {
		t.Fatalf("missing bind result: %s", target)
	}
	return "success"
}

func (f *oauthAccountFixture) list(t *testing.T, token string) oauthIdentityList {
	t.Helper()
	out := f.request(token, "GET", oauthMePath, nil, "")
	if out.Code != 200 || !strings.Contains(out.Header().Get("Cache-Control"), "no-store") {
		t.Fatalf("list status=%d body=%s", out.Code, out.Body)
	}
	for _, secret := range []string{"synthetic-secret", "client-github", "73148621", "private.example", "@", "password_hash", "user_id", "access_token", "union:"} {
		if strings.Contains(out.Body.String(), secret) {
			t.Fatal("account summary leaked private data")
		}
	}
	return decodeTEST022Data[oauthIdentityList](t, out.Body.Bytes())
}

func requireOAuthFailure(t *testing.T, out *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	var response apiResponse
	if out.Code != status || json.Unmarshal(out.Body.Bytes(), &response) != nil || response.Code != code || response.Data != nil {
		t.Fatalf("expected %d %s, got %d %s", status, code, out.Code, out.Body)
	}
}

func TestOAuthSelfServiceBindingIntegration(t *testing.T) {
	f := newOAuthAccountFixture(t)
	for _, path := range []string{oauthMePath, oauthGitHubPath + "start?intent=bind"} {
		requireOAuthFailure(t, f.request("", "GET", path, nil, ""), 401, "HTTP_401")
	}
	requireOAuthFailure(t, f.request("", "DELETE", oauthMePath+"/github", nil, ""), 401, "HTTP_401")
	requireOAuthFailure(t, f.request(f.editor, "GET", oauthGitHubPath+"start?intent=bind", nil, "https://untrusted.example"), 403, "HTTP_403")
	requireOAuthFailure(t, f.request(f.editor, "GET", oauthGitHubPath+"start?intent=bind&next=//untrusted.example", nil, ""), 400, "HTTP_400")
	requireOAuthFailure(t, f.request(f.editor, "GET", "/api/v1/auth/oauth/qq/start?intent=bind", nil, ""), 503, "HTTP_503")
	initial := f.list(t, f.editor)
	if initial.HasPassword || len(initial.Providers) != 4 {
		t.Fatalf("initial %+v", initial)
	}
	for i, provider := range []string{"github", "google", "qq", "wechat"} {
		item := initial.Providers[i]
		if item.Provider != provider || item.DisplayName != supportedOAuthProviders[provider] || item.Enabled != (provider != "qq") ||
			item.Bound || item.CanUnbind || item.BoundAt != nil || item.ExternalDisplayName != "" {
			t.Fatalf("provider %s: %+v", provider, item)
		}
	}
	var users, sessions int
	if err := f.db.QueryRow(f.ctx, `select (select count(*) from users),(select count(*) from auth_sessions)`).Scan(&users, &sessions); err != nil {
		t.Fatal(err)
	}
	first := f.start(t, f.editor)
	if got := f.result(t, f.callback(f.editor, first, "first")); got != "success" {
		t.Fatal(got)
	}
	requireOAuthFailure(t, f.callback(f.editor, first, "first"), 400, "OAUTH_STATE")
	bound := f.list(t, f.editor).Providers[0]
	if !bound.Bound || bound.BoundAt == nil || bound.BoundAt.IsZero() || bound.CanUnbind || bound.ExternalDisplayName != "Fern" {
		t.Fatalf("bound github: %+v", bound)
	}
	for _, tc := range []struct{ token, code, want string }{
		{f.editor, "first", "success"}, {f.otherEditor, "first", "already_bound_other"}, {f.editor, "second", "provider_already_bound"},
	} {
		if got := f.result(t, f.callback(tc.token, f.start(t, tc.token), tc.code)); got != tc.want {
			t.Fatalf("bind result %s, expected %s", got, tc.want)
		}
	}
	if f.list(t, f.otherEditor).Providers[0].Bound {
		t.Fatal("identity transferred to a different user")
	}
	requireOAuthFailure(t, f.request(f.editor, "DELETE", oauthMePath+"/github", nil, ""), 403, "HTTP_403")
	requireOAuthFailure(t, f.request(f.editor, "DELETE", oauthMePath+"/github", nil, f.server.cfg.FrontendOrigin), 409, "CANNOT_UNBIND_LAST_LOGIN_METHOD")
	var intact bool
	if err := f.db.QueryRow(f.ctx, `select (select count(*) from users)=$1 and (select count(*) from auth_sessions)=$2
		and (select count(*) from oauth_accounts)=1 and (select count(*) from oauth_flows)=0
		and exists(select from oauth_accounts where user_id=$3 and provider='github' and provider_user_id='73148621' and created_at=$4)
		and (select count(*) from audit_events where actor_id=$3 and action='oauth.bind' and metadata='{"provider":"github"}')=1`,
		users, sessions, f.userIDs[f.editor], bound.BoundAt).Scan(&intact); err != nil || !intact {
		t.Fatalf("idempotence, ownership or session isolation failed: %v", err)
	}
	hash, err := security.HashPassword("new-local-password")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.Exec(f.ctx, `update users set password_hash=$2 where id=$1`, f.userIDs[f.editor], hash); err != nil {
		t.Fatal(err)
	}
	// A password change revokes old sessions through the production trigger.
	token := f.newSession(t, f.userIDs[f.editor])
	if list := f.list(t, token); !list.HasPassword || !list.Providers[0].CanUnbind {
		t.Fatalf("local password not recognized: %+v", list)
	}
	raw := f.require(t, token, "DELETE", oauthMePath+"/github", nil, 200)
	list := decodeTEST022Data[oauthIdentityList](t, raw)
	if !list.HasPassword || list.Providers[0].Bound || list.Providers[0].BoundAt != nil || f.list(t, token).Providers[0].Bound {
		t.Fatal("password-backed unbind failed")
	}
	requireOAuthFailure(t, f.request(token, "DELETE", oauthMePath+"/github", nil, f.server.cfg.FrontendOrigin), 404, "OAUTH_NOT_BOUND")
	requireOAuthFailure(t, f.request(token, "DELETE", oauthMePath+"/unknown", nil, f.server.cfg.FrontendOrigin), 404, "OAUTH_PROVIDER_UNKNOWN")
}

func TestOAuthBindStateIsolationIntegration(t *testing.T) {
	f := newOAuthAccountFixture(t)
	attempt := f.start(t, f.editor)
	requireOAuthFailure(t, f.callback(f.editor, bindAttempt{state: attempt.state}, "first"), 400, "OAUTH_STATE")
	wrong := *attempt.cookie
	wrong.Value = "wrong-browser"
	requireOAuthFailure(t, f.callback(f.editor, bindAttempt{attempt.state, &wrong}, "first"), 400, "OAUTH_STATE")
	wrongProvider := f.request(f.editor, "GET", "/api/v1/auth/oauth/google/callback?state="+attempt.state+"&code=first", attempt.cookie, "")
	requireOAuthFailure(t, wrongProvider, 400, "OAUTH_STATE")
	requireOAuthFailure(t, f.callback(f.editor, attempt, "first&code=second"), 400, "OAUTH_STATE")
	requireOAuthFailure(t, f.callback(f.editor, attempt, "first&state="+attempt.state), 400, "OAUTH_STATE")
	// A valid state and cookie cannot be used as a post-login choice.
	req := httptest.NewRequestWithContext(f.ctx, "POST", oauthGitHubPath+"create", strings.NewReader(`{"flow":"`+attempt.state+`"}`))
	req.AddCookie(attempt.cookie)
	req.Header.Set("Content-Type", "application/json")
	choice := httptest.NewRecorder()
	f.server.ServeHTTP(choice, req)
	requireOAuthFailure(t, choice, 400, "OAUTH_STATE")
	if got := f.result(t, f.callback(f.otherEditor, attempt, "first")); got != "session" {
		t.Fatalf("wrong-user result %s", got)
	}
	requireOAuthFailure(t, f.callback(f.editor, attempt, "first"), 400, "OAUTH_STATE")
	noSession := f.start(t, f.editor)
	requireOAuthFailure(t, f.callback("", noSession, "first"), 401, "HTTP_401")
	requireOAuthFailure(t, f.callback(f.editor, noSession, "first"), 400, "OAUTH_STATE")
	anotherSession := f.newSession(t, f.userIDs[f.editor])
	if got := f.result(t, f.callback(anotherSession, f.start(t, f.editor), "first")); got != "session" {
		t.Fatalf("session switch allowed: %s", got)
	}
	expired := f.start(t, f.editor)
	if _, err := f.db.Exec(f.ctx, `update oauth_flows set expires_at=now()-interval '1 second' where flow_hash=$1`, proofDigest(expired.state)); err != nil {
		t.Fatal(err)
	}
	requireOAuthFailure(t, f.callback(f.editor, expired, "first"), 400, "OAUTH_STATE")
	cancel := f.start(t, f.editor)
	if got := f.result(t, f.callback(f.editor, cancel, "&error=access_denied")); got != "cancelled" {
		t.Fatalf("cancellation: %s", got)
	}
	requireOAuthFailure(t, f.callback(f.editor, cancel, "first"), 400, "OAUTH_STATE")
	changed := f.start(t, f.editor)
	github := f.cfg.Providers["github"]
	changedConfig := github
	changedConfig.ClientID = "changed-client"
	f.cfg.Providers["github"] = changedConfig
	f.saveConfig(t)
	requireOAuthFailure(t, f.callback(f.editor, changed, "first"), 400, "OAUTH_STATE")
	changedConfig = github
	changedConfig.Enabled = false
	f.cfg.Providers["github"] = changedConfig
	f.saveConfig(t)
	requireOAuthFailure(t, f.callback(f.editor, changed, "first"), 503, "HTTP_503")
	if f.exchanges.Load() != 0 {
		t.Fatal("an invalid flow reached the provider")
	}
	f.cfg.Providers["github"] = github
	f.saveConfig(t)
	if got := f.result(t, f.callback(f.editor, f.start(t, f.editor), "failed")); got != "provider" {
		t.Fatalf("provider failure: %s", got)
	}
	// Simulate an admin disabling the provider during the exchange.
	f.beforeProfile = func() {
		f.cfg.Providers["github"] = changedConfig
		f.saveConfig(t)
	}
	if got := f.result(t, f.callback(f.editor, f.start(t, f.editor), "first")); got != "unavailable" {
		t.Fatalf("configuration changed during exchange: %s", got)
	}
	f.cfg.Providers["github"] = github
	f.saveConfig(t)
	f.beforeProfile = func() {
		if _, err := f.db.Exec(f.ctx, `update auth_sessions set revoked_at=now() where user_id=$1`, f.userIDs[f.editor]); err != nil {
			t.Fatal(err)
		}
	}
	if got := f.result(t, f.callback(f.editor, f.start(t, f.editor), "first")); got != "session" {
		t.Fatalf("revocation during exchange: %s", got)
	}
	var clean bool
	if err := f.db.QueryRow(f.ctx, `select not exists(select from oauth_accounts) and not exists(select from audit_events where action='oauth.bind')`).Scan(&clean); err != nil || !clean {
		t.Fatalf("failed binds wrote account data: %v", err)
	}
}

func TestOAuthUnbindWeChatAndDisabledProvidersIntegration(t *testing.T) {
	f := newOAuthAccountFixture(t)
	id := f.userIDs[f.editor]
	if _, err := f.db.Exec(f.ctx, `update users set password_hash='oauth-login-disabled' where id=$1`, id); err != nil {
		t.Fatal(err)
	}
	token := f.newSession(t, id)
	claims, err := security.ParseToken(f.server.cfg.JWTSecret, token)
	if err != nil {
		t.Fatal(err)
	}
	claims.Subject = id
	cfg := f.cfg.Providers["wechat"]
	profile := oauthProviderProfile{Provider: "wechat", ProviderUserID: proofDigest(cfg.ClientID) + ":open", UnionID: "union-secret"}
	link := &oauthLink{claims: claims, config: cfg}
	if _, err := f.server.bindOAuth(f.ctx, profile, clientLocation{}, link, false); err != nil {
		t.Fatal(err)
	}
	other, err := security.ParseToken(f.server.cfg.JWTSecret, f.otherEditor)
	if err != nil {
		t.Fatal(err)
	}
	other.Subject = f.userIDs[f.otherEditor]
	alias := profile
	alias.ProviderUserID += "-different"
	if _, err := f.server.bindOAuth(f.ctx, alias, clientLocation{}, &oauthLink{claims: other, config: cfg}, false); !errors.Is(err, errOAuthConflict) {
		t.Fatalf("WeChat union alias transferred: %v", err)
	}
	if _, err := f.db.Exec(f.ctx, `insert into oauth_accounts(user_id,provider,provider_user_id) values
		($1,'qq','disabled-qq'),($1,'custom','unsupported'),($1,'wechat','legacy-open'),($2,'github','other-owner')`, id, other.Subject); err != nil {
		t.Fatal(err)
	}
	list := f.list(t, token)
	if list.HasPassword || list.Providers[3].CanUnbind || !list.Providers[2].CanUnbind || !list.Providers[2].Bound || list.Providers[2].Enabled {
		t.Fatalf("invalid fallback methods: %+v", list)
	}
	origin := f.server.cfg.FrontendOrigin
	requireOAuthFailure(t, f.request(token, "DELETE", oauthMePath+"/wechat", nil, origin), 409, "CANNOT_UNBIND_LAST_LOGIN_METHOD")
	if _, err := f.db.Exec(f.ctx, `insert into oauth_accounts(user_id,provider,provider_user_id) values ($1,'google','verified-google')`, id); err != nil {
		t.Fatal(err)
	}
	if !f.list(t, token).Providers[3].CanUnbind {
		t.Fatal("a second enabled login method should permit unbinding")
	}
	out := f.request(token, "DELETE", oauthMePath+"/wechat", nil, origin)
	if out.Code != 200 {
		t.Fatalf("WeChat unbind: %d %s", out.Code, out.Body)
	}
	updated := decodeTEST022Data[oauthIdentityList](t, out.Body.Bytes())
	if updated.Providers[3].Bound || !updated.Providers[1].Bound || updated.Providers[1].CanUnbind {
		t.Fatalf("incorrect replacement list: %+v", updated)
	}
	var clean bool
	if err := f.db.QueryRow(f.ctx, `select not exists(select from wechat_identities where user_id=$1)
		and not exists(select from oauth_accounts where user_id=$1 and provider='wechat')
		and exists(select from oauth_accounts where user_id=$2 and provider='github')
		and (select count(*) from audit_events where actor_id=$1 and action='oauth.unbind' and metadata='{"provider":"wechat"}')=1`,
		id, other.Subject).Scan(&clean); err != nil || !clean {
		t.Fatalf("WeChat aliases, audit or isolation: %v", err)
	}
	// Neither app-scoped nor union alias may continue to authorize the old user.
	if _, err := f.server.bindOAuth(f.ctx, profile, clientLocation{}, nil, false); !errors.Is(err, errOAuthChoice) {
		t.Fatalf("unlinked identity still resolved: %v", err)
	}
}

func TestOAuthConcurrentBindsAndLastMethodIntegration(t *testing.T) {
	f := newOAuthAccountFixture(t)
	// Race two different subjects for the same user's provider. Then race two
	// users for a single subject. Each round must have precisely one winner.
	for i, tc := range []struct {
		tokens, codes [2]string
		conflict      string
	}{
		{[2]string{f.editor, f.editor}, [2]string{"first", "second"}, "provider_already_bound"},
		{[2]string{f.editor, f.otherEditor}, [2]string{"first", "first"}, "already_bound_other"},
	} {
		attempts := [2]bindAttempt{f.start(t, tc.tokens[0]), f.start(t, tc.tokens[1])}
		start := make(chan struct{})
		results := make(chan *httptest.ResponseRecorder, 2)
		for j := range attempts {
			go func() {
				<-start
				results <- f.callback(tc.tokens[j], attempts[j], tc.codes[j])
			}()
		}
		close(start)
		first, second := <-results, <-results
		got := map[string]int{}
		got[f.result(t, first)]++
		got[f.result(t, second)]++
		if got["success"] != 1 || got[tc.conflict] != 1 {
			t.Fatalf("bind race: %v", got)
		}
		var count int
		if err := f.db.QueryRow(f.ctx, `select count(*) from oauth_accounts where provider='github'`).Scan(&count); err != nil || count != 1 {
			t.Fatalf("bindings=%d err=%v", count, err)
		}
		if i == 0 {
			if _, err := f.db.Exec(f.ctx, `delete from oauth_accounts where provider='github'`); err != nil {
				t.Fatal(err)
			}
		}
	}
	var owner int64
	if err := f.db.QueryRow(f.ctx, `select user_id from oauth_accounts where provider='github'`).Scan(&owner); err != nil {
		t.Fatal(err)
	}
	token := f.editor
	if owner != f.userIDs[token] {
		token = f.otherEditor
	}
	if _, err := f.db.Exec(f.ctx, `insert into oauth_accounts(user_id,provider,provider_user_id) values ($1,'google','other-method')`, owner); err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	results := make(chan *httptest.ResponseRecorder, 2)
	for _, provider := range []string{"github", "google"} {
		go func() {
			<-start
			results <- f.request(token, "DELETE", oauthMePath+"/"+provider, nil, f.server.cfg.FrontendOrigin)
		}()
	}
	close(start)
	success, failure := <-results, <-results
	if success.Code != 200 {
		success, failure = failure, success
	}
	requireOAuthFailure(t, failure, 409, "CANNOT_UNBIND_LAST_LOGIN_METHOD")
	remaining := f.list(t, token)
	if success.Code != 200 || remaining.Providers[0].Bound == remaining.Providers[1].Bound ||
		remaining.Providers[0].CanUnbind || remaining.Providers[1].CanUnbind {
		t.Fatalf("concurrent unbind left unsafe login state: %+v", remaining)
	}
}

func TestOAuthBindingTransactionsAndLoginIntegration(t *testing.T) {
	f := newOAuthAccountFixture(t)
	// A failed audit insert must roll back its binding or deletion.
	if _, err := f.db.Exec(f.ctx, `alter table audit_events add constraint reject_bind_test check(action<>'oauth.bind')`); err != nil {
		t.Fatal(err)
	}
	if got := f.result(t, f.callback(f.editor, f.start(t, f.editor), "first")); got != "unavailable" || f.list(t, f.editor).Providers[0].Bound {
		t.Fatalf("bind was not atomic: %s", got)
	}
	if _, err := f.db.Exec(f.ctx, `alter table audit_events drop constraint reject_bind_test,
		add constraint reject_unbind_test check(action<>'oauth.unbind')`); err != nil {
		t.Fatal(err)
	}
	if got := f.result(t, f.callback(f.editor, f.start(t, f.editor), "first")); got != "success" {
		t.Fatal(got)
	}
	// An explicit bind cannot switch targets via a provider-verified email.
	var otherEmail string
	if err := f.db.QueryRow(f.ctx, `select email from users where id=$1`, f.userIDs[f.otherEditor]).Scan(&otherEmail); err != nil {
		t.Fatal(err)
	}
	claims, err := security.ParseToken(f.server.cfg.JWTSecret, f.editor)
	if err != nil {
		t.Fatal(err)
	}
	claims.Subject = f.userIDs[f.editor]
	profile := oauthProviderProfile{Provider: "google", ProviderUserID: "stable-google", Email: otherEmail, EmailVerified: true}
	user, err := f.server.bindOAuth(f.ctx, profile, clientLocation{}, &oauthLink{claims: claims, config: f.cfg.Providers["google"]}, false)
	if err != nil || user.ID != claims.Subject || f.list(t, f.otherEditor).Providers[1].Bound {
		t.Fatalf("email overrode the authenticated user: %v", err)
	}
	requireOAuthFailure(t, f.request(f.editor, "DELETE", oauthMePath+"/github", nil, f.server.cfg.FrontendOrigin), 503, "OAUTH_UNAVAILABLE")
	if !f.list(t, f.editor).Providers[0].Bound {
		t.Fatal("unlink survived a rolled-back audit write")
	}
	// An ordinary login uses the persisted subject. Callback parameters
	// cannot turn that login into a link to a different signed-in user.
	start := f.request("", "GET", oauthGitHubPath+"start?next=%2Fmods", nil, "")
	target, err := url.Parse(start.Header().Get("Location"))
	if err != nil || start.Code != 302 || len(start.Result().Cookies()) != 1 {
		t.Fatalf("ordinary login start: %d %v", start.Code, err)
	}
	callback := oauthGitHubPath + "callback?code=first&intent=bind&state=" + target.Query().Get("state")
	out := f.request(f.otherEditor, "GET", callback, start.Result().Cookies()[0], "")
	if out.Code != 302 || out.Header().Get("Location") != f.server.cfg.FrontendOrigin+"/login?oauth=success&next=%2Fmods" {
		t.Fatalf("unexpected ordinary login: %d %s", out.Code, out.Header().Get("Location"))
	}
	var loggedIn bool
	for _, c := range out.Result().Cookies() {
		if c.Name == authSessionCookieName {
			got, err := security.ParseToken(f.server.cfg.JWTSecret, c.Value)
			loggedIn = err == nil && got.PublicSubject == claims.PublicSubject && got.SessionID != claims.SessionID
		}
	}
	if !loggedIn || f.list(t, f.otherEditor).Providers[0].Bound {
		t.Fatal("ordinary OAuth login did not resolve the owner of the linked identity")
	}
}
