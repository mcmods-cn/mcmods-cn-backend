package config

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"mcmods-cn-backend/internal/security"
)

// A process reads an immutable key set once. File and inline sources are
// mutually exclusive. A missing or broken mount must never select defaults.
func (cfg *Config) loadSecrets() {
	var problems []error
	read := func(name, fallback string) string {
		path := strings.TrimSpace(os.Getenv(name + "_FILE"))
		if path == "" {
			return getenv(name, fallback)
		}
		if strings.TrimSpace(os.Getenv(name)) != "" {
			problems = append(problems, fmt.Errorf("configure only one of %s and %s_FILE", name, name))
			return ""
		}
		value, err := readSecretFile(path)
		if err != nil {
			problems = append(problems, fmt.Errorf("%s_FILE must be a readable, nonempty regular file up to 64 KiB", name))
			return ""
		}
		return value
	}
	cfg.JWTSecret = read("JWT_SECRET", defaultDevelopmentJWTSecret)
	cfg.JWTSecretPrevious = read("JWT_SECRET_PREVIOUS", "")
	cfg.SettingsEncryptionKey = read("SETTINGS_ENCRYPTION_KEY", defaultDevelopmentSettingsEncryptionKey)
	cfg.SettingsEncryptionKeyPrevious = read("SETTINGS_ENCRYPTION_KEY_PREVIOUS", "")
	cfg.AntiAbuse.HMACSecret = read("ANTI_ABUSE_HMAC_SECRET", defaultDevelopmentAntiAbuseHMACSecret)
	cfg.AntiAbuse.HMACSecretPrevious = read("ANTI_ABUSE_HMAC_SECRET_PREVIOUS", "")
	cfg.AntiAbuse.IPHashSecret = read("ANTI_ABUSE_IP_HASH_SECRET", defaultDevelopmentAntiAbuseIPSecret)
	cfg.AntiAbuse.IPHashSecretPrevious = read("ANTI_ABUSE_IP_HASH_SECRET_PREVIOUS", "")
	cfg.Yggdrasil.PrivateKeyBase64 = read("YGGDRASIL_PRIVATE_KEY_BASE64", "")
	cfg.Yggdrasil.PreviousPublicKeyBase64 = read("YGGDRASIL_PUBLIC_KEY_BASE64_PREVIOUS", "")
	cfg.secretLoadErr = errors.Join(problems...)
}

func readSecretFile(path string) (string, error) {
	const maxBytes = 64 << 10
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxBytes {
		return "", errors.New("invalid secret file")
	}
	f, err := os.Open(path) // #nosec G304 -- the operator supplies the Secret mount path at startup.
	if err != nil {
		return "", err
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	err = errors.Join(err, f.Close())
	value := strings.TrimSpace(string(raw))
	if err != nil || len(raw) > maxBytes || value == "" || strings.ContainsRune(value, 0) {
		return "", errors.New("invalid secret file contents")
	}
	return value, nil
}

func (cfg Config) AllowDevelopmentKeys() bool {
	env := strings.ToLower(strings.TrimSpace(cfg.Env))
	return (env == "development" || env == "test") && !cfg.SharedMode()
}

func publishedSecret(value string) bool {
	switch value {
	case defaultDevelopmentJWTSecret, defaultDevelopmentSettingsEncryptionKey,
		defaultDevelopmentAntiAbuseHMACSecret, defaultDevelopmentAntiAbuseIPSecret,
		"change-this-to-a-long-random-string", "change-this-to-a-different-long-random-string":
		return true
	}
	return false
}

// ValidateSettingsRotation does not require the maintenance job to carry
// unrelated API signing keys. No published development key may rewrap data.
func (cfg Config) ValidateSettingsRotation(apply bool) error {
	current := strings.TrimSpace(cfg.SettingsEncryptionKey)
	previous := strings.TrimSpace(cfg.SettingsEncryptionKeyPrevious)
	var keyErr error
	if len(current) < 32 || publishedSecret(current) {
		keyErr = errors.New("SETTINGS_ENCRYPTION_KEY requires a non-example key of at least 32 bytes")
	} else if (apply || previous != "") && (len(previous) < 32 || publishedSecret(previous) || previous == current) {
		keyErr = errors.New("SETTINGS_ENCRYPTION_KEY_PREVIOUS requires a distinct non-example key of at least 32 bytes")
	}
	return errors.Join(cfg.secretLoadErr, cfg.validateRuntime(), keyErr)
}

func (cfg Config) validateSecrets() error {
	problems := []error{cfg.secretLoadErr}
	strict := !cfg.AllowDevelopmentKeys()
	seen := make(map[string]string)
	check := func(name, value string, enforce bool) {
		value = strings.TrimSpace(value)
		switch {
		case len(value) < 32:
			problems = append(problems, fmt.Errorf("%s must contain at least 32 characters", name))
		case enforce && publishedSecret(value):
			problems = append(problems, fmt.Errorf("%s must be changed from published development examples", name))
		case enforce && seen[value] != "":
			problems = append(problems, fmt.Errorf("%s and %s require independent secrets", name, seen[value]))
		default:
			seen[value] = name
		}
	}
	// Public presence uses the HMAC key even with mutation protection off.
	for _, item := range []struct {
		name, current, previous string
		required                bool
	}{
		{"JWT_SECRET", cfg.JWTSecret, cfg.JWTSecretPrevious, strict},
		{"SETTINGS_ENCRYPTION_KEY", cfg.SettingsEncryptionKey, cfg.SettingsEncryptionKeyPrevious, true},
		{"ANTI_ABUSE_HMAC_SECRET", cfg.AntiAbuse.HMACSecret, cfg.AntiAbuse.HMACSecretPrevious, strict || cfg.AntiAbuse.Enabled},
		{"ANTI_ABUSE_IP_HASH_SECRET", cfg.AntiAbuse.IPHashSecret, cfg.AntiAbuse.IPHashSecretPrevious, cfg.SharedMode() || cfg.AntiAbuse.Enabled},
	} {
		if item.required || item.previous != "" {
			check(item.name, item.current, strict || item.previous != "")
		}
		if item.previous != "" {
			check(item.name+"_PREVIOUS", item.previous, true)
		}
	}
	ygg := cfg.Yggdrasil
	if ygg.PrivateKeyBase64 == "" {
		if (strict && ygg.Enabled) || ygg.PreviousPublicKeyBase64 != "" {
			problems = append(problems, errors.New("YGGDRASIL_PRIVATE_KEY_BASE64 is required for a persistent signing key"))
		}
	} else if _, _, err := security.YggdrasilKeys(ygg.PrivateKeyBase64, ygg.PreviousPublicKeyBase64); err != nil {
		problems = append(problems, err)
	}
	return errors.Join(problems...)
}
