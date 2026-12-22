package httpapi

import (
	"errors"
	"github.com/jackc/pgx/v5"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

func oauthNavigation(r *http.Request) bool {
	return r.Header.Get("Sec-Fetch-Mode") == "navigate" || strings.Contains(r.Header.Get("Accept"), "text/html")
}
func oauthFailure(w http.ResponseWriter, r *http.Request, origin, reason, next string, status int) {
	if oauthNavigation(r) {
		q := url.Values{"oauthError": {reason}}
		if next != "" {
			q.Set("next", next)
		}
		http.Redirect(w, r, origin+"/login?"+q.Encode(), 302)
		return
	}
	writeAPIError(w, status, "OAUTH_"+strings.ToUpper(reason), "第三方登录未完成", 0, nil)
}
func (s *Server) publicOAuthProviders(w http.ResponseWriter, r *http.Request) {
	cfg, err := s.oauthConfig(r.Context())
	if err != nil {
		writeError(w, 503, "读取登录方式失败")
		return
	}
	ids := []string{}
	for id := range supportedOAuthProviders {
		if cfg.Providers[id].loginReady() {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	writeJSON(w, 200, map[string]any{"providers": ids})
}
func (s *Server) oauthBindings(w http.ResponseWriter, r *http.Request) {
	var providers []string
	if err := s.db.QueryRow(r.Context(), `select array(select distinct provider from oauth_accounts where user_id=$1 order by provider)`, currentClaims(r).Subject).Scan(&providers); err != nil {
		writeError(w, 503, "读取绑定失败")
		return
	}
	writeJSON(w, 200, map[string]any{"providers": providers})
}
func (s *Server) saveOAuthFlow(w http.ResponseWriter, r *http.Request, provider string, cfg oauthProviderConfig, state, next string, profile *oauthProviderProfile) bool {
	if profile == nil && s.cache != nil {
		ip := normalizeIPAddress(s.requestClientLocation(r).IP)
		limit := s.authenticationRateLimit(r.Context(), "oauth-start", authLimitDimension{"ip", ip, 60, 30, 10 * time.Minute})
		if !limit.Allowed {
			if oauthNavigation(r) {
				oauthFailure(w, r, s.cfg.FrontendOrigin, "unavailable", "", 503)
			} else {
				writeRateLimitError(w, limit, "OAUTH_LIMIT", "授权请求过于频繁")
			}
			return false
		}
	}
	count := 0
	for _, c := range r.Cookies() {
		if strings.HasPrefix(c.Name, "mcmods_oauth_state_") {
			count++
		}
	}
	if count >= 8 && profile == nil {
		if oauthNavigation(r) {
			oauthFailure(w, r, s.cfg.FrontendOrigin, "limit", "", 429)
			return false
		}
		writeAPIError(w, 429, "OAUTH_LIMIT", "请完成已打开的授权", 600, nil)
		return false
	}
	secret, err := randomState()
	var stored any
	if profile != nil && err == nil {
		stored, err = s.sealSystemSetting(profile)
	}
	if err == nil {
		_, err = s.db.Exec(r.Context(), `with expired as (delete from oauth_flows where flow_hash in (select flow_hash from oauth_flows where expires_at<=now() limit 64))
 insert into oauth_flows values($1,$2,$3,$4,$5,$6::jsonb,clock_timestamp()+interval '10 minutes')`, proofDigest(state), provider, cfg.ClientID, proofDigest(secret), next, stored)
	}
	if err != nil {
		oauthFailure(w, r, s.cfg.FrontendOrigin, "unavailable", "", 503)
		return false
	}
	http.SetCookie(w, s.httpOnlyCookie(r, oauthStateCookie(state), secret, "/", 600, time.Time{}))
	return true
}
func (s *Server) takeOAuthFlow(w http.ResponseWriter, r *http.Request, provider string, cfg oauthProviderConfig, state string, choice bool) (string, oauthProviderProfile, error) {
	var profile oauthProviderProfile
	if len(state) != 32 {
		return "", profile, pgx.ErrNoRows
	}
	cookie, err := r.Cookie(oauthStateCookie(state))
	if err != nil {
		return "", profile, err
	}
	var next string
	var raw []byte
	err = s.db.QueryRow(r.Context(), `delete from oauth_flows where flow_hash=$1 and provider=$2 and client_id=$3 and browser_hash=$4 and (profile is not null)=$5 and expires_at>clock_timestamp() returning next_path,profile`, proofDigest(state), provider, cfg.ClientID, proofDigest(cookie.Value), choice).Scan(&next, &raw)
	if err != nil {
		return "", profile, err
	}
	http.SetCookie(w, s.httpOnlyCookie(r, oauthStateCookie(state), "", "/", -1, time.Unix(1, 0)))
	if choice {
		err = s.openSystemSetting(raw, &profile)
	}
	return next, profile, err
}
func (s *Server) finishOAuthChoice(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Flow     string `json:"flow"`
		Password string `json:"password"`
	}
	if decodeAuthJSON(r, &req) != nil || len(req.Flow) != 32 {
		writeError(w, 400, "登录状态无效")
		return
	}
	provider := r.PathValue("provider")
	cfg, ok, err := s.oauthProviderConfig(r.Context(), provider)
	if !ok || err != nil || !cfg.loginReady() {
		writeError(w, 503, "第三方登录不可用")
		return
	}
	location := s.requestClientLocation(r)
	var uid, version int64
	if strings.HasSuffix(r.URL.Path, "/link") {
		claims := currentClaims(r)
		uid = claims.Subject
		version = claims.AuthVersion
		if uid <= 0 {
			writeError(w, 401, "请重新登录")
			return
		}
		if limit := s.authAttemptRateLimit(r.Context(), claims.PublicSubject, location.IP, r.Header.Get("X-Client-ID")); !limit.Allowed {
			writeRateLimitError(w, limit, "auth_rate_limited", "登录过于频繁")
			return
		}
		user, hash, e := s.findUserForLogin(r.Context(), claims.PublicSubject, "publicId")
		if e != nil {
			writeError(w, 503, "账号读取失败")
			return
		}
		valid, checked := verifyCredential(r.Context(), req.Password, hash)
		if !checked {
			writeCredentialBusy(w)
			return
		}
		if !valid || user.ID != uid || user.authVersion != version {
			writeAPIError(w, 401, "INVALID_CREDENTIALS", "请验证站点密码", 0, nil)
			return
		}
	} else if limit := s.registrationRateLimit(r.Context(), location.IP, r.Header.Get("X-Client-ID")); !limit.Allowed {
		writeRateLimitError(w, limit, "auth_rate_limited", "注册过于频繁")
		return
	}
	next, profile, err := s.takeOAuthFlow(w, r, provider, cfg, req.Flow, true)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) && !errors.Is(err, http.ErrNoCookie) {
		writeAPIError(w, 503, "OAUTH_UNAVAILABLE", "读取第三方登录状态失败", 1, nil)
		return
	}
	if err != nil || profile.Provider != provider {
		writeAPIError(w, 400, "OAUTH_STATE", "第三方登录状态已失效", 0, nil)
		return
	}
	user, err := s.bindOAuth(r.Context(), profile, location, uid, version, true)
	if errors.Is(err, errOAuthConflict) {
		writeAPIError(w, 409, "OAUTH_CONFLICT", "第三方账号绑定冲突", 0, nil)
		return
	}
	if err != nil {
		writeError(w, 503, "第三方登录暂不可用")
		return
	}
	if uid == 0 {
		token, err := s.issueToken(r.Context(), s.db, user, loginEvidence{provider, location, r.UserAgent(), "oauth_" + provider})
		if err != nil {
			writeSessionIssueError(w, err)
			return
		}
		s.setAuthSessionCookie(w, r, token)
	}
	writeJSON(w, 200, map[string]any{"provider": provider, "next": next, "linked": true})
}
