package httpapi

import (
	"context"

	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"net/http"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"mcmods-cn-backend/internal/config"
	"mcmods-cn-backend/internal/security"
)

const yggdrasilSettingKey = "minecraft.yggdrasil"

type yggdrasilSettingsPayload struct {
	Enabled           bool     `json:"enabled"`
	PublicBaseURL     string   `json:"publicBaseUrl"`
	TextureBaseURL    string   `json:"textureBaseUrl"`
	ServerName        string   `json:"serverName"`
	PrivateKeyBase64  string   `json:"privateKeyBase64,omitempty"`
	TrustedProxyCIDRs []string `json:"trustedProxyCidrs"`
	TokenTTLHours     int      `json:"tokenTtlHours"`
	MaxTokens         int      `json:"maxTokens"`
	JoinTTLSeconds    int      `json:"joinTtlSeconds"`
	TextureMaxBytes   int64    `json:"textureMaxBytes"`
}

type updateYggdrasilSettingsRequest struct {
	yggdrasilSettingsPayload
	RotatePrivateKey  bool   `json:"rotatePrivateKey"`
	RetirePreviousKey bool   `json:"retirePreviousKey"`
	Revision          string `json:"revision"`
}

// These fields are internal to the encrypted document. An ordinary settings
// edit must not pin a deployment-managed signing key in the database.
type storedYggdrasilSettings struct {
	yggdrasilSettingsPayload
	DeploymentKey           bool   `json:"deploymentKey,omitempty"`
	PreviousPublicKeyBase64 string `json:"previousPublicKeyBase64,omitempty"`
}

type yggdrasilRuntime struct {
	config        config.YggdrasilConfig
	service       *yggdrasilService
	revision      string
	deploymentKey bool
}

type yggdrasilRequestRuntimeKey struct{}

func writeYggdrasilSettingsUnavailable(w http.ResponseWriter) {
	writeAPIError(w, http.StatusServiceUnavailable, "YGGDRASIL_SETTINGS_UNAVAILABLE", "Yggdrasil settings are temporarily unavailable", 0, nil)
}

func (s *Server) getYggdrasilConfig(w http.ResponseWriter, r *http.Request) {
	runtime, err := s.readYggdrasilRuntime(r.Context(), s.db)
	if err != nil {
		writeYggdrasilSettingsUnavailable(w)
		return
	}
	writeJSON(w, http.StatusOK, runtime.redacted())
}

