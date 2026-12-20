package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func validRotationTestConfig() Config {
	cfg := validActivityTestConfig()
	cfg.JWTSecret = "activity-fixture-jwt-signing-key-at-least-32"
	cfg.AntiAbuse.HMACSecret = "activity-fixture-visitor-key-at-least-32"
	cfg.AntiAbuse.IPHashSecret = "activity-fixture-ip-hash-key-at-least-32"
	return cfg
}

func TestSharedKeysRequiredEvenInDevelopment(t *testing.T) {
	for _, variant := range []Config{
		{Env: "development", ReplicaCount: 2},
		{Env: "test", ReplicaCount: 1, Shared: true},
		{Env: "development", ReplicaCount: 1, Role: "api"},
		{Env: "development", ReplicaCount: 1, Role: "worker"},
	} {
		cfg := variant
		cfg.JWTSecret = defaultDevelopmentJWTSecret
		cfg.SettingsEncryptionKey = defaultDevelopmentSettingsEncryptionKey
		cfg.AntiAbuse.HMACSecret = defaultDevelopmentAntiAbuseHMACSecret
		cfg.AntiAbuse.IPHashSecret = defaultDevelopmentAntiAbuseIPSecret
		cfg.Yggdrasil.Enabled = true
		err := cfg.Validate()
		for _, field := range []string{"JWT_SECRET", "SETTINGS_ENCRYPTION_KEY", "ANTI_ABUSE_HMAC_SECRET", "ANTI_ABUSE_IP_HASH_SECRET", "YGGDRASIL_PRIVATE_KEY_BASE64"} {
			if err == nil || !strings.Contains(err.Error(), field) {
				t.Errorf("role %q replicas=%d missing %s validation", cfg.Role, cfg.ReplicaCount, field)
			}
		}
	}
	local := validRotationTestConfig()
	local.Yggdrasil.Enabled = true
	if err := local.validateSecrets(); err != nil {
		t.Fatal(err)
	}
	for _, env := range []string{"production", "staging"} {
		local.Env = env
		if err := local.validateSecrets(); err == nil || !strings.Contains(err.Error(), "YGGDRASIL_PRIVATE_KEY_BASE64") {
			t.Fatalf("%s allowed a temporary Yggdrasil signer", env)
		}
	}
}

func TestPreviousKeysCannotWeakenProductionValidation(t *testing.T) {
	cfg := validRotationTestConfig()
	cfg.Env, cfg.FrontendOrigin = "production", "https://app.example.test"
	cfg.JWTSecretPrevious = "old-signing-secret-for-tokens-at-least-32-bytes"
	cfg.SettingsEncryptionKeyPrevious = "old-encryption-secret-for-config-at-least-32-bytes"
	cfg.AntiAbuse.HMACSecretPrevious = "old-hmac-secret-for-proofs-at-least-32-bytes"
	cfg.AntiAbuse.IPHashSecretPrevious = "old-hmac-secret-for-fingerprints-at-least-32-bytes"
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	cfg.JWTSecretPrevious = cfg.JWTSecret
	cfg.AntiAbuse.HMACSecretPrevious = defaultDevelopmentAntiAbuseHMACSecret
	cfg.SettingsEncryptionKeyPrevious = cfg.AntiAbuse.HMACSecretPrevious
	cfg.AntiAbuse.IPHashSecretPrevious = "short"
	cfg.Yggdrasil.PrivateKeyBase64 = "corrupt-key"
	err := cfg.Validate()
	for _, field := range []string{"JWT_SECRET_PREVIOUS", "SETTINGS_ENCRYPTION_KEY_PREVIOUS", "ANTI_ABUSE_HMAC_SECRET_PREVIOUS", "ANTI_ABUSE_IP_HASH_SECRET_PREVIOUS", "YGGDRASIL_PRIVATE_KEY_BASE64"} {
		if err == nil || !strings.Contains(err.Error(), field) {
			t.Errorf("invalid %s accepted", field)
		}
	}
}

func TestSecretMountRequiresSingleReadableSource(t *testing.T) {
	dir := t.TempDir()
	cfg := validActivityTestConfig()
	cfg.Env = "production"
	names := []string{"JWT_SECRET", "SETTINGS_ENCRYPTION_KEY", "ANTI_ABUSE_HMAC_SECRET", "ANTI_ABUSE_IP_HASH_SECRET"}
	for _, base := range names {
		for _, name := range []string{base, base + "_PREVIOUS"} {
			t.Setenv(name, "")
			path := filepath.Join(dir, name)
			t.Setenv(name+"_FILE", path)
			if err := os.WriteFile(path, []byte("  synthetic-test-material-for-key-"+name+"\n"), 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, name := range []string{"YGGDRASIL_PRIVATE_KEY_BASE64", "YGGDRASIL_PUBLIC_KEY_BASE64_PREVIOUS"} {
		t.Setenv(name, "")
		t.Setenv(name+"_FILE", "")
	}
	cfg.loadSecrets()
	if err := cfg.validateSecrets(); err != nil || cfg.JWTSecretPrevious != "synthetic-test-material-for-key-JWT_SECRET_PREVIOUS" {
		t.Fatalf("valid mounted key set failed validation: %v", err)
	}
	t.Setenv("JWT_SECRET", "conflicting-inline-material")
	t.Setenv("ANTI_ABUSE_IP_HASH_SECRET_FILE", filepath.Join(dir, "missing"))
	t.Setenv("SETTINGS_ENCRYPTION_KEY_PREVIOUS_FILE", dir)
	empty := filepath.Join(dir, "empty")
	if err := os.WriteFile(empty, []byte(" \n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ANTI_ABUSE_HMAC_SECRET_FILE", empty)
	cfg.loadSecrets()
	err := cfg.validateSecrets()
	if err == nil || strings.Contains(err.Error(), dir) || strings.Contains(err.Error(), "conflicting-inline-material") {
		t.Fatal("invalid mount was accepted or leaked sensitive details")
	}
	for _, name := range []string{"JWT_SECRET_FILE", "ANTI_ABUSE_IP_HASH_SECRET_FILE", "SETTINGS_ENCRYPTION_KEY_PREVIOUS_FILE", "ANTI_ABUSE_HMAC_SECRET_FILE"} {
		if !strings.Contains(err.Error(), name) {
			t.Errorf("missing error for %s", name)
		}
	}
}
