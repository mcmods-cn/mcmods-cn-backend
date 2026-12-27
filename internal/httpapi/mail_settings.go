package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"

	"mcmods-cn-backend/internal/config"
	"mcmods-cn-backend/internal/mailer"
	"mcmods-cn-backend/internal/security"
)

var (
	errMailChanged             = errors.New("SMTP settings changed")
	errMailInvalid             = errors.New("invalid SMTP configuration")
	errMailSettingsUnavailable = errors.New("mail settings are unavailable")
	errMailPasswordDecision    = errors.New("choose a new SMTP password or clear the saved password")
	errMailWriteForbidden      = errors.New("changing SMTP settings requires mail.write")
)

type mailSettingsReader interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

func readMailSettings(ctx context.Context, db mailSettingsReader, fallback config.SMTPConfig, key string, previous ...string) (mailConfigPayload, error) {
	var raw []byte
	var revision int64
	err := db.QueryRow(ctx, `select value,revision from system_settings where key='mail.smtp'`).Scan(&raw, &revision)
	return mailSettingsValue(raw, revision, err, fallback, key, previous...)
}

func mailSettingsValue(raw []byte, revision int64, err error, fallback config.SMTPConfig, key string, previous ...string) (mailConfigPayload, error) {
	if errors.Is(err, pgx.ErrNoRows) {
		return mailConfigPayload{Enabled: fallback.Enabled, Host: fallback.Host, Port: fallback.Port, Username: fallback.Username, Password: fallback.Password, From: fallback.From, UseTLS: fallback.UseTLS}, nil
	}
	if err != nil {
		return mailConfigPayload{}, fmt.Errorf("%w: %w", errMailSettingsUnavailable, err)
	}
	payload, err := decodeMailSettings(raw, key, previous...)
	payload.revision = revision
	return payload, err
}

func decodeMailSettings(raw []byte, key string, previous ...string) (mailConfigPayload, error) {
	raw, err := security.DecryptSetting(key, raw, previous...)
	if err != nil {
		return mailConfigPayload{}, fmt.Errorf("%w: %w", errMailSettingsUnavailable, err)
	}
	// A stored value is authoritative, not an overlay on an enabled fallback.
	if trimmed := strings.TrimSpace(string(raw)); !strings.HasPrefix(trimmed, "{") {
		return mailConfigPayload{}, fmt.Errorf("%w: SMTP configuration must be an object", errMailSettingsUnavailable)
	}
	var payload mailConfigPayload
	if err = json.Unmarshal(raw, &payload); err != nil {
		return mailConfigPayload{}, fmt.Errorf("%w: %w", errMailSettingsUnavailable, err)
	}
	if payload.Enabled && !mailer.New(smtpConfigFromPayload(payload)).Enabled() {
		return mailConfigPayload{}, fmt.Errorf("%w: invalid enabled SMTP configuration", errMailSettingsUnavailable)
	}
	return payload, nil
}

func (s *Server) mailConfigFromSettings(ctx context.Context) (mailConfigPayload, error) {
	return readMailSettings(ctx, s.db, s.cfg.SMTP, s.cfg.SettingsEncryptionKey, s.cfg.SettingsEncryptionKeyPrevious)
}

func (s *Server) activeMailer(ctx context.Context) (mailer.Mailer, error) {
	payload, err := s.mailConfigFromSettings(ctx)
	return mailer.New(smtpConfigFromPayload(payload)), err
}

