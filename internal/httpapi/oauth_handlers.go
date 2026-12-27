package httpapi

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode"

	"github.com/jackc/pgx/v5"
)

type oauthConfigPayload struct {
	Providers map[string]oauthProviderConfig `json:"providers"`
}

type oauthProviderConfig struct {
	Enabled      bool   `json:"enabled"`
	ClientID     string `json:"clientId"`
	ClientSecret string `json:"clientSecret,omitempty"`
	RedirectURI  string `json:"redirectUri"`
}

func (cfg oauthProviderConfig) loginReady() bool {
	return cfg.Enabled && cfg.ClientID != "" && cfg.ClientSecret != "" && cfg.RedirectURI != ""
}

type oauthProviderProfile struct {
	Provider          string
	ProviderUserID    string
	UnionID           string
	Username          string
	Email             string
	EmailVerified     bool
	AvatarURL         string
	loadVerifiedEmail func(context.Context) (string, error)
}

var supportedOAuthProviders = map[string]string{
	"wechat": "WeChat", "qq": "QQ", "google": "Google", "github": "GitHub",
}

const maxOAuthResponseBytes = 1 << 20

// Provider endpoints receive credentials and are pinned by the adapters below.
var oauthHTTPClient = &http.Client{
	Timeout:       15 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

var errOAuthIdentityUnavailable = errors.New("OAuth identity lookup unavailable")

var errOAuthSettingsUnavailable = errors.New("OAuth settings are unavailable")

type oauthSettingsQueryRower interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

func (s *Server) oauthStart(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	if r.Method == http.MethodHead {
		w.Header().Set("Allow", "GET")
		writeError(w, 405, "method not allowed")
		return
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || len(q["intent"]) > 1 || len(q["next"]) > 1 {
		writeError(w, 400, "invalid authorization parameters")
		return
	}
	switch q.Get("intent") {
	case "", "login":
		s.startOAuthFlow(w, r, nil)
	case "bind":
		s.requireAuth(func(w http.ResponseWriter, r *http.Request) {
			origin := r.Header.Get("Origin")
			if (origin != "" && origin != s.cfg.FrontendOrigin) || r.Header.Get("Sec-Fetch-Site") == "cross-site" {
				writeError(w, 403, "request origin is not allowed")
				return
			}
			claims := currentClaims(r)
			if claimsExplicitlyAllow(claims, "account.banned") {
				writeAPIError(w, 403, "account_banned", "account cannot link a login method", 0, nil)
				return
			}
			bind := newOAuthBindState(claims)
			s.startOAuthFlow(w, r, &bind)
		})(w, r)
	default:
		writeError(w, 400, "unsupported authorization intent")
	}
}

func (s *Server) requireOAuthProvider(w http.ResponseWriter, r *http.Request, provider string) (oauthProviderConfig, bool) {
	cfg, ok, err := s.oauthProviderConfig(r.Context(), provider)
	switch {
	case err == nil && ok && cfg.loginReady():
		return cfg, true
	case oauthNavigation(r):
		oauthFailure(w, r, s.cfg.FrontendOrigin, "unavailable", "", 503)
	case err != nil:
		writeAPIError(w, http.StatusServiceUnavailable, "OAUTH_SETTINGS_UNAVAILABLE", "third-party login settings are temporarily unavailable", 0, nil)
	case !ok:
		writeError(w, http.StatusNotFound, "不支持的第三方登录")
	default:
		writeError(w, http.StatusServiceUnavailable, "第三方登录尚未配置")
	}
	return oauthProviderConfig{}, false
}

func (s *Server) startOAuthFlow(w http.ResponseWriter, r *http.Request, bind *oauthBindState) {
	provider := strings.ToLower(strings.TrimSpace(r.PathValue("provider")))
	cfg, ok := s.requireOAuthProvider(w, r, provider)
	if !ok {
		return
	}
	next, validNext := normalizeOAuthNext(r.URL.Query().Get("next"))
	if !validNext {
		writeError(w, http.StatusBadRequest, "登录后跳转地址不安全")
		return
	}
	state, err := randomState()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "生成登录状态失败")
		return
	}
	if !s.saveOAuthFlow(w, r, provider, cfg, state, oauthFlow{next: next, bind: bind}) {
		return
	}
	http.Redirect(w, r, oauthAuthorizeURL(provider, cfg, state), http.StatusFound)
}

