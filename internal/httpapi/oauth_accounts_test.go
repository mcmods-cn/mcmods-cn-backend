package httpapi

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"mcmods-cn-backend/internal/config"
)

func TestOAuthIdentityProjection(t *testing.T) {
	accounts := map[string]oauthAccount{"github": {usable: true}, "google": {usable: false}}
	if canUnbindOAuth("github", false, accounts) || !canUnbindOAuth("google", false, accounts) ||
		!canUnbindOAuth("github", true, accounts) || canUnbindOAuth("wechat", true, accounts) {
		t.Fatal("unbind decision counted a disabled, unbound or only provider")
	}
	const subject = "private-subject"
	for _, name := range []string{"", subject, "name@example.test", "bad\nname"} {
		if got := oauthDisplayName(name, subject); got == "" || got == name || strings.Contains(got, subject) {
			t.Errorf("unsafe account display for %q", name)
		}
	}
	if got := oauthDisplayName("  Normal  ", subject); got != "Normal" {
		t.Errorf("display name %q", got)
	}
}

func TestOAuthBindStartRequiresAuthentication(t *testing.T) {
	server := &Server{}
	for _, tc := range []struct {
		query  string
		status int
	}{
		{"intent=bind", 401}, {"intent=bind&intent=login", 400}, {"intent=unknown", 400},
		{"intent=bind&next=%2Fuser&next=%2Fother", 400},
	} {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/auth/oauth/github/start?"+tc.query, nil)
		out := httptest.NewRecorder()
		server.oauthStart(out, req)
		if out.Code != tc.status || len(out.Result().Cookies()) != 0 || out.Header().Get("Location") != "" {
			t.Fatalf("%q: status=%d", tc.query, out.Code)
		}
	}
}

func TestOAuthBindRedirectIsLocalAndUnambiguous(t *testing.T) {
	server := &Server{cfg: config.Config{FrontendOrigin: "https://site.example"}}
	for _, next := range []string{"", "//other.test", "https://other.test", "/%5Cevil", "/%2fother.test", "/%0d%0aevil",
		"/user?section=settings&oauth_bound=qq&oauth_bind_error=spoof#accounts"} {
		for _, reason := range []string{"", "cancelled"} {
			req := httptest.NewRequest(http.MethodGet, "/callback", nil)
			out := httptest.NewRecorder()
			server.oauthBindRedirect(out, req, next, "github", reason)
			target, err := url.Parse(out.Header().Get("Location"))
			if err != nil || out.Code != 302 || target.Scheme != "https" || target.Host != "site.example" ||
				target.Path != "/user" || target.Query().Get("section") != "settings" || len(target.Query()) != 2 {
				t.Fatalf("invalid bind destination %v: %v", target, err)
			}
			q := target.Query()
			if reason == "" && (q.Get("oauth_bound") != "github" || q.Has("oauth_bind_error")) ||
				reason != "" && (q.Get("oauth_bind_error") != reason || q.Has("oauth_bound")) ||
				strings.Contains(next, "#") && target.Fragment != "accounts" {
				t.Fatalf("invalid bind result %s", target)
			}
		}
	}
}

func TestOAuthProviderProfileBindingChecks(t *testing.T) {
	oldClient := oauthHTTPClient
	t.Cleanup(func() { oauthHTTPClient = oldClient })
	responses := map[string]string{
		"graph.qq.com/oauth2.0/token":               "access_token=synthetic",
		"graph.qq.com/oauth2.0/me":                  `callback({"client_id":"app","openid":"qq-subject"});`,
		"graph.qq.com/user/get_user_info":           `{"ret":0,"nickname":"QQ name"}`,
		"api.weixin.qq.com/sns/oauth2/access_token": `{"access_token":"synthetic","openid":"wx-open","unionid":"wx-union"}`,
		"api.weixin.qq.com/sns/userinfo":            `{"openid":"wx-open","nickname":"WeChat name"}`,
		"oauth2.googleapis.com/token":               `{"access_token":"synthetic"}`,
		"www.googleapis.com/oauth2/v3/userinfo":     `{"sub":"google-subject","name":"Google name","email":"private@example.test"}`,
	}
	oauthHTTPClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body, ok := responses[r.URL.Host+r.URL.Path]
		if !ok || r.URL.Scheme != "https" {
			return nil, errors.New("unexpected identity endpoint")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})}
	cfg := oauthProviderConfig{ClientID: "app"}
	s := &Server{}
	for _, tc := range []struct{ provider, name, id string }{
		{"qq", "QQ name", "qq-subject"}, {"wechat", "WeChat name", proofDigest("app") + ":wx-open"}, {"google", "Google name", "google-subject"},
	} {
		p, err := s.fetchOAuthProfile(t.Context(), tc.provider, cfg, "fixture")
		if err != nil || p.Provider != tc.provider || p.ProviderUserID != tc.id || p.Username != tc.name || p.Email != "" {
			t.Fatalf("unexpected %s profile: %v", tc.provider, err)
		}
	}
	responses["graph.qq.com/oauth2.0/me"] = `{"client_id":"other-app","openid":"qq-subject"}`
	responses["api.weixin.qq.com/sns/userinfo"] = `{"openid":"wrong-openid","unionid":"wx-union"}`
	responses["www.googleapis.com/oauth2/v3/userinfo"] = `{"name":"missing subject"}`
	for _, provider := range []string{"qq", "wechat", "google"} {
		if _, err := s.fetchOAuthProfile(t.Context(), provider, cfg, "fixture"); err == nil {
			t.Fatalf("accepted an invalid %s identity", provider)
		}
	}
}