func (s *Server) updateYggdrasilConfig(w http.ResponseWriter, r *http.Request) {
	var request updateYggdrasilSettingsRequest
	if err := decodeJSON(r, &request); err != nil {
		writeError(w, http.StatusBadRequest, "invalid Yggdrasil settings")
		return
	}
	if request.Revision == "" {
		writeAPIError(w, http.StatusPreconditionRequired, "YGGDRASIL_CONFIG_REVISION_REQUIRED", "read the current Yggdrasil settings before saving", 0, nil)
		return
	}
	if !validLauncherTTLs(request.yggdrasilSettingsPayload) {
		writeError(w, 422, "tokenTtlHours must be 1..720 and joinTtlSeconds must be 5..300")
		return
	}
	next := yggdrasilConfigFromPayload(request.yggdrasilSettingsPayload)
	check := next
	check.Enabled = false
	if err := normalizeYggdrasilConfig(&check, s.cfg.Env); err != nil {
		writeError(w, 422, err.Error())
		return
	}
	if request.RotatePrivateKey {
		if request.RetirePreviousKey {
			writeError(w, 422, "cannot rotate and retire together")
			return
		}
		key, err := generateYggdrasilPrivateKey()
		if err != nil {
			writeError(w, 500, "failed to generate Yggdrasil signing key")
			return
		}
		next.PrivateKeyBase64 = key
	}
	ctx := r.Context()
	current, err := s.readYggdrasilRuntime(ctx, s.db)
	if err != nil {
		writeYggdrasilSettingsUnavailable(w)
		return
	}
	if request.Revision != current.revision {
		writeAPIError(w, http.StatusConflict, "YGGDRASIL_CONFIG_CONFLICT", "Yggdrasil settings changed since they were read", 0, nil)
		return
	}

	replace := request.RotatePrivateKey || strings.TrimSpace(next.PrivateKeyBase64) != ""
	if request.RetirePreviousKey && (replace || current.deploymentKey) {
		writeError(w, http.StatusUnprocessableEntity, "retire a database-managed verification key separately from signing key rotation")
		return
	}
	if strings.TrimSpace(next.PrivateKeyBase64) == "" {
		next.PrivateKeyBase64 = current.config.PrivateKeyBase64
		if next.PrivateKeyBase64 == "" && current.service != nil && current.service.privateKey != nil {
			encoded, err := encodeYggdrasilPrivateKey(current.service.privateKey)
			if err != nil {
				writeError(w, http.StatusInternalServerError, "failed to preserve Yggdrasil signing key")
				return
			}
			next.PrivateKeyBase64 = encoded
		}
	}
	if replace {
		next.PreviousPublicKeyBase64, err = current.verifierAfterRotation(strings.TrimSpace(next.PrivateKeyBase64))
		if err != nil {
			writeError(w, http.StatusUnprocessableEntity, "invalid Yggdrasil signing key")
			return
		}
	} else if !request.RetirePreviousKey {
		next.PreviousPublicKeyBase64 = current.config.PreviousPublicKeyBase64
	}
	if err := normalizeYggdrasilConfig(&next, s.cfg.Env); err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}

	serverConfig := s.cfg
	serverConfig.Yggdrasil = next
	nextService := newYggdrasilService(serverConfig)
	if next.Enabled && (nextService == nil || nextService.disabledReason != nil) {
		reason := "invalid Yggdrasil settings"
		if nextService != nil && nextService.disabledReason != nil {
			reason = nextService.disabledReason.Error()
		}
		writeError(w, http.StatusUnprocessableEntity, reason)
		return
	}
	if next.Enabled && next.PrivateKeyBase64 == "" && nextService.privateKey != nil {
		encoded, encodeErr := encodeYggdrasilPrivateKey(nextService.privateKey)
		if encodeErr != nil {
			writeError(w, http.StatusInternalServerError, "failed to persist Yggdrasil signing key")
			return
		}
		next.PrivateKeyBase64 = encoded
	}

	payload := storedYggdrasilSettings{
		yggdrasilSettingsPayload: yggdrasilPayloadFromConfig(next),
		DeploymentKey:            current.deploymentKey && !replace,
		PreviousPublicKeyBase64:  next.PreviousPublicKeyBase64,
	}
	if payload.DeploymentKey {
		payload.PrivateKeyBase64, payload.PreviousPublicKeyBase64 = "", ""
	}
	sealed, err := s.sealSystemSetting(payload)
	if err != nil {
		writeYggdrasilSettingsUnavailable(w)
		return
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		writeYggdrasilSettingsUnavailable(w)
		return
	}
	defer tx.Rollback(ctx)
	if _, err = tx.Exec(ctx, `select pg_advisory_xact_lock(hashtext($1))`, yggdrasilSettingKey); err != nil {
		writeYggdrasilSettingsUnavailable(w)
		return
	}
	// Preparing and parsing key material can be expensive. Serialize only
	// publication and compare the exact encrypted document used above.
	var latest []byte
	err = tx.QueryRow(ctx, `select value from system_settings where key=$1 for update`, yggdrasilSettingKey).Scan(&latest)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		writeYggdrasilSettingsUnavailable(w)
		return
	}
	if encryptedSettingRevision(latest) != request.Revision {
		writeAPIError(w, 409, "YGGDRASIL_CONFIG_CONFLICT", "Yggdrasil settings changed since they were read", 0, nil)
		return
	}
	var stored []byte
	if err = tx.QueryRow(ctx, `insert into system_settings(key,value,updated_by,updated_at)
		values($1,$2::jsonb,$3,now()) on conflict(key) do update set value=excluded.value,
		updated_by=excluded.updated_by,updated_at=now() returning value`, yggdrasilSettingKey, sealed, currentClaims(r).Subject).Scan(&stored); err != nil || tx.Commit(ctx) != nil {
		writeYggdrasilSettingsUnavailable(w)
		return
	}
	s.writeAppLog(ctx, "admin_operation", "info", "update_yggdrasil_config", next.ServerName, currentClaims(r).Subject, r, http.StatusOK, 0, map[string]any{
		"enabled": next.Enabled, "rotatedSigningKey": replace, "retiredVerificationKey": request.RetirePreviousKey,
	})
	receipt := yggdrasilRuntime{config: next, service: nextService, revision: encryptedSettingRevision(stored), deploymentKey: payload.DeploymentKey}
	writeJSON(w, http.StatusOK, receipt.redacted())
}

