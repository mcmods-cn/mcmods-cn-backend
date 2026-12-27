package httpapi

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"mcmods-cn-backend/internal/security"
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

// Generation 180 has one nullable JSONB column. NULL is an ordinary login
// callback, an encrypted profile is a pending choice, and a tagged binding
// holds only the initiating user and a domain-separated session fingerprint.
type oauthBindState struct {
	Intent      string `json:"intent"`
	UserID      int64  `json:"user_id"`
	SessionHash string `json:"session_hash"`
}

func newOAuthBindState(claims security.Claims) oauthBindState {
	return oauthBindState{Intent: "bind", UserID: claims.Subject, SessionHash: proofDigest("mcmods:oauth-bind:v1\x00" + claims.SessionID)}
}

type oauthFlow struct {
	next   string
	bind   *oauthBindState
	choice *oauthProviderProfile
}

func (s *Server) saveOAuthFlow(w http.ResponseWriter, r *http.Request, provider string, cfg oauthProviderConfig, state string, flow oauthFlow) bool {
	if flow.choice == nil && s.cache != nil {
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
	if count >= 8 && flow.choice == nil {
		if oauthNavigation(r) {
			oauthFailure(w, r, s.cfg.FrontendOrigin, "limit", "", 429)
			return false
		}
		writeAPIError(w, 429, "OAUTH_LIMIT", "请完成已打开的授权", 600, nil)
		return false
	}
	secret, err := randomState()
	var stored any
	if flow.choice != nil && err == nil {
		stored, err = s.sealSystemSetting(flow.choice)
	} else if flow.bind != nil {
		stored = flow.bind
	}
	if err == nil {
		_, err = s.db.Exec(r.Context(), `with expired as (delete from oauth_flows where flow_hash in (select flow_hash from oauth_flows where expires_at<=now() limit 64))
 insert into oauth_flows(flow_hash,provider,client_id,browser_hash,next_path,profile,expires_at)
 values($1,$2,$3,$4,$5,$6::jsonb,clock_timestamp()+interval '10 minutes')`, proofDigest(state), provider, cfg.ClientID, proofDigest(secret), flow.next, stored)
	}
	if err != nil {
		oauthFailure(w, r, s.cfg.FrontendOrigin, "unavailable", "", 503)
		return false
	}
	http.SetCookie(w, s.httpOnlyCookie(r, oauthStateCookie(state), secret, "/", 600, time.Time{}))
	return true
}
func (s *Server) takeOAuthFlow(w http.ResponseWriter, r *http.Request, provider string, cfg oauthProviderConfig, state string, choice bool) (oauthFlow, error) {
	var flow oauthFlow
	if len(state) != 32 {
		return flow, pgx.ErrNoRows
	}
	cookie, err := r.Cookie(oauthStateCookie(state))
	if err != nil {
		return flow, err
	}
	var raw []byte
	err = s.db.QueryRow(r.Context(), `delete from oauth_flows
		where flow_hash=$1 and provider=$2 and client_id=$3 and browser_hash=$4
		and case when $5 then profile ? '_encryption' else profile is null or profile->>'intent'='bind' end
		and expires_at>clock_timestamp() returning next_path,profile`,
		proofDigest(state), provider, cfg.ClientID, proofDigest(cookie.Value), choice).Scan(&flow.next, &raw)
	if err != nil {
		return flow, err
	}
	http.SetCookie(w, s.httpOnlyCookie(r, oauthStateCookie(state), "", "/", -1, time.Unix(1, 0)))
	if choice {
		flow.choice = new(oauthProviderProfile)
		err = s.openSystemSetting(raw, flow.choice)
	} else if raw != nil {
		flow.bind = new(oauthBindState)
		if json.Unmarshal(raw, flow.bind) != nil || flow.bind.Intent != "bind" || flow.bind.UserID <= 0 || flow.bind.SessionHash == "" {
			return oauthFlow{}, pgx.ErrNoRows
		}
	}
	return flow, err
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
	var link *oauthLink
	if strings.HasSuffix(r.URL.Path, "/link") {
		claims := currentClaims(r)
		if claims.Subject <= 0 {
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
		if !valid || user.ID != claims.Subject || user.authVersion != claims.AuthVersion {
			writeAPIError(w, 401, "INVALID_CREDENTIALS", "请验证站点密码", 0, nil)
			return
		}
		link = &oauthLink{claims: claims, config: cfg}
	} else if limit := s.registrationRateLimit(r.Context(), location.IP, r.Header.Get("X-Client-ID")); !limit.Allowed {
		writeRateLimitError(w, limit, "auth_rate_limited", "注册过于频繁")
		return
	}
	flow, err := s.takeOAuthFlow(w, r, provider, cfg, req.Flow, true)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) && !errors.Is(err, http.ErrNoCookie) {
		writeAPIError(w, 503, "OAUTH_UNAVAILABLE", "读取第三方登录状态失败", 1, nil)
		return
	}
	if err != nil || flow.choice == nil || flow.choice.Provider != provider {
		writeAPIError(w, 400, "OAUTH_STATE", "第三方登录状态已失效", 0, nil)
		return
	}
	user, err := s.bindOAuth(r.Context(), *flow.choice, location, link, true)
	if errors.Is(err, errOAuthConflict) || errors.Is(err, errOAuthProviderBound) || errors.Is(err, errOAuthSession) {
		writeAPIError(w, 409, "OAUTH_CONFLICT", "第三方账号绑定冲突", 0, nil)
		return
	}
	if err != nil {
		writeError(w, 503, "第三方登录暂不可用")
		return
	}
	if link == nil {
		token, err := s.issueToken(r.Context(), s.db, user, loginEvidence{provider, location, r.UserAgent(), "oauth_" + provider})
		if err != nil {
			writeSessionIssueError(w, err)
			return
		}
		s.setAuthSessionCookie(w, r, token)
	}
	writeJSON(w, 200, map[string]any{"provider": provider, "next": flow.next, "linked": true})
}
