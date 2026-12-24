package database

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"mcmods-cn-backend/internal/config"
	"mcmods-cn-backend/internal/security"
)

func TestSettingsRotationIsAtomicAndIdempotentIntegration(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	db := newBaselineTestDatabase(t, ctx)
	if err := Initialize(ctx, db); err != nil {
		t.Fatal(err)
	}
	cfg := config.Load()
	cfg.SettingsEncryptionKey = "current-synthetic-settings-encryption-key"
	cfg.SettingsEncryptionKeyPrevious = "previous-synthetic-settings-encryption-key"
	payload := []byte(`{"secret":"sensitive-material-never-logged"}`)
	insert := func(name, key string) {
		t.Helper()
		value, err := security.EncryptSetting(key, payload)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(ctx, `insert into system_settings(key,value) values($1,$2::jsonb)`, name, value); err != nil {
			t.Fatal(err)
		}
	}
	read := func(name string) []byte {
		t.Helper()
		var data []byte
		if err := db.QueryRow(ctx, `select value from system_settings where key=$1`, name).Scan(&data); err != nil {
			t.Fatal(err)
		}
		return data
	}
	insert("mail.smtp", cfg.SettingsEncryptionKeyPrevious)
	insert("nats.config", cfg.SettingsEncryptionKey)
	if _, err := db.Exec(ctx, `insert into system_settings(key,value) values ('unrelated','{"enabled":true}')`); err != nil {
		t.Fatal(err)
	}
	before, current, unrelated := read("mail.smtp"), read("nats.config"), read("unrelated")
	if err := CheckSettingsKeys(ctx, db, cfg); err != nil {
		t.Fatal(err)
	}
	if usage, err := RotateSettings(ctx, db, cfg, false); err != nil || usage.Encrypted != 2 || usage.Previous != 1 || !bytes.Equal(before, read("mail.smtp")) {
		t.Fatalf("read-only check changed data or returned wrong totals: %+v %v", usage, err)
	}
	if _, err := db.Exec(ctx, `insert into system_settings(key,value) values('oss.aliyun','{"secret":"sensitive-material-never-logged"}')`); err != nil {
		t.Fatal(err)
	}
	if err := CheckSettingsKeys(ctx, db, cfg); err == nil {
		t.Fatal("accepted missing encryption marker")
	}
	if _, err := RotateSettings(ctx, db, cfg, true); err == nil || strings.Contains(err.Error(), "sensitive-material") || !bytes.Equal(before, read("mail.smtp")) {
		t.Fatal("corrupt row did not cause a redacted atomic failure")
	}
	if _, err := db.Exec(ctx, `delete from system_settings where key='oss.aliyun'`); err != nil {
		t.Fatal(err)
	}
	insert("oss.aliyun", "third-synthetic-settings-encryption-key")
	insert("ai.config", "third-synthetic-settings-encryption-key")
	insert("unknown-private-name", "third-synthetic-settings-encryption-key")
	if _, err := RotateSettings(ctx, db, cfg, true); err == nil || !bytes.Equal(before, read("mail.smtp")) ||
		!strings.Contains(err.Error(), "oss.aliyun, authentication") || !strings.Contains(err.Error(), "ai.config, authentication") ||
		!strings.Contains(err.Error(), "unknown-") || strings.Contains(err.Error(), "private-name") || strings.Contains(err.Error(), "sensitive-material") {
		t.Fatal("expected all failing known settings and a redacted unknown key, without partial re-encryption")
	}
	if _, err := db.Exec(ctx, `delete from system_settings where key in ('oss.aliyun','ai.config','unknown-private-name')`); err != nil {
		t.Fatal(err)
	}
	if usage, err := RotateSettings(ctx, db, cfg, true); err != nil || usage.Encrypted != 2 || usage.Previous != 1 {
		t.Fatalf("apply: %+v %v", usage, err)
	}
	after := read("mail.smtp")
	if bytes.Equal(before, after) || !bytes.Equal(current, read("nats.config")) || !bytes.Equal(unrelated, read("unrelated")) {
		t.Fatal("rotation changed more or fewer documents than expected")
	}
	if data, err := security.DecryptSetting(cfg.SettingsEncryptionKey, after); err != nil || !bytes.Equal(data, payload) {
		t.Fatalf("encrypted payload changed: %v", err)
	}
	if usage, err := RotateSettings(ctx, db, cfg, true); err != nil || usage.Previous != 0 || !bytes.Equal(after, read("mail.smtp")) {
		t.Fatalf("repeat rotation was not idempotent: %+v %v", usage, err)
	}
	cfg.SettingsEncryptionKeyPrevious = ""
	if err := CheckSettingsKeys(ctx, db, cfg); err != nil {
		t.Fatal(err)
	}
	if _, err := RotateSettings(ctx, db, cfg, true); err == nil {
		t.Fatal("apply accepted a missing previous key")
	}
}
