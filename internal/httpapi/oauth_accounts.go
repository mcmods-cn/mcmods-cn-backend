package httpapi

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/jackc/pgx/v5"

	"mcmods-cn-backend/internal/security"
)

type oauthIdentityList struct {
	HasPassword bool                  `json:"hasPassword"`
	Providers   []oauthIdentityStatus `json:"providers"`
}

type oauthIdentityStatus struct {
	Provider            string     `json:"provider"`
	DisplayName         string     `json:"displayName"`
	Enabled             bool       `json:"enabled"`
	Bound               bool       `json:"bound"`
	ExternalDisplayName string     `json:"externalDisplayName"`
	BoundAt             *time.Time `json:"boundAt"`
	CanUnbind           bool       `json:"canUnbind"`
}

type oauthAccount struct {
	displayName string
	boundAt     time.Time
	usable      bool
}

// The profile may have no public name or use the provider subject as its name.
// Never expose an email, a raw subject, a WeChat alias, or an avatar URL.
func oauthDisplayName(name, subject string) string {
	name = strings.TrimSpace(name)
	if name != "" && name != subject && !strings.Contains(name, "@") && strings.IndexFunc(name, unicode.IsControl) < 0 {
		return truncateRunes(name, 64)
	}
	return "••••" + proofDigest(subject)[:6]
}

func readOAuthAccounts(ctx context.Context, db rowsQuery, userID int64, cfg oauthConfigPayload) (map[string]oauthAccount, error) {
	rows, err := db.Query(ctx, `select provider, provider_user_id, username, created_at from oauth_accounts
		where user_id=$1 order by created_at, id`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	accounts := make(map[string]oauthAccount)
	for rows.Next() {
		var provider, subject, name string
		var at time.Time
		if err = rows.Scan(&provider, &subject, &name, &at); err != nil {
			return nil, err
		}
		if _, ok := supportedOAuthProviders[provider]; !ok {
			continue
		}
		// Historical rows for the same provider are removed together. They
		// cannot serve as independent ways to sign in after that deletion.
		account, exists := accounts[provider]
		if !exists {
			account = oauthAccount{displayName: oauthDisplayName(name, subject), boundAt: at.UTC()}
		}
		p := cfg.Providers[provider]
		if p.loginReady() && strings.TrimSpace(subject) != "" && len(subject) <= 1024 &&
			(provider != "wechat" || strings.HasPrefix(subject, proofDigest(p.ClientID)+":")) {
			account.usable = true
		}
		accounts[provider] = account
	}
	return accounts, rows.Err()
}

func canUnbindOAuth(provider string, hasPassword bool, accounts map[string]oauthAccount) bool {
	if _, bound := accounts[provider]; !bound {
		return false
	}
	if hasPassword {
		return true
	}
	for other, account := range accounts {
		if other != provider && account.usable {
			return true
		}
	}
	return false
}

func oauthIdentities(cfg oauthConfigPayload, hasPassword bool, accounts map[string]oauthAccount) oauthIdentityList {
	result := oauthIdentityList{HasPassword: hasPassword}
	for _, provider := range slices.Sorted(maps.Keys(supportedOAuthProviders)) {
		item := oauthIdentityStatus{Provider: provider, DisplayName: supportedOAuthProviders[provider], Enabled: cfg.Providers[provider].loginReady()}
		if account, ok := accounts[provider]; ok {
			item.Bound, item.ExternalDisplayName, item.BoundAt = true, account.displayName, &account.boundAt
			item.CanUnbind = canUnbindOAuth(provider, hasPassword, accounts)
		}
		result.Providers = append(result.Providers, item)
	}
	return result
}

func (s *Server) myOAuthIdentities(w http.ResponseWriter, r *http.Request) {
	ctx, uid := r.Context(), currentClaims(r).Subject
	// Return flags and profile summaries from one consistent snapshot.
	tx, err := s.db.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		writeOAuthAccountError(w, err)
		return
	}
	defer tx.Rollback(ctx)
	stored, err := s.oauthConfigFromQuery(ctx, tx)
	if err != nil {
		writeOAuthAccountError(w, err)
		return
	}
	cfg := stored.oauthConfigPayload
	var hash string
	if err = tx.QueryRow(ctx, `select password_hash from users where id=$1`, uid).Scan(&hash); err != nil {
		writeOAuthAccountError(w, err)
		return
	}
	accounts, err := readOAuthAccounts(ctx, tx, uid, cfg)
	if err != nil {
		writeOAuthAccountError(w, err)
		return
	}
	if err = tx.Commit(ctx); err != nil {
		writeOAuthAccountError(w, err)
		return
	}
	writeJSON(w, 200, oauthIdentities(cfg, security.UsablePasswordHash(hash), accounts))
}

