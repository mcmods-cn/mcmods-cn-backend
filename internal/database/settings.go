package database

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"mcmods-cn-backend/internal/config"
	"mcmods-cn-backend/internal/queue"
	"mcmods-cn-backend/internal/security"
)

func LoadNATSConfig(ctx context.Context, db *pgxpool.Pool, fallback config.NATSConfig, settingsEncryptionKey string, previous ...string) (config.NATSConfig, error) {
	setting, err := ReadNATSConfig(ctx, db, fallback, settingsEncryptionKey, previous...)
	return setting.Config, err
}

type NATSConfigSetting struct {
	Config    config.NATSConfig
	Encrypted []byte
}

func ReadNATSConfig(ctx context.Context, db interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, fallback config.NATSConfig, settingsEncryptionKey string, previous ...string) (NATSConfigSetting, error) {
	var stored []byte
	err := db.QueryRow(ctx, `select value from system_settings where key = 'nats.config'`).Scan(&stored)
	if errors.Is(err, pgx.ErrNoRows) {
		return NATSConfigSetting{Config: queue.NormalizeConfig(fallback)}, nil
	}
	if err != nil {
		return NATSConfigSetting{}, err
	}
	plaintext, err := security.DecryptSetting(settingsEncryptionKey, stored, previous...)
	if err != nil {
		return NATSConfigSetting{}, err
	}
	cfg, err := decodeNATSConfig(plaintext, fallback)
	if err != nil {
		return NATSConfigSetting{}, err
	}
	return NATSConfigSetting{Config: cfg, Encrypted: stored}, nil
}

func decodeNATSConfig(raw []byte, fallback ...config.NATSConfig) (config.NATSConfig, error) {
	var stored config.NATSConfig
	if err := json.Unmarshal(raw, &stored); err != nil {
		return config.NATSConfig{}, err
	}
	if len(fallback) > 0 {
		defaults := queue.NormalizeConfig(fallback[0]).JetStream
		j := &stored.JetStream
		if j.Replicas == 0 {
			j.Replicas = defaults.Replicas
		}
		if j.MaxAge == 0 {
			j.MaxAge = defaults.MaxAge
		}
		if j.MaxBytes == 0 && j.NewStreamMaxBytes == 0 {
			j.MaxBytes = defaults.MaxBytes
		}
		if j.DeadLetterMaxAge == 0 {
			j.DeadLetterMaxAge = defaults.DeadLetterMaxAge
		}
		if j.DeadLetterMaxBytes == 0 {
			j.DeadLetterMaxBytes = defaults.DeadLetterMaxBytes
		}
	}
	if err := stored.JetStream.ValidateLimits(); err != nil {
		return config.NATSConfig{}, err
	}
	return queue.NormalizeConfig(stored), nil
}