func (s *Server) oauthCallback(w http.ResponseWriter, r *http.Request) {
	provider := strings.ToLower(strings.TrimSpace(r.PathValue("provider")))
	w.Header().Set("Cache-Control", "private, no-store")
	if r.Method == http.MethodHead {
		w.Header().Set("Allow", "GET")
		writeError(w, 405, "method not allowed")
		return
	}
	cfg, ok := s.requireOAuthProvider(w, r, provider)
	if !ok {
		return
	}
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || len(query["state"]) != 1 || len(query["code"]) > 1 || len(query["error"]) > 1 {
		oauthFailure(w, r, s.cfg.FrontendOrigin, "state", "", 400)
		return
	}
	flow, err := s.takeOAuthFlow(w, r, provider, cfg, query.Get("state"), false)
	if err != nil {
		if !errors.Is(err, pgx.ErrNoRows) && !errors.Is(err, http.ErrNoCookie) {
			oauthFailure(w, r, s.cfg.FrontendOrigin, "unavailable", "", 503)
			return
		}
		oauthFailure(w, r, s.cfg.FrontendOrigin, "state", "", 400)
		return
	}
	// Only the consumed database record selects the callback operation. A
	// bind must never fall through to account creation or session issuance.
	if flow.bind != nil {
		s.requireAuth(func(w http.ResponseWriter, r *http.Request) {
			claims := currentClaims(r)
			if *flow.bind != newOAuthBindState(claims) || claimsExplicitlyAllow(claims, "account.banned") {
				s.oauthBindRedirect(w, r, flow.next, provider, "session")
				return
			}
			s.completeOAuthCallback(w, r, provider, cfg, flow.next, query, &oauthLink{claims: claims, config: cfg})
		})(w, r)
		return
	}
	s.completeOAuthCallback(w, r, provider, cfg, flow.next, query, nil)
}

func (s *Server) completeOAuthCallback(w http.ResponseWriter, r *http.Request, provider string, cfg oauthProviderConfig, next string, query url.Values, link *oauthLink) {
	fail := func(reason string, status int) {
		if link != nil {
			s.oauthBindRedirect(w, r, next, provider, reason)
			return
		}
		oauthFailure(w, r, s.cfg.FrontendOrigin, reason, next, status)
	}
	code := strings.TrimSpace(query.Get("code"))
	if code == "" || query.Get("error") != "" {
		reason := "provider"
		if query.Get("error") == "access_denied" || code == "" && query.Get("error") == "" {
			reason = "cancelled"
		}
		fail(reason, 400)
		return
	}
	profile, err := s.fetchOAuthProfile(r.Context(), provider, cfg, code)
	if err != nil || profile.Provider != provider {
		log.Printf("oauth callback failed provider=%s error_type=%T", provider, err)
		fail("provider", 502)
		return
	}
	location := s.requestClientLocation(r)
	user, err := s.bindOAuth(r.Context(), profile, location, link, false)
	if link != nil {
		reason := ""
		switch {
		case errors.Is(err, errOAuthProviderBound):
			reason = "provider_already_bound"
		case errors.Is(err, errOAuthConflict):
			reason = "already_bound_other"
		case errors.Is(err, errOAuthSession):
			reason = "session"
		case err != nil:
			reason = "unavailable"
		}
		s.oauthBindRedirect(w, r, next, provider, reason)
		return
	}
	if errors.Is(err, errOAuthChoice) {
		choice, e := randomState()
		if e != nil {
			oauthFailure(w, r, s.cfg.FrontendOrigin, "unavailable", next, 503)
			return
		}
		if !s.saveOAuthFlow(w, r, provider, cfg, choice, oauthFlow{next: next, choice: &profile}) {
			return
		}
		http.Redirect(w, r, s.cfg.FrontendOrigin+"/login?oauth=choose&provider="+provider+"&flow="+choice, 302)
		return
	}
	if errors.Is(err, errOAuthConflict) || errors.Is(err, errOAuthProviderBound) {
		oauthFailure(w, r, s.cfg.FrontendOrigin, "conflict", next, 409)
		return
	}
	if err != nil {
		oauthFailure(w, r, s.cfg.FrontendOrigin, "unavailable", next, 503)
		return
	}
	if user.Status != "active" {
		oauthFailure(w, r, s.cfg.FrontendOrigin, "disabled", next, 403)
		return
	}
	token, err := s.issueToken(r.Context(), s.db, user, loginEvidence{provider, location, r.UserAgent(), "oauth_" + provider})
	if err != nil {
		oauthFailure(w, r, s.cfg.FrontendOrigin, "unavailable", next, 503)
		return
	}
	s.setAuthSessionCookie(w, r, token)
	redirectURL := s.cfg.FrontendOrigin + "/login?oauth=success"
	if next != "" {
		redirectURL += "&next=" + url.QueryEscape(next)
	}
	http.Redirect(w, r, redirectURL, http.StatusFound)
}