var errOAuthSession = errors.New("OAuth session changed")

// Called after taking the user's FOR UPDATE lock. Recheck the live session
// after any network or lock wait and hold the provider configuration stable
// until the link or last-login-method decision commits.
func (s *Server) checkOAuthMutationTx(ctx context.Context, tx pgx.Tx, claims security.Claims) (oauthConfigPayload, error) {
	uid, err := readSessionSubject(ctx, tx, claims, true, nil)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && (uid != claims.Subject || claims.ExpiresAt <= time.Now().Unix()) {
		return oauthConfigPayload{}, errOAuthSession
	}
	if err != nil {
		return oauthConfigPayload{}, err
	}
	var raw []byte
	err = tx.QueryRow(ctx, `select value from system_settings where key='auth.oauth' for share`).Scan(&raw)
	cfg, err := s.decodeOAuthSetting(raw, err)
	return cfg.oauthConfigPayload, err
}

func auditOAuthAccountTx(ctx context.Context, tx pgx.Tx, claims security.Claims, provider, action string) error {
	return appendAuditEventTx(ctx, tx, auditEventParams{
		ActorID: claims.Subject, AggregateType: "oauth_account", AggregateKey: claims.PublicSubject,
		Action: action, Metadata: map[string]any{"provider": provider},
	})
}

func writeOAuthAccountError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errOAuthSession):
		writeAPIError(w, 401, "OAUTH_SESSION", "authentication session has expired", 0, nil)
	case errors.Is(err, errOAuthSettingsUnavailable):
		writeAPIError(w, 503, "OAUTH_SETTINGS_UNAVAILABLE", "third-party login settings are temporarily unavailable", 0, nil)
	default:
		writeAPIError(w, 503, "OAUTH_UNAVAILABLE", "third-party accounts are temporarily unavailable", 0, nil)
	}
}

func (s *Server) unbindOAuthIdentity(w http.ResponseWriter, r *http.Request) {
	provider := strings.ToLower(strings.TrimSpace(r.PathValue("provider")))
	if _, supported := supportedOAuthProviders[provider]; !supported {
		writeAPIError(w, 404, "OAUTH_PROVIDER_UNKNOWN", "unsupported provider", 0, nil)
		return
	}
	ctx, claims := r.Context(), currentClaims(r)
	tx, err := s.db.Begin(ctx)
	if err != nil {
		writeOAuthAccountError(w, err)
		return
	}
	defer tx.Rollback(ctx)
	var hash string
	if err = tx.QueryRow(ctx, `select password_hash from users where id=$1 for update`, claims.Subject).Scan(&hash); err != nil {
		writeOAuthAccountError(w, err)
		return
	}
	cfg, err := s.checkOAuthMutationTx(ctx, tx, claims)
	if err != nil {
		writeOAuthAccountError(w, err)
		return
	}
	accounts, err := readOAuthAccounts(ctx, tx, claims.Subject, cfg)
	if err != nil {
		writeOAuthAccountError(w, err)
		return
	}
	hasPassword := security.UsablePasswordHash(hash)
	if _, bound := accounts[provider]; !bound {
		writeAPIError(w, 404, "OAUTH_NOT_BOUND", "provider is not linked", 0, nil)
		return
	}
	if !canUnbindOAuth(provider, hasPassword, accounts) {
		writeAPIError(w, 409, "CANNOT_UNBIND_LAST_LOGIN_METHOD", "keep a password or another enabled login method", 0, nil)
		return
	}
	if provider == "wechat" {
		if _, err = tx.Exec(ctx, `delete from wechat_identities where user_id=$1`, claims.Subject); err != nil {
			writeOAuthAccountError(w, err)
			return
		}
	}
	if _, err = tx.Exec(ctx, `delete from oauth_accounts where user_id=$1 and provider=$2`, claims.Subject, provider); err != nil {
		writeOAuthAccountError(w, err)
		return
	}
	if err = auditOAuthAccountTx(ctx, tx, claims, provider, "oauth.unbind"); err != nil {
		writeOAuthAccountError(w, err)
		return
	}
	if err = tx.Commit(ctx); err != nil {
		writeOAuthAccountError(w, err)
		return
	}
	delete(accounts, provider)
	writeJSON(w, 200, oauthIdentities(cfg, hasPassword, accounts))
}
