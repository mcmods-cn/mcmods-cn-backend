package httpapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"

	"github.com/jackc/pgx/v5"
)

func ossEditRevision(payload ossConfigPayload) string {
	return hex.EncodeToString(payload.revision[:])
}

type OSSConfigError struct {
	State string
	Cause error
}

func (e *OSSConfigError) Error() string        { return "OSS configuration unavailable (" + e.State + ")" }
func (e *OSSConfigError) Unwrap() error        { return e.Cause }
func (e *OSSConfigError) Is(target error) bool { return target == errOSSConfigurationUnavailable }
func OSSFailureState(err error) string {
	var e *OSSConfigError
	if errors.As(err, &e) {
		return e.State
	}
	return "lifecycle_policy_error"
}

// Optional image rendering may omit a URL on failure. File operations use
// the error-returning reader and must match a validated revision.
func (s *Server) ossConfigFromSettings(ctx context.Context) ossConfigPayload {
	return s.ossConfigFromSettingsWithQueryer(ctx, s.db)
}

type ossConfigQueryRower interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

func (s *Server) ossConfigFromSettingsWithQueryer(ctx context.Context, db ossConfigQueryRower) ossConfigPayload {
	payload, err := s.ossConfigFromSettingsStrictWithQueryer(ctx, db)
	if err != nil {
		return ossConfigPayload{failure: err}
	}
	return payload
}

func (s *Server) ossConfigFromSettingsStrictWithQueryer(ctx context.Context, db ossConfigQueryRower) (ossConfigPayload, error) {
	cfg, err := readOSSConfig(ctx, db, s.cfg.SettingsEncryptionKey, s.cfg.SettingsEncryptionKeyPrevious)
	return s.checkOSSSetting(ctx, db, cfg, err)
}
func (s *Server) checkOSSSetting(ctx context.Context, db ossConfigQueryRower, cfg ossConfigPayload, err error) (ossConfigPayload, error) {
	cfg.environment = s.cfg.Env
	gate := s.cfg.OSSGate
	if err != nil {
		return cfg, err
	}
	if gate != nil && cfg.Enabled {
		health := gate.Health()
		if health.State == "ready" && health.Revision != cfg.revision {
			// A snapshot may straddle a committed settings swap. Wait only for
			// publication, then re-read both identities before issuing a capability.
			gate.Switch.RLock()
			gate.Switch.RUnlock()
			cfg, err = readOSSConfig(ctx, db, s.cfg.SettingsEncryptionKey, s.cfg.SettingsEncryptionKeyPrevious)
			if err != nil {
				return cfg, err
			}
			health = gate.Health()
		}
		if health.State != "ready" || health.Revision != cfg.revision {
			state := health.State
			if state == "ready" || state == "unconfigured" || state == "disabled" {
				state = "lifecycle_policy_error"
			}
			return ossConfigPayload{}, &OSSConfigError{state, errOSSConfigurationUnavailable}
		}
	}
	cfg.environment = s.cfg.Env
	return cfg, validateStoredOrigin(cfg, s.cfg.Env)
}

func readOSSConfig(ctx context.Context, db ossConfigQueryRower, encryptionKey string, previous ...string) (ossConfigPayload, error) {
	var raw []byte
	err := db.QueryRow(ctx, `select value from system_settings where key = 'oss.aliyun'`).Scan(&raw)
	return decodeOSSSetting(raw, err, encryptionKey, previous...)
}
func decodeOSSSetting(raw []byte, err error, encryptionKey string, previous ...string) (ossConfigPayload, error) {
	payload := defaultOSSConfig()
	if errors.Is(err, pgx.ErrNoRows) {
		return payload, nil
	}
	if err != nil {
		return ossConfigPayload{}, &OSSConfigError{"read_error", err}
	}
	// A stored JSON null or an incomplete document must never inherit the
	// disabled default, even when the envelope itself decrypts successfully.
	stored := struct {
		*ossConfigPayload
		Enabled *bool `json:"enabled"`
	}{ossConfigPayload: &payload}
	if err := openSettingJSON(encryptionKey, raw, &stored, previous...); err != nil {
		return ossConfigPayload{}, &OSSConfigError{"decrypt_error", err}
	}
	if stored.Enabled == nil {
		return ossConfigPayload{}, &OSSConfigError{"decrypt_error", errors.New("OSS enabled flag missing")}
	}
	payload.Enabled = *stored.Enabled
	if payload.Enabled && !validOSSRoot(payload.Prefix) {
		return ossConfigPayload{}, &OSSConfigError{"origin_policy_error", errInvalidOSSEndpoint}
	}
	payload = normalizeOSSConfig(payload)
	payload.revision = sha256.Sum256(raw)
	if payload.DownloadURLTTLMinutes <= 0 {
		payload.DownloadURLTTLMinutes = 10
	}
	return payload, nil
}
