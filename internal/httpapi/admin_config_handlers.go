package httpapi

import (
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"mcmods-cn-backend/internal/config"
	"mcmods-cn-backend/internal/mailer"
	"mcmods-cn-backend/internal/security"
)

type mailConfigPayload struct {
	revision int64
	Enabled  bool   `json:"enabled"`
	Host     string `json:"host"`
	Port     int    `json:"port"`
	Username string `json:"username"`
	Password string `json:"password,omitempty"`
	From     string `json:"from"`
	UseTLS   bool   `json:"useTLS"`
}

type testMailRequest struct {
	Draft  *mailSettingsChange `json:"draft,omitempty"`
	To     string              `json:"to"`
	Locale string              `json:"locale,omitempty"`
}

func (s *Server) adminFeatures() map[string]bool {
	return map[string]bool{
		"contentReview":  true,
		"emailSystem":    true,
		"permissionRBAC": true,
		"oss":            true,
		"logSystem":      true,
		"ai":             true,
		"redis":          s.cfg.Redis.Enabled,
		"crawler":        false,
	}
}

func (s *Server) adminFeatureConfig(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.adminFeatures())
}

func (s *Server) adminAuthMethods() map[string]any {
	return map[string]any{
		"allowRegistration":        true,
		"emailPasswordLogin":       true,
		"usernamePasswordLogin":    true,
		"userIDPasswordLogin":      true,
		"emailCodeLogin":           true,
		"requireEmailVerification": true,
		"passwordMinLength":        security.MinPasswordBytes,
		"reservedUsernames":        slices.Sorted(maps.Keys(reservedUsernames)),
		"tokenTTLHours":            int(s.cfg.JWTTTL.Hours()),
	}
}

func (s *Server) adminAuthConfig(w http.ResponseWriter, r *http.Request) {
	cfg, err := s.oauthConfig(r.Context())
	if err != nil {
		writeAPIError(w, http.StatusServiceUnavailable, "OAUTH_SETTINGS_UNAVAILABLE", "third-party login settings are temporarily unavailable", 0, nil)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"auth": s.adminAuthMethods(), "oauth": redactOAuthConfig(cfg)})
}

func (s *Server) adminMailConfig(w http.ResponseWriter, r *http.Request) {
	cfg, err := s.mailConfigFromSettings(r.Context())
	if err != nil {
		writeAPIError(w, http.StatusServiceUnavailable, "MAIL_SETTINGS_UNAVAILABLE", "mail settings are temporarily unavailable", 0, nil)
		return
	}
	writeJSON(w, http.StatusOK, redactMailConfig(cfg))
}

func (s *Server) adminConfig(w http.ResponseWriter, r *http.Request) {
	claims := currentClaims(r)
	keys := []string{siteGeneralSettingKey, "mail.smtp", "auth.oauth", markdownConfigSettingKey, profileConfigSettingKey, yggdrasilSettingKey}
	if claimsAllow(claims, "ai.read") {
		keys = append(keys, "ai.config")
	}
	if claimsAllow(claims, "oss.read") {
		keys = append(keys, "oss.aliyun")
	}
	rows, err := s.db.Query(r.Context(), `select key,value,revision from system_settings where key=any($1)`, keys)
	if err != nil {
		writeError(w, 503, "configuration unavailable")
		return
	}
	type setting struct {
		Key      string
		Raw      []byte
		Revision int64
	}
	entries, err := pgx.CollectRows(rows, pgx.RowToStructByPos[setting])
	if err != nil {
		writeError(w, 503, "configuration unavailable")
		return
	}
	stored := map[string]setting{}
	for _, v := range entries {
		stored[v.Key] = v
	}
	read := func(key string) ([]byte, error) {
		v, ok := stored[key]
		if !ok {
			return nil, pgx.ErrNoRows
		}
		return v.Raw, nil
	}
	status := map[string]string{}
	result := map[string]any{"moduleStatus": status, "auth": s.adminAuthMethods(),
		"permissions": map[string]any{
			"mode":              "RBAC + user override",
			"temporaryGrant":    true,
			"auditLog":          true,
			"adminAccessPolicy": "require admin.access permission",
		},
		"database": map[string]any{
			"driver":  "PostgreSQL",
			"host":    s.cfg.DB.Host,
			"port":    s.cfg.DB.Port,
			"name":    s.cfg.DB.Name,
			"user":    s.cfg.DB.User,
			"sslMode": s.cfg.DB.SSLMode,
		},
		"features": s.adminFeatures(),
	}
	add := func(k string, value any, err error) {
		if err != nil {
			status[k] = "unavailable"
			return
		}
		status[k] = "available"
		result[k] = value
	}
	general, err := decodeSiteGeneralSetting(read(siteGeneralSettingKey))
	add("general", general, err)
	raw, e := read("mail.smtp")
	mail, err := mailSettingsValue(raw, stored["mail.smtp"].Revision, e, s.cfg.SMTP, s.cfg.SettingsEncryptionKey, s.cfg.SettingsEncryptionKeyPrevious)
	add("mail", redactMailConfig(mail), err)
	oauth, err := s.decodeOAuthSetting(read("auth.oauth"))
	add("oauth", redactOAuthConfig(oauth.oauthConfigPayload), err)
	markdown := defaultMarkdownConfig()
	raw, e = read(markdownConfigSettingKey)
	err = decodeOptionalSetting(raw, e, markdownConfigSettingKey, &markdown)
	if err == nil {
		markdown = normalizeMarkdownConfig(markdown)
	}
	add("markdown", markdown, err)
	profile := defaultProfileConfig()
	raw, e = read(profileConfigSettingKey)
	err = decodeOptionalSetting(raw, e, profileConfigSettingKey, &profile)
	if err == nil {
		profile = normalizeProfileConfig(profile)
	}
	add("profile", revisionedSetting(profile, stored[profileConfigSettingKey].Revision), err)
	ygg, err := s.decodeYggdrasilRuntime(read(yggdrasilSettingKey))
	if err != nil {
		status["yggdrasil"] = "unavailable"
	} else {
		add("yggdrasil", ygg.redacted(), nil)
	}
	if claimsAllow(claims, "ai.read") {
		raw, e = read("ai.config")
		ai, err := decodeAISetting(raw, e, s.cfg.SettingsEncryptionKey, s.cfg.SettingsEncryptionKeyPrevious)
		if err != nil {
			status["ai"] = "unavailable"
		} else {
			add("ai", ai.view(), nil)
		}
	}
	if claimsAllow(claims, "oss.read") {
		raw, e = read("oss.aliyun")
		oss, err := decodeOSSSetting(raw, e, s.cfg.SettingsEncryptionKey, s.cfg.SettingsEncryptionKeyPrevious)
		if err == nil {
			oss, err = s.checkOSSSetting(r.Context(), s.db, oss, nil)
		}
		if err != nil {
			status["oss"] = "unavailable"
		} else {
			add("oss", redactOSSConfig(oss), nil)
		}
	}
	writeJSON(w, http.StatusOK, result)
}