// The database selects the active document for each request. Only RSA parsing
// and decryption are cached, by the exact revision that was just read.
func (s *Server) readYggdrasilRuntime(ctx context.Context, reader databaseQuery) (*yggdrasilRuntime, error) {
	var stored []byte
	err := reader.QueryRow(ctx, `select value from system_settings where key=$1`, yggdrasilSettingKey).Scan(&stored)
	return s.decodeYggdrasilRuntime(stored, err)
}
func (s *Server) decodeYggdrasilRuntime(stored []byte, err error) (*yggdrasilRuntime, error) {
	if errors.Is(err, pgx.ErrNoRows) {
		cfg, service := s.yggdrasilRuntimeSnapshot()
		return &yggdrasilRuntime{config: cfg, service: service, revision: encryptedSettingRevision(nil), deploymentKey: cfg.PrivateKeyBase64 != ""}, nil
	}
	if err != nil {
		return nil, err
	}
	revision := encryptedSettingRevision(stored)
	s.yggMu.Lock()
	defer s.yggMu.Unlock()
	if cached := s.yggPersisted; cached != nil && cached.revision == revision {
		return cached, nil
	}
	var payload storedYggdrasilSettings
	if err = s.openSystemSetting(stored, &payload); err != nil {
		return nil, err
	}
	cfg := yggdrasilConfigFromPayload(payload.yggdrasilSettingsPayload)
	cfg.PreviousPublicKeyBase64 = payload.PreviousPublicKeyBase64
	if payload.DeploymentKey {
		if cfg.PrivateKeyBase64 != "" || cfg.PreviousPublicKeyBase64 != "" || s.cfg.Yggdrasil.PrivateKeyBase64 == "" {
			return nil, errors.New("invalid or missing Yggdrasil deployment key")
		}
		cfg.PrivateKeyBase64 = s.cfg.Yggdrasil.PrivateKeyBase64
		cfg.PreviousPublicKeyBase64 = s.cfg.Yggdrasil.PreviousPublicKeyBase64
	}
	if err = normalizeYggdrasilConfig(&cfg, s.cfg.Env); err != nil {
		return nil, err
	}
	if cfg.Enabled && cfg.PrivateKeyBase64 == "" {
		return nil, errors.New("stored Yggdrasil signing key is missing")
	}
	serverConfig := s.cfg
	serverConfig.Yggdrasil = cfg
	service := newYggdrasilService(serverConfig)
	if cfg.Enabled && service.disabledReason != nil {
		return nil, service.disabledReason
	}
	runtime := &yggdrasilRuntime{config: cfg, service: service, revision: revision, deploymentKey: payload.DeploymentKey}
	s.yggPersisted = runtime
	return runtime, nil
}

