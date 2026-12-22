package database

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"mcmods-cn-backend/internal/config"
	"mcmods-cn-backend/internal/security"
)

type SettingsKeyUsage struct {
	Encrypted int
	Previous  int
}

// CheckSettingsKeys verifies all persisted credentials before any worker or
// HTTP handler can interpret a decryption failure as a disabled integration.
func CheckSettingsKeys(ctx context.Context, db *pgxpool.Pool, cfg config.Config) error {
	_, _, err := inspectSettings(ctx, db, cfg, false)
	return err
}

type settingsReader interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}

// Match known documents even when a damaged envelope lost its version marker.
// Never rewrite plaintext settings or append-only audit evidence.
var encryptedSettingNames = []string{"ai.config", "mail.smtp", "nats.config", "oss.aliyun", "auth.oauth", "mods.import_sources", "minecraft.yggdrasil"}

const encryptedSettings = `select key,value from public.system_settings
	where key=any($1::text[])
	or (jsonb_typeof(value)='object' and value ? '_encryption')
	order by key`

type settingReplacement struct {
	key    string
	sealed []byte
}

func inspectSettings(ctx context.Context, reader settingsReader, cfg config.Config, reseal bool) (SettingsKeyUsage, []settingReplacement, error) {
	rows, err := reader.Query(ctx, encryptedSettings, encryptedSettingNames)
	if err != nil {
		return SettingsKeyUsage{}, nil, RedactedError("read encrypted settings", err)
	}
	defer rows.Close()
	var usage SettingsKeyUsage
	var replacements []settingReplacement
	var failures []error
	for rows.Next() {
		var name string
		var envelope []byte
		if err := rows.Scan(&name, &envelope); err != nil {
			return SettingsKeyUsage{}, nil, RedactedError("scan encrypted setting", err)
		}
		// OSS has a dedicated typed startup check. Rotation still scans all ciphertexts.
		if name == "oss.aliyun" && cfg.OSSGate != nil && cfg.OSSStartupPolicy == "capability" && !reseal {
			continue
		}
		raw, err := security.DecryptSetting(cfg.SettingsEncryptionKey, envelope)
		old := err != nil
		if old && cfg.SettingsEncryptionKeyPrevious != "" {
			raw, err = security.DecryptSetting(cfg.SettingsEncryptionKeyPrevious, envelope)
		}
		if err != nil || !json.Valid(raw) || !bytes.HasPrefix(bytes.TrimSpace(raw), []byte("{")) {
			stage := "json"
			if err != nil {
				stage = "authentication"
			}
			if !slices.Contains(encryptedSettingNames, name) {
				name = fmt.Sprintf("unknown-%x", sha256.Sum256([]byte(name)))[:20]
			}
			failures = append(failures, fmt.Errorf("encrypted setting failed authentication or decoding (%s, %s)", name, stage))
			continue
		}
		usage.Encrypted++
		if old {
			usage.Previous++
			if reseal {
				sealed, err := security.EncryptSetting(cfg.SettingsEncryptionKey, raw)
				if err != nil {
					return SettingsKeyUsage{}, nil, RedactedError("encrypt setting with active key", err)
				}
				replacements = append(replacements, settingReplacement{key: name, sealed: sealed})
			}
		}
	}
	if err := rows.Err(); err != nil {
		return SettingsKeyUsage{}, nil, RedactedError("read encrypted settings", err)
	}
	if len(failures) > 0 {
		return SettingsKeyUsage{}, nil, errors.Join(failures...)
	}
	return usage, replacements, nil
}

// RotateSettings returns the pre-operation count. Apply only after the last
// old-key writer has drained. The table lock excludes inserts as well as
// updates while rewrapping, but leaves normal readers unblocked.
func RotateSettings(ctx context.Context, db *pgxpool.Pool, cfg config.Config, apply bool) (result SettingsKeyUsage, resultErr error) {
	if err := cfg.ValidateSettingsRotation(apply); err != nil {
		return SettingsKeyUsage{}, err
	}
	options := pgx.TxOptions{AccessMode: pgx.ReadOnly}
	if apply {
		options.AccessMode = pgx.ReadWrite
	}
	tx, err := db.BeginTx(ctx, options)
	if err != nil {
		return SettingsKeyUsage{}, RedactedError("begin settings rotation", err)
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		if rollbackErr := tx.Rollback(cleanup); rollbackErr != nil && !errors.Is(rollbackErr, pgx.ErrTxClosed) {
			resultErr = errors.Join(resultErr, RedactedError("roll back settings rotation", rollbackErr))
		}
	}()
	if _, err = tx.Exec(ctx, `select set_config('search_path',$1,true),set_config('IntervalStyle','postgres',true),
		set_config('quote_all_identifiers','off',true),pg_advisory_xact_lock_shared(hashtext('mcmods-cn-schema-migrations'))`, applicationSearchPath); err != nil {
		return SettingsKeyUsage{}, RedactedError("acquire settings rotation schema lock", err)
	}
	if err = checkInstalledSchema(ctx, tx); err != nil {
		return SettingsKeyUsage{}, RedactedError("verify settings schema", err)
	}
	if apply {
		if _, err := tx.Exec(ctx, `lock table public.system_settings in share row exclusive mode`); err != nil {
			return SettingsKeyUsage{}, RedactedError("lock settings for rotation", err)
		}
	}
	usage, replacements, err := inspectSettings(ctx, tx, cfg, apply)
	if err != nil {
		return SettingsKeyUsage{}, err
	}
	for _, item := range replacements {
		cmd, err := tx.Exec(ctx, `update public.system_settings set value=$2::jsonb,updated_at=now() where key=$1`, item.key, item.sealed)
		if err != nil {
			return SettingsKeyUsage{}, RedactedError("write rotated setting", err)
		}
		if cmd.RowsAffected() != 1 {
			return SettingsKeyUsage{}, errors.New("rotated setting was not written")
		}
	}
	if apply {
		cfg.SettingsEncryptionKeyPrevious = ""
		after, _, err := inspectSettings(ctx, tx, cfg, false)
		if err != nil {
			return SettingsKeyUsage{}, err
		}
		if after.Encrypted != usage.Encrypted {
			return SettingsKeyUsage{}, errors.New("encrypted setting count changed during rotation")
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return SettingsKeyUsage{}, RedactedError("commit settings rotation", err)
	}
	return usage, nil
}