func (s *Server) updateMailConfig(w http.ResponseWriter, r *http.Request) {
	var request mailSettingsChange
	if err := decodeJSON(r, &request); err != nil {
		writeError(w, http.StatusBadRequest, "请求格式不正确")
		return
	}
	payload, err := s.saveMailConfig(r.Context(), request, currentClaims(r))
	if err != nil {
		switch {
		case errors.Is(err, pgx.ErrNoRows), errors.Is(err, errWriteAccountBanned):
			writeCurrentWriteActorFailure(w, err)
			return
		case errors.Is(err, errMailWriteForbidden):
			writeError(w, http.StatusForbidden, "permission denied")
			return
		case errors.Is(err, errMailInvalid), errors.Is(err, errMailChanged), errors.Is(err, errMailPasswordDecision):
			writeMailChangeError(w, err, payload)
			return
		case errors.Is(err, errMailSettingsUnavailable):
			writeAPIError(w, http.StatusServiceUnavailable, "MAIL_SETTINGS_UNAVAILABLE", "mail settings are temporarily unavailable", 0, nil)
			return
		}
		writeError(w, http.StatusInternalServerError, "保存邮件配置失败")
		return
	}
	s.invalidateSettingsCache(r.Context())
	writeJSON(w, http.StatusOK, redactMailConfig(payload))
}

func (s *Server) sendTestMail(w http.ResponseWriter, r *http.Request) {
	var req testMailRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "请求格式不正确")
		return
	}
	recipient, err := mailer.ParseMailbox(req.To)
	if err != nil {
		writeError(w, http.StatusBadRequest, "测试邮箱格式不正确")
		return
	}
	current, err := s.mailConfigFromSettings(r.Context())
	if err != nil {
		writeAPIError(w, http.StatusServiceUnavailable, "MAIL_SETTINGS_UNAVAILABLE", "mail settings are temporarily unavailable", 0, nil)
		return
	}
	source, payload := "active", current
	if req.Draft != nil {
		source = "draft"
		payload, _, err = req.Draft.prepare(current)
		if err != nil {
			writeMailChangeError(w, err, current)
			return
		}
	}
	active := mailer.New(smtpConfigFromPayload(payload))
	if !active.Enabled() {
		writeAPIError(w, 400, "MAIL_DISABLED", "SMTP is disabled", 0, nil)
		return
	}
	msg, err := smtpTestEmail(mailLocale(r, req.Locale), s.mailSiteName(r.Context()), recipient.Address, time.Now())
	if err == nil {
		err = active.SendMessage(r.Context(), req.To, msg, "")
	}
	if err != nil {
		slog.Warn("send admin test email", "error", err)
		writeAPIError(w, http.StatusServiceUnavailable, "MAIL_DELIVERY_FAILED", "mail delivery failed", 0, nil)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"sent": true, "saved": false, "source": source, "revision": current.revision})
}

func smtpConfigFromPayload(payload mailConfigPayload) config.SMTPConfig {
	return config.SMTPConfig{
		Enabled: payload.Enabled, Host: payload.Host, Port: payload.Port,
		Username: payload.Username, Password: payload.Password, From: payload.From, UseTLS: payload.UseTLS,
	}
}

func redactMailConfig(payload mailConfigPayload) map[string]any {
	return map[string]any{
		"enabled":     payload.Enabled,
		"host":        payload.Host,
		"port":        payload.Port,
		"username":    payload.Username,
		"from":        payload.From,
		"useTLS":      payload.UseTLS,
		"hasPassword": strings.TrimSpace(payload.Password) != "", "revision": payload.revision,
	}
}

func writeMailChangeError(w http.ResponseWriter, err error, current mailConfigPayload) {
	switch {
	case errors.Is(err, errMailChanged):
		writeAPIError(w, 409, "MAIL_CONFIG_CHANGED", err.Error(), 0, map[string]any{"current": redactMailConfig(current)})
	case errors.Is(err, errMailPasswordDecision):
		writeAPIError(w, 400, "MAIL_PASSWORD_DECISION_REQUIRED", err.Error(), 0, nil)
	default:
		writeAPIError(w, 400, "MAIL_CONFIG_INVALID", "expectedRevision and valid SMTP settings required", 0, nil)
	}
}
