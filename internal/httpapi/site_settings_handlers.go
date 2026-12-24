package httpapi

import (
	"context"

	"errors"
	"net/http"
	"regexp"
	"strings"
)

const siteGeneralSettingKey = "site.general"

var errSiteSettingsUnavailable = errors.New("stored site settings are unavailable")

var publicSiteLogoPathPattern = regexp.MustCompile(`^/site-assets/site-logo-([a-z0-9]{9})\.png$`)

type siteGeneralConfig struct {
	Revision int64  `json:"revision"`
	SiteName string `json:"siteName"`
	LogoURL  string `json:"logoUrl"`
}

func defaultSiteGeneralConfig() siteGeneralConfig {
	return siteGeneralConfig{Revision: 1, SiteName: "Mcmods-cn"}
}

func (s *Server) publicSiteGeneralConfig(w http.ResponseWriter, r *http.Request) {
	config, err := s.readSiteGeneralConfig(r.Context())
	if err != nil {
		writeAPIError(w, http.StatusServiceUnavailable, "SITE_SETTINGS_UNAVAILABLE", "site settings are temporarily unavailable", 0, nil)
		return
	}
	writeJSON(w, http.StatusOK, config)
}

func (s *Server) siteLogoUploadAccess(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) updateSiteGeneralConfig(w http.ResponseWriter, r *http.Request) {
	var payload siteGeneralConfig
	if decodeJSON(r, &payload) != nil {
		writeError(w, http.StatusBadRequest, "invalid site settings")
		return
	}
	if err := normalizeSiteGeneralConfig(&payload); err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	err := s.saveSiteGeneralConfig(r.Context(), &payload, currentClaims(r).Subject)
	if err != nil {
		var conflict *siteGeneralConflict
		if errors.As(err, &conflict) {
			writeAPIError(w, 409, "SITE_GENERAL_CONFLICT", "站点设置已更新，请核对当前版本", 0, conflict.Current)
			return
		}
		if errors.Is(err, errSiteRevisionRequired) {
			writeAPIError(w, 400, "SITE_REVISION_REQUIRED", "revision is required", 0, nil)
			return
		}
		if errors.Is(err, errSiteSettingsUnavailable) {
			writeAPIError(w, http.StatusServiceUnavailable, "SITE_SETTINGS_UNAVAILABLE", "site settings are temporarily unavailable", 0, nil)
			return
		}
		if errors.Is(err, errSiteLogoUnavailable) {
			writeAPIError(w, http.StatusUnprocessableEntity, "SITE_LOGO_UNAVAILABLE", "logo must reference an active safe shared site asset", 0, nil)
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to save site settings")
		return
	}
	s.invalidateSettingsCache(r.Context())
	writeJSON(w, http.StatusOK, payload)
}

func (s *Server) readSiteGeneralConfig(ctx context.Context) (siteGeneralConfig, error) {
	var raw []byte
	// An infrequently changed brand is one small authoritative read. A cached
	// old version on another replica must not point at a tombstoned old logo.
	err := s.db.QueryRow(ctx, `select value from system_settings where key=$1`, siteGeneralSettingKey).Scan(&raw)
	return decodeSiteGeneralSetting(raw, err)
}

func decodeSiteGeneralSetting(raw []byte, readErr error) (siteGeneralConfig, error) {
	config := defaultSiteGeneralConfig()
	if err := decodeOptionalSetting(raw, readErr, siteGeneralSettingKey, &config); err != nil {
		return config, errors.Join(errSiteSettingsUnavailable, err)
	}
	// Retain the configured name, but never use an obsolete instance-local
	// filename or an arbitrary external URL as a shared asset authority.
	if config.LogoURL != "" && !publicSiteLogoPathPattern.MatchString(strings.TrimSpace(config.LogoURL)) {
		config.LogoURL = ""
	}
	if err := normalizeSiteGeneralConfig(&config); err != nil {
		return defaultSiteGeneralConfig(), errors.Join(errSiteSettingsUnavailable, err)
	}
	return config, nil
}

func normalizeSiteGeneralConfig(config *siteGeneralConfig) error {
	config.SiteName = strings.TrimSpace(config.SiteName)
	config.LogoURL = strings.TrimSpace(config.LogoURL)
	if config.SiteName == "" || len([]rune(config.SiteName)) > 80 {
		return errors.New("siteName must contain 1 to 80 characters")
	}
	if config.LogoURL == "" {
		return nil
	}
	if !publicSiteLogoPathPattern.MatchString(config.LogoURL) {
		return errors.New("logoUrl must reference a versioned shared site logo")
	}
	return nil
}