func (runtime *yggdrasilRuntime) verifierAfterRotation(next string) (string, error) {
	signer, err := parseYggdrasilPrivateKey(next)
	if err != nil {
		return "", err
	}
	var old *rsa.PrivateKey
	if runtime.service != nil {
		old = runtime.service.privateKey
	}
	if old == nil && runtime.config.PrivateKeyBase64 != "" {
		old, err = parseYggdrasilPrivateKey(runtime.config.PrivateKeyBase64)
		if err != nil {
			return "", err
		}
	}
	if old == nil {
		return "", nil
	}
	if old.PublicKey.Equal(&signer.PublicKey) {
		return runtime.config.PreviousPublicKeyBase64, nil
	}
	public, err := yggdrasilPublicPEM(&old.PublicKey)
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString([]byte(public)), nil
}

func (runtime *yggdrasilRuntime) redacted() map[string]any {
	cfg, service := runtime.config, runtime.service
	trustedProxyCIDRs := append([]string{}, cfg.TrustedProxyCIDRs...)
	available := cfg.Enabled && service != nil && service.privateKey != nil && service.disabledReason == nil
	disabledReason := ""
	if cfg.Enabled && service != nil && service.disabledReason != nil {
		disabledReason = service.disabledReason.Error()
	}
	return map[string]any{
		"revision":             runtime.revision,
		"enabled":              cfg.Enabled,
		"publicBaseUrl":        cfg.PublicBaseURL,
		"textureBaseUrl":       cfg.TextureBaseURL,
		"serverName":           cfg.ServerName,
		"trustedProxyCidrs":    trustedProxyCIDRs,
		"tokenTtlHours":        int(cfg.TokenTTL / time.Hour),
		"maxTokens":            cfg.MaxTokens,
		"joinTtlSeconds":       int(cfg.JoinTTL / time.Second),
		"textureMaxBytes":      cfg.TextureMaxBytes,
		"hasPrivateKey":        service != nil && service.privateKey != nil,
		"persistentPrivateKey": strings.TrimSpace(cfg.PrivateKeyBase64) != "",
		"deploymentSigningKey": runtime.deploymentKey,
		"hasPreviousPublicKey": cfg.PreviousPublicKeyBase64 != "",
		"available":            available,
		"disabledReason":       disabledReason,
	}
}

func validLauncherTTLs(p yggdrasilSettingsPayload) bool {
	return p.TokenTTLHours >= 1 && p.TokenTTLHours <= 720 && p.JoinTTLSeconds >= 5 && p.JoinTTLSeconds <= 300
}
func yggdrasilConfigFromPayload(payload yggdrasilSettingsPayload) config.YggdrasilConfig {
	if !validLauncherTTLs(payload) {
		return config.YggdrasilConfig{}
	}
	return config.YggdrasilConfig{
		Enabled:           payload.Enabled,
		PublicBaseURL:     payload.PublicBaseURL,
		TextureBaseURL:    payload.TextureBaseURL,
		ServerName:        payload.ServerName,
		PrivateKeyBase64:  payload.PrivateKeyBase64,
		TrustedProxyCIDRs: payload.TrustedProxyCIDRs,
		TokenTTL:          time.Duration(payload.TokenTTLHours) * time.Hour,
		MaxTokens:         payload.MaxTokens,
		JoinTTL:           time.Duration(payload.JoinTTLSeconds) * time.Second,
		TextureMaxBytes:   payload.TextureMaxBytes,
	}
}

func yggdrasilPayloadFromConfig(cfg config.YggdrasilConfig) yggdrasilSettingsPayload {
	return yggdrasilSettingsPayload{
		Enabled:           cfg.Enabled,
		PublicBaseURL:     cfg.PublicBaseURL,
		TextureBaseURL:    cfg.TextureBaseURL,
		ServerName:        cfg.ServerName,
		PrivateKeyBase64:  cfg.PrivateKeyBase64,
		TrustedProxyCIDRs: cfg.TrustedProxyCIDRs,
		TokenTTLHours:     int(cfg.TokenTTL / time.Hour),
		MaxTokens:         cfg.MaxTokens,
		JoinTTLSeconds:    int(cfg.JoinTTL / time.Second),
		TextureMaxBytes:   cfg.TextureMaxBytes,
	}
}

