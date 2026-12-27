package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

const siteGeneralSettingKey = "site.general"

var errSiteSettingsUnavailable = errors.New("stored site settings are unavailable")
var errInvalidFiling = errors.New("filing numbers must be at most 128 characters and links must be valid HTTPS URLs of at most 2048 bytes")

var publicSiteLogoPathPattern = regexp.MustCompile(`^/site-assets/site-logo-([a-z0-9]{9})\.png$`)
var filingHostLabel = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?$`)

type siteGeneralConfig struct {
	Revision             int64  `json:"revision"`
	SiteName             string `json:"siteName"`
	LogoURL              string `json:"logoUrl"`
	ICPNumber            string `json:"icpNumber"`
	ICPURL               string `json:"icpUrl"`
	PublicSecurityNumber string `json:"publicSecurityNumber"`
	PublicSecurityURL    string `json:"publicSecurityUrl"`
}

// An older admin form knows only the brand fields. Apply omissions against
// the locked revision so changing a logo cannot erase either filing.
type siteFilingUpdate struct {
	ICPNumber            filingString `json:"icpNumber"`
	ICPURL               filingString `json:"icpUrl"`
	PublicSecurityNumber filingString `json:"publicSecurityNumber"`
	PublicSecurityURL    filingString `json:"publicSecurityUrl"`
}

type filingString struct {
	value   string
	present bool
}

func (f *filingString) UnmarshalJSON(raw []byte) error {
	if string(raw) == "null" {
		return errInvalidFiling
	}
	f.present = true
	return json.Unmarshal(raw, &f.value)
}

func (u siteFilingUpdate) preserveOmitted(c *siteGeneralConfig, previous siteGeneralConfig) {
	if !u.ICPNumber.present {
		c.ICPNumber = previous.ICPNumber
	}
	if !u.ICPURL.present && (!u.ICPNumber.present || c.ICPNumber != "") {
		c.ICPURL = previous.ICPURL
	}
	if !u.PublicSecurityNumber.present {
		c.PublicSecurityNumber = previous.PublicSecurityNumber
	}
	if !u.PublicSecurityURL.present && (!u.PublicSecurityNumber.present || c.PublicSecurityNumber != "") {
		c.PublicSecurityURL = previous.PublicSecurityURL
	}
}

// Store an empty URL as the default selection, and resolve it on display.
func (c siteGeneralConfig) forDisplay() siteGeneralConfig {
	if c.ICPNumber != "" && c.ICPURL == "" {
		c.ICPURL = "https://beian.miit.gov.cn/"
	}
	if c.PublicSecurityNumber != "" && c.PublicSecurityURL == "" {
		c.PublicSecurityURL = "https://beian.mps.gov.cn/"
	}
	return c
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
	writeJSON(w, http.StatusOK, config.forDisplay())
}

func (s *Server) siteLogoUploadAccess(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) updateSiteGeneralConfig(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Revision int64  `json:"revision"`
		SiteName string `json:"siteName"`
		LogoURL  string `json:"logoUrl"`
		siteFilingUpdate
	}
	if decodeJSON(r, &input) != nil {
		writeError(w, http.StatusBadRequest, "invalid site settings")
		return
	}
	payload := siteGeneralConfig{
		Revision: input.Revision, SiteName: input.SiteName, LogoURL: input.LogoURL,
		ICPNumber: input.ICPNumber.value, ICPURL: input.ICPURL.value,
		PublicSecurityNumber: input.PublicSecurityNumber.value, PublicSecurityURL: input.PublicSecurityURL.value,
	}
	if err := normalizeSiteGeneralConfig(&payload); err != nil {
		if errors.Is(err, errInvalidFiling) {
			writeAPIError(w, http.StatusBadRequest, "SITE_FILING_INVALID", err.Error(), 0, nil)
			return
		}
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	err := s.saveSiteGeneralConfig(r.Context(), &payload, input.siteFilingUpdate, currentClaims(r).Subject)
	if err != nil {
		var conflict *siteGeneralConflict
		if errors.As(err, &conflict) {
			writeAPIError(w, 409, "SITE_GENERAL_CONFLICT", "站点设置已更新，请核对当前版本", 0, conflict.Current.forDisplay())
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
	writeJSON(w, http.StatusOK, payload.forDisplay())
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
	if config.LogoURL != "" && !publicSiteLogoPathPattern.MatchString(config.LogoURL) {
		return errors.New("logoUrl must reference a versioned shared site logo")
	}
	return config.normalizeFilings()
}

func (c *siteGeneralConfig) normalizeFilings() error {
	for _, number := range []*string{&c.ICPNumber, &c.PublicSecurityNumber} {
		*number = strings.TrimSpace(*number)
		if utf8.RuneCountInString(*number) > 128 || strings.IndexFunc(*number, unicode.IsControl) >= 0 {
			return errInvalidFiling
		}
	}
	for _, link := range []*string{&c.ICPURL, &c.PublicSecurityURL} {
		if strings.IndexFunc(*link, unicode.IsControl) >= 0 {
			return errInvalidFiling
		}
		*link = strings.TrimSpace(*link)
		if *link != "" && !validFilingURL(*link) {
			return errInvalidFiling
		}
	}
	return nil
}

func validFilingURL(value string) bool {
	if len(value) > 2048 || !strings.HasPrefix(value, "https://") || strings.ContainsAny(value, `\<>"`) || strings.IndexFunc(value, unicode.IsSpace) >= 0 {
		return false
	}
	u, err := url.Parse(value)
	if err != nil || u.User != nil || u.Hostname() == "" || strings.HasSuffix(u.Host, ":") {
		return false
	}
	decoded, err := url.PathUnescape(value)
	if err != nil || strings.IndexFunc(decoded, unicode.IsControl) >= 0 {
		return false
	}
	if port := u.Port(); port != "" {
		if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
			return false
		}
	}
	host := u.Hostname()
	if ip, err := netip.ParseAddr(host); err == nil {
		return ip.Zone() == "" && ip.Is6() == strings.HasPrefix(u.Host, "[")
	}
	if len(host) > 253 || strings.HasPrefix(u.Host, "[") || strings.Trim(host, "0123456789.") == "" {
		return false
	}
	for label := range strings.SplitSeq(host, ".") {
		if !filingHostLabel.MatchString(label) {
			return false
		}
	}
	return true
}