func (s *Server) oauthBindRedirect(w http.ResponseWriter, r *http.Request, next, provider, reason string) {
	next, ok := normalizeOAuthNext(next)
	if !ok || next == "" {
		next = "/user?section=settings"
	}
	target, _ := url.Parse(next)
	q := target.Query()
	q.Del("oauth_bound")
	q.Del("oauth_bind_error")
	if reason != "" {
		q.Set("oauth_bind_error", reason)
	} else {
		q.Set("oauth_bound", provider)
	}
	target.RawQuery = q.Encode()
	http.Redirect(w, r, s.cfg.FrontendOrigin+target.String(), http.StatusFound)
}

func (s *Server) updateOAuthConfig(w http.ResponseWriter, r *http.Request) {
	var payload struct {
		Providers map[string]json.RawMessage `json:"providers"`
	}
	patch := r.Method == http.MethodPatch
	if err := decodeJSON(r, &payload); err != nil || len(payload.Providers) == 0 {
		writeError(w, http.StatusBadRequest, "请求格式不正确")
		return
	}
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeAPIError(w, http.StatusServiceUnavailable, "OAUTH_SETTINGS_UNAVAILABLE", "third-party login settings are temporarily unavailable", 0, nil)
		return
	}
	defer tx.Rollback(r.Context())
	// Serialize first insertion and read/merge/write across replicas, including
	// omitted secrets and updates to different providers in this one setting.
	if _, err = tx.Exec(r.Context(), `select pg_advisory_xact_lock(hashtextextended('settings:auth.oauth',0))`); err != nil {
		writeAPIError(w, http.StatusServiceUnavailable, "OAUTH_SETTINGS_UNAVAILABLE", "third-party login settings are temporarily unavailable", 0, nil)
		return
	}
	current, err := s.oauthConfigFromQuery(r.Context(), tx)
	if err != nil {
		writeAPIError(w, http.StatusServiceUnavailable, "OAUTH_SETTINGS_UNAVAILABLE", "third-party login settings are temporarily unavailable", 0, nil)
		return
	}
	seenProviders := make(map[string]struct{}, len(payload.Providers))
	for provider, fields := range payload.Providers {
		provider = strings.ToLower(strings.TrimSpace(provider))
		if _, duplicate := seenProviders[provider]; duplicate {
			writeError(w, http.StatusBadRequest, "第三方登录配置包含重复提供商")
			return
		}
		seenProviders[provider] = struct{}{}
		if _, ok := supportedOAuthProviders[provider]; !ok {
			writeError(w, http.StatusBadRequest, "不支持的第三方登录: "+provider)
			return
		}
		cfg, err := applyOAuthProviderUpdate(fields, current.Providers[provider], patch)
		if err != nil {
			writeError(w, http.StatusBadRequest, "第三方登录配置字段无效")
			return
		}
		cfg.ClientID = strings.TrimSpace(cfg.ClientID)
		cfg.ClientSecret = strings.TrimSpace(cfg.ClientSecret)
		cfg.RedirectURI = strings.TrimSpace(cfg.RedirectURI)
		if cfg.ClientSecret == "" {
			cfg.ClientSecret = current.Providers[provider].ClientSecret
		}
		if len(cfg.ClientID) > 512 || len(cfg.ClientSecret) > 4096 || len(cfg.RedirectURI) > 2048 {
			writeError(w, http.StatusBadRequest, "第三方登录配置过长")
			return
		}
		if cfg.RedirectURI != "" {
			parsed, parseErr := url.Parse(cfg.RedirectURI)
			if parseErr != nil || !validHTTPURL(cfg.RedirectURI) ||
				(parsed.Scheme != "https" && !strings.EqualFold(parsed.Hostname(), "localhost") && parsed.Hostname() != "127.0.0.1") {
				writeError(w, http.StatusBadRequest, "第三方登录回调必须使用 HTTPS；本地开发可使用 localhost")
				return
			}
		}
		if cfg.Enabled && !cfg.loginReady() {
			writeError(w, http.StatusBadRequest, "启用第三方登录前必须完整填写客户端和回调配置")
			return
		}
		if err := current.setProvider(provider, cfg); err != nil {
			writeAPIError(w, http.StatusServiceUnavailable, "OAUTH_SETTINGS_UNAVAILABLE", "third-party login settings are temporarily unavailable", 0, nil)
			return
		}
	}
	raw, err := s.sealSystemSetting(current.document)
	if err != nil {
		writeAPIError(w, http.StatusServiceUnavailable, "OAUTH_SETTINGS_UNAVAILABLE", "third-party login settings are temporarily unavailable", 0, nil)
		return
	}
	claims := currentClaims(r)
	_, err = tx.Exec(
		r.Context(),
		`insert into system_settings (key, value, updated_by, updated_at)
		 values ('auth.oauth', $1::jsonb, $2, now())
		 on conflict (key) do update
		 set value = excluded.value, updated_by = excluded.updated_by, updated_at = now()`,
		raw,
		claims.Subject,
	)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "保存第三方登录配置失败")
		return
	}
	if err = tx.Commit(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, "保存第三方登录配置失败")
		return
	}
	writeJSON(w, http.StatusOK, redactOAuthConfig(current.oauthConfigPayload))
}