func (s *Server) saveMailConfig(ctx context.Context, request mailSettingsChange, claims security.Claims) (mailConfigPayload, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return mailConfigPayload{}, fmt.Errorf("%w: %w", errMailSettingsUnavailable, err)
	}
	defer tx.Rollback(ctx)
	// This also serializes the first insert and omitted-password saves across
	// replicas; no second in-memory SMTP configuration is maintained.
	if _, err = tx.Exec(ctx, `select pg_advisory_xact_lock(hashtextextended('settings:mail.smtp',0))`); err != nil {
		return mailConfigPayload{}, fmt.Errorf("%w: %w", errMailSettingsUnavailable, err)
	}
	actor, err := resolveCurrentWriteActorTx(ctx, tx, claims)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) || errors.Is(err, errWriteAccountBanned) {
			return mailConfigPayload{}, err
		}
		return mailConfigPayload{}, fmt.Errorf("%w: %w", errMailSettingsUnavailable, err)
	}
	if !claimsAllow(actor, "mail.write") {
		return mailConfigPayload{}, errMailWriteForbidden
	}
	current, err := readMailSettings(ctx, tx, s.cfg.SMTP, s.cfg.SettingsEncryptionKey, s.cfg.SettingsEncryptionKeyPrevious)
	if err != nil {
		return mailConfigPayload{}, err
	}
	payload, action, err := request.prepare(current)
	if s.cfg.Production() && !smtpConfigFromPayload(payload).SecureTransport() {
		return mailConfigPayload{}, errMailInvalid
	}
	if err != nil {
		return current, err
	}
	raw, err := s.sealSystemSetting(payload)
	if err != nil {
		return mailConfigPayload{}, err
	}
	if _, err = tx.Exec(ctx, `insert into system_settings(key,value,updated_by,updated_at)
		values('mail.smtp',$1::jsonb,$2,now()) on conflict(key) do update
		set value=excluded.value,updated_by=excluded.updated_by,updated_at=now()`, raw, actor.Subject); err != nil {
		return mailConfigPayload{}, err
	}
	payload.revision = current.revision + 1
	same := mailer.New(smtpConfigFromPayload(current)).SameAuthenticationTarget(mailer.New(smtpConfigFromPayload(payload)))
	if _, err = tx.Exec(ctx, `insert into app_logs(category,level,actor_id,action,target,method,path,status,payload)
 values('admin_operation','info',$1,'update_mail_config','mail.smtp','PUT','/api/v1/admin/config/mail',200,
 jsonb_build_object('previousRevision',$2::bigint,'revision',$3::bigint,'targetChanged',$4::boolean,'passwordAction',$5::text,
 'previousEnabled',$6::boolean,'enabled',$7::boolean,'senderChanged',$8::boolean))`,
		actor.Subject, current.revision, payload.revision, !same, action, current.Enabled, payload.Enabled, current.From != payload.From); err != nil {
		return mailConfigPayload{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return mailConfigPayload{}, err
	}
	return payload, nil
}

type mailSettingsChange struct {
	mailConfigPayload
	ClearPassword    bool   `json:"clearPassword"`
	ExpectedRevision *int64 `json:"expectedRevision"`
}

func (request mailSettingsChange) prepare(current mailConfigPayload) (mailConfigPayload, string, error) {
	p := request.mailConfigPayload
	if request.ExpectedRevision == nil || *request.ExpectedRevision < 0 {
		return p, "", errMailInvalid
	}
	if *request.ExpectedRevision != current.revision {
		return p, "", errMailChanged
	}
	if p.Port == 0 {
		p.Port = 587
	}
	if p.Port < 1 || p.Port > 65535 || p.Enabled && !mailer.New(smtpConfigFromPayload(p)).Enabled() {
		return p, "", errMailInvalid
	}
	has := strings.TrimSpace(p.Password) != ""
	switch {
	case request.ClearPassword && has:
		return p, "", errMailPasswordDecision
	case request.ClearPassword:
		p.Password = ""
		return p, "clear", nil
	case has:
		return p, "replace", nil
	}
	if current.Password != "" && !mailer.New(smtpConfigFromPayload(current)).SameAuthenticationTarget(mailer.New(smtpConfigFromPayload(p))) {
		return p, "", errMailPasswordDecision
	}
	p.Password = current.Password
	return p, "retain", nil
}