func normalizeYggdrasilConfig(cfg *config.YggdrasilConfig, environment string) error {
	cfg.PublicBaseURL = normalizedYggdrasilBaseURL(cfg.PublicBaseURL)
	cfg.TextureBaseURL = normalizedYggdrasilBaseURL(cfg.TextureBaseURL)
	cfg.ServerName = strings.TrimSpace(cfg.ServerName)
	cfg.PrivateKeyBase64 = strings.TrimSpace(cfg.PrivateKeyBase64)
	if cfg.ServerName == "" || utf8.RuneCountInString(cfg.ServerName) > 80 {
		return errors.New("yggdrasil server name must contain 1 to 80 characters")
	}
	proxies, err := normalizeYggdrasilProxyCIDRs(cfg.TrustedProxyCIDRs)
	if err != nil {
		return err
	}
	cfg.TrustedProxyCIDRs = proxies
	production := strings.EqualFold(strings.TrimSpace(environment), "production")
	if err = validateYggdrasilEndpoint(cfg.PublicBaseURL, "public API", production); err != nil {
		return err
	}
	if err = validateYggdrasilEndpoint(cfg.TextureBaseURL, "texture", production); err != nil {
		return err
	}
	if err = validateYggdrasilLimits(cfg.TokenTTL, cfg.JoinTTL, cfg.MaxTokens, cfg.TextureMaxBytes); err != nil {
		return err
	}
	if cfg.PrivateKeyBase64 != "" || cfg.PreviousPublicKeyBase64 != "" {
		if _, _, err = security.YggdrasilKeys(cfg.PrivateKeyBase64, cfg.PreviousPublicKeyBase64); err != nil {
			return err
		}
	} else if cfg.Enabled && production {
		return errors.New("yggdrasil signing key is required in production")
	}
	return nil
}

func normalizeYggdrasilProxyCIDRs(values []string) ([]string, error) {
	unique := make(map[string]struct{}, len(values))
	for _, raw := range values {
		value := strings.TrimSpace(raw)
		if value == "" {
			continue
		}
		if _, err := parseYggdrasilTrustedProxies([]string{value}); err != nil {
			return nil, err
		}
		unique[value] = struct{}{}
	}
	result := make([]string, 0, len(unique))
	for value := range unique {
		result = append(result, value)
	}
	sort.Strings(result)
	return result, nil
}

func generateYggdrasilPrivateKey() (string, error) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return "", err
	}
	return encodeYggdrasilPrivateKey(key)
}

func encodeYggdrasilPrivateKey(key *rsa.PrivateKey) (string, error) {
	if key == nil {
		return "", errors.New("missing RSA private key")
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})), nil
}

func cloneYggdrasilConfig(cfg config.YggdrasilConfig) config.YggdrasilConfig {
	cfg.TrustedProxyCIDRs = append([]string(nil), cfg.TrustedProxyCIDRs...)
	return cfg
}

func (s *Server) yggdrasilRuntimeSnapshot() (config.YggdrasilConfig, *yggdrasilService) {
	s.yggMu.Lock()
	defer s.yggMu.Unlock()
	if s.ygg == nil {
		s.ygg = newYggdrasilService(s.cfg)
	}
	return cloneYggdrasilConfig(s.cfg.Yggdrasil), s.ygg
}

func (s *Server) yggdrasilRequestSettings(ctx context.Context) (config.YggdrasilConfig, *yggdrasilService) {
	if runtime, ok := ctx.Value(yggdrasilRequestRuntimeKey{}).(*yggdrasilRuntime); ok {
		return runtime.config, runtime.service
	}
	return s.yggdrasilRuntimeSnapshot()
}