// PUT replaces the provider's public fields. PATCH applies only supplied fields
// to the configuration read under the advisory lock. Both retain a hidden
// secret if the form sends an empty secret.
func applyOAuthProviderUpdate(raw json.RawMessage, current oauthProviderConfig, patch bool) (oauthProviderConfig, error) {
	var next oauthProviderConfig
	{
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(raw, &fields); err != nil || len(fields) == 0 {
			return next, errors.New("expected nonempty OAuth provider field update")
		}
		for _, value := range fields {
			if bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
				return next, errors.New("OAuth provider fields cannot be null")
			}
		}
		if patch {
			next = current
		} else if fields["enabled"] == nil || fields["clientId"] == nil || fields["redirectUri"] == nil {
			return next, errors.New("incomplete OAuth provider replacement")
		}
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	err := decoder.Decode(&next)
	return next, err
}

func (s *Server) oauthConfig(ctx context.Context) (oauthConfigPayload, error) {
	stored, err := s.oauthConfigFromQuery(ctx, s.db)
	return stored.oauthConfigPayload, err
}

func (s *Server) oauthConfigFromQuery(ctx context.Context, queryer oauthSettingsQueryRower) (storedOAuthConfig, error) {
	var raw []byte
	err := queryer.QueryRow(ctx, `select value from system_settings where key = 'auth.oauth'`).Scan(&raw)
	return s.decodeOAuthSetting(raw, err)
}
func (s *Server) decodeOAuthSetting(raw []byte, err error) (storedOAuthConfig, error) {
	var cfg storedOAuthConfig
	if errors.Is(err, pgx.ErrNoRows) {
		cfg = newStoredOAuthConfig()
	} else if err != nil {
		return storedOAuthConfig{}, fmt.Errorf("%w: %w", errOAuthSettingsUnavailable, err)
	} else {
		if err = s.openSystemSetting(raw, &cfg); err != nil {
			return storedOAuthConfig{}, fmt.Errorf("%w: %w", errOAuthSettingsUnavailable, err)
		}
	}
	if cfg.Providers == nil {
		return storedOAuthConfig{}, errOAuthSettingsUnavailable
	}
	for provider := range supportedOAuthProviders {
		if _, ok := cfg.Providers[provider]; !ok {
			cfg.Providers[provider] = oauthProviderConfig{}
		}
	}
	return cfg, nil
}

func (s *Server) oauthProviderConfig(ctx context.Context, provider string) (oauthProviderConfig, bool, error) {
	if _, ok := supportedOAuthProviders[provider]; !ok {
		return oauthProviderConfig{}, false, nil
	}
	cfg, err := s.oauthConfig(ctx)
	if err != nil {
		return oauthProviderConfig{}, true, err
	}
	return cfg.Providers[provider], true, nil
}

func redactOAuthConfig(cfg oauthConfigPayload) map[string]any {
	providers := map[string]any{}
	for provider, item := range cfg.Providers {
		providers[provider] = map[string]any{
			"enabled":         item.Enabled,
			"clientId":        item.ClientID,
			"redirectUri":     item.RedirectURI,
			"hasClientSecret": strings.TrimSpace(item.ClientSecret) != "",
		}
	}
	return map[string]any{"providers": providers}
}

func randomState() (string, error) {
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func oauthStateCookie(state string) string {
	return "mcmods_oauth_state_" + state
}

func normalizeOAuthNext(raw string) (string, bool) {
	value := strings.TrimSpace(raw)
	if value == "" {
		return "", true
	}
	if len(value) > 2048 || !strings.HasPrefix(value, "/") || strings.HasPrefix(value, "//") || strings.Contains(value, `\`) || strings.IndexFunc(value, unicode.IsControl) >= 0 {
		return "", false
	}
	parsed, err := url.Parse(value)
	if err != nil || parsed.IsAbs() || parsed.Host != "" {
		return "", false
	}
	decodedPath, err := url.PathUnescape(parsed.EscapedPath())
	if err != nil || strings.HasPrefix(decodedPath, "//") || strings.Contains(decodedPath, `\`) || strings.IndexFunc(decodedPath, unicode.IsControl) >= 0 {
		return "", false
	}
	return value, true
}
