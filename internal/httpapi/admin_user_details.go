package httpapi

import (
	"context"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5"

	"mcmods-cn-backend/internal/domain"
	"mcmods-cn-backend/internal/security"
)

type adminUserDetailsResponse struct {
	User              domain.User               `json:"user"`
	Timezone          string                    `json:"timezone"`
	PrimaryLanguage   string                    `json:"primaryLanguage"`
	SecondaryLanguage string                    `json:"secondaryLanguage"`
	OAuthProviders    []string                  `json:"oauthProviders"`
	RootPermissions   []security.PermissionRule `json:"rootPermissions,omitempty"`
}

type adminUserLoginDetails struct {
	At          string `json:"at"`
	IP          string `json:"ip"`
	CountryCode string `json:"countryCode"`
	City        string `json:"city"`
	UserAgent   string `json:"userAgent"`
}

func (s *Server) adminUserDetails(w http.ResponseWriter, r *http.Request) {
	identity, ok := s.pathUserIdentity(w, r)
	if !ok {
		return
	}

	details, err := s.loadAdminUserDetails(r.Context(), identity.InternalID)
	if err != nil {
		if err == pgx.ErrNoRows {
			writeError(w, http.StatusNotFound, "用户不存在")
			return
		}
		writeError(w, http.StatusInternalServerError, "读取用户详情失败")
		return
	}
	if !claimsAllow(currentClaims(r), "permission.read") {
		details.RootPermissions = nil
	}
	w.Header().Set("Cache-Control", "private, no-store")
	writeJSON(w, http.StatusOK, details)
}

func (s *Server) loadAdminUserDetails(ctx context.Context, userID int64) (adminUserDetailsResponse, error) {
	var result adminUserDetailsResponse
	result.OAuthProviders = []string{}
	err := s.db.QueryRow(
		ctx,
		`select id, public_id, username, case when email='' then '' else left(email,1)||'***' end,email_verified,status,created_at,last_login_at,
 timezone,preferred_content_language,secondary_content_language
  from users where id = $1`,
		userID,
	).Scan(
		&result.User.ID,
		&result.User.PublicID,
		&result.User.Username,
		&result.User.Email,
		&result.User.EmailVerified,
		&result.User.Status,
		&result.User.CreatedAt,
		&result.User.LastLoginAt,
		&result.Timezone,
		&result.PrimaryLanguage,
		&result.SecondaryLanguage,
	)
	if err != nil {
		return result, err
	}

	roles, permissions, err := s.resolveUserRootPermissions(ctx, userID)
	if err != nil {
		return result, err
	}
	result.User.RoleCodes = roles
	result.RootPermissions = permissions

	providerRows, err := s.db.Query(ctx, `select provider from oauth_accounts where user_id = $1 order by provider`, userID)
	if err != nil {
		return result, err
	}
	for providerRows.Next() {
		var provider string
		if err := providerRows.Scan(&provider); err != nil {
			providerRows.Close()
			return result, err
		}
		result.OAuthProviders = append(result.OAuthProviders, provider)
	}
	if err := providerRows.Err(); err != nil {
		providerRows.Close()
		return result, err
	}
	providerRows.Close()

	return result, nil
}

func (s *Server) adminUserDiagnostics(w http.ResponseWriter, r *http.Request) {
	identity, ok := s.pathUserIdentity(w, r)
	if !ok {
		return
	}
	var req struct {
		Purpose string `json:"purpose"`
	}
	if decodeJSON(r, &req) != nil || len(strings.TrimSpace(req.Purpose)) < 3 || len(req.Purpose) > 500 {
		writeError(w, 400, "请填写查询用途")
		return
	}
	tx, err := s.db.BeginTx(r.Context(), pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
	if err != nil {
		writeError(w, 503, "诊断不可用")
		return
	}
	defer tx.Rollback(r.Context())
	if !requireGovernancePermissions(w, r, tx, "user.read", "user.diagnostics.read") {
		return
	}
	var email, country, ip, cc, city string
	var last *adminUserLoginDetails
	err = tx.QueryRow(r.Context(), `select email,country,registration_ip,registration_country_code,registration_city,
 (select jsonb_build_object('at',created_at,'ip',ip,'countryCode',country_code,'city',city,'userAgent',user_agent)
 from user_login_logs where user_id=u.id and success order by created_at desc,id desc limit 1)
 from users u where id=$1`, identity.InternalID).Scan(&email, &country, &ip, &cc, &city, &last)
	if err != nil || recordAdminOperation(r, tx, "read_user_diagnostics", identity.PublicID, http.StatusOK, map[string]any{"purpose": strings.TrimSpace(req.Purpose)}) != nil || tx.Commit(r.Context()) != nil {
		writeError(w, 503, "诊断不可用")
		return
	}
	skipRequestActivity(r)
	w.Header().Set("Cache-Control", "private, no-store")
	writeJSON(w, 200, map[string]any{"email": email, "country": country, "registrationIp": ip, "registrationCountryCode": cc, "registrationCity": city, "lastLogin": last})
}
