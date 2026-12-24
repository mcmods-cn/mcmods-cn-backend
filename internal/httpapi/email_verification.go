package httpapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"github.com/jackc/pgx/v5"
	"log"
	"mcmods-cn-backend/internal/database"
	"mcmods-cn-backend/internal/security"
	"net/http"
	"strings"
	"time"
)

type loginEvidence struct {
	account       string
	location      clientLocation
	agent, reason string
}

func proofDigest(proof string) string {
	sum := sha256.Sum256([]byte(proof))
	return hex.EncodeToString(sum[:])
}
func boundedUserAgent(agent string) string {
	return truncateValidUTF8(strings.ToValidUTF8(strings.ReplaceAll(agent, "\x00", ""), ""), 512)
}
func (s *Server) loginAvatar(ctx context.Context, raw string) string {
	url, err := s.resolveStoredOSSObjectAccessURL(ctx, raw)
	if err != nil {
		loginAvatarFailures.Add(1)
		log.Print(database.RedactedError("login avatar", err))
		return ""
	}
	return url
}

// Only successful delivery may replace the proof. SMTP runs outside the
// transaction. Updating the prior row also serializes against claims.
func (s *Server) settleVerification(parent context.Context, id int64, sent bool) (int, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), 4*time.Second)
	defer cancel()
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	var email, purpose string
	err = tx.QueryRow(ctx, `select email,purpose from email_verification_codes where id=$1 and delivery='pending'`, id).Scan(&email, &purpose)
	if err != nil {
		return 0, err
	}
	if err = lockProof(ctx, tx, email, purpose); err != nil {
		return 0, err
	}
	state := "failed"
	if sent {
		var current bool
		err = tx.QueryRow(ctx, `select expires_at>clock_timestamp() and not exists(select from email_verification_codes where email=$2 and purpose=$3 and delivery='delivered' and id>$1)
 from email_verification_codes where id=$1 and delivery='pending' for update`, id, email, purpose).Scan(&current)
		if err != nil {
			return 0, err
		}
		state = "superseded"
		if current {
			state = "delivered"
			if err = retireProofs(ctx, tx, email, purpose); err != nil {
				return 0, err
			}
		}
	}
	var remaining int
	err = tx.QueryRow(ctx, `update email_verification_codes set delivery=$2,consumed_at=case when $2='delivered' then null else clock_timestamp() end,settled_at=clock_timestamp()
 where id=$1 and delivery='pending' returning case when delivery='delivered' then floor(extract(epoch from expires_at-clock_timestamp()))::int else 0 end`, id, state).Scan(&remaining)
	if err != nil {
		return 0, err
	}
	return remaining, tx.Commit(ctx)
}
func lockProof(ctx context.Context, tx pgx.Tx, email, purpose string) error {
	_, err := tx.Exec(ctx, `select pg_advisory_xact_lock(hashtextextended($1,317))`, purpose+":"+email)
	return err
}
func retireProofs(ctx context.Context, tx pgx.Tx, email, purpose string) error {
	_, err := tx.Exec(ctx, `update email_verification_codes set delivery='superseded' where email=$1 and purpose=$2 and delivery='delivered'`, email, purpose)
	return err
}
func (s *Server) registrationHandoff(ctx context.Context, id int64, email string) (string, error) {
	token, err := randomState()
	if err != nil {
		return "", err
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback(ctx)
	if err = claimVerifiedEmailCode(ctx, tx, id); err != nil {
		return "", err
	}
	if err = lockProof(ctx, tx, email, "handoff"); err != nil {
		return "", err
	}
	if err = retireProofs(ctx, tx, email, "handoff"); err != nil {
		return "", err
	}
	_, err = tx.Exec(ctx, `insert into email_verification_codes(email,purpose,code_hash,expires_at) values($1,'handoff',$2,clock_timestamp()+interval '5 min')`, email, proofDigest(token))
	if err != nil {
		return "", err
	}
	return token, tx.Commit(ctx)
}
func (s *Server) resetPassword(w http.ResponseWriter, r *http.Request) {
	var req struct{ Email, Code, Password string }
	if decodeAuthJSON(r, &req) != nil || !validEmailAddress(normalizeEmail(req.Email)) || !verificationCodePattern.MatchString(req.Code) || !security.ValidPasswordLength(req.Password) {
		writeAPIError(w, 400, "INVALID_RESET", "邮箱、验证码或密码格式不正确", 0, nil)
		return
	}
	ctx := r.Context()
	email := normalizeEmail(req.Email)
	if limit := s.authAttemptRateLimit(ctx, email, s.requestClientLocation(r).IP, r.Header.Get("X-Client-ID")); !limit.Allowed {
		writeRateLimitError(w, limit, "auth_rate_limited", "尝试过于频繁，请稍后重试")
		return
	}
	id, err := verifiedEmailCodeID(ctx, s.db, email, "reset", req.Code)
	if err != nil {
		writeEmailCodeError(w, err)
		return
	}
	hash, ok, err := hashCredential(ctx, req.Password)
	if !ok || err != nil {
		writeCredentialBusy(w)
		return
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		writeEmailCodeError(w, err)
		return
	}
	defer tx.Rollback(ctx)
	if err = claimVerifiedEmailCode(ctx, tx, id); err != nil {
		writeEmailCodeError(w, err)
		return
	}
	var uid int64
	err = tx.QueryRow(ctx, `update users set password_hash=$2,email_verified=true,updated_at=clock_timestamp() where lower(email)=$1 and status='active' returning id`, email, hash).Scan(&uid)
	if err == pgx.ErrNoRows {
		if e := tx.Commit(ctx); e != nil {
			writeEmailCodeError(w, e)
			return
		}
		writeEmailCodeError(w, err)
		return
	}
	if err == nil {
		_, err = tx.Exec(ctx, `update auth_sessions set revoked_at=clock_timestamp() where user_id=$1 and revoked_at is null`, uid)
	}
	if err == nil {
		_, err = tx.Exec(ctx, `delete from user_presence_sessions where user_id=$1`, uid)
	}
	if err == nil {
		err = tx.Commit(ctx)
	}
	if err != nil {
		writeEmailCodeError(w, err)
		return
	}
	if !s.requireSecurityVersionRefresh(w, r, "password_reset", uid, s.refreshAuthVersion(ctx, uid)) {
		return
	}
	writeJSON(w, 200, map[string]bool{"ok": true})
}
