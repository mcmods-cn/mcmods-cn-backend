package httpapi

import (
	"context"
	"errors"
	"github.com/jackc/pgx/v5"
	"mcmods-cn-backend/internal/security"
	"net/http"
	"strings"
	"time"
)

var errLauncherQuota = errors.New("launcher quota exhausted")

func launcherAllowedTx(ctx context.Context, tx pgx.Tx, uid int64) (bool, error) {
	users, err := resolveUsersRootPermissionsQuery(ctx, tx, []int64{uid})
	return launcherRulesAllow(users[uid].Permissions), err
}
func launcherRulesAllow(rules []security.PermissionRule) bool {
	return permissionRulesAllow(rules, yggdrasilLoginPermission) && !claimsExplicitlyAllow(security.Claims{PermissionRules: rules}, "account.banned")
}

// Reserve before Argon2. Failed proofs keep their reservation for the
// sliding window, while successes and infrastructure errors release it.
func (s *Server) reserveLauncherAttempt(ctx context.Context, uid *int64, ip string) (int64, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	if _, err = tx.Exec(ctx, `select pg_advisory_xact_lock(hashtextextended('launcher-ip:'||$1::text,0))`, ip); err != nil {
		return 0, err
	}
	if uid != nil {
		if _, err = tx.Exec(ctx, `select pg_advisory_xact_lock(hashtextextended('launcher-user:'||$1::bigint::text,0))`, *uid); err != nil {
			return 0, err
		}
	}
	var id int64
	err = tx.QueryRow(ctx, `with cleanup as (delete from launcher_attempts where id in(select id from launcher_attempts where started_at<=now()-interval '15 min' limit 32 for update skip locked))
 insert into launcher_attempts(actor,source) select $1::bigint,$2 where
 (select count(*) from launcher_attempts where actor=$1 and started_at>statement_timestamp()-interval '15 min')<10
 and (select count(*) from launcher_attempts where source=$2 and started_at>statement_timestamp()-interval '15 min')<10 returning id`, uid, ip).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, errLauncherQuota
	}
	if err != nil {
		return 0, err
	}
	return id, tx.Commit(ctx)
}
func (s *Server) launcherCredentials(w http.ResponseWriter, r *http.Request, name, password string, login bool) (account yggdrasilAccountRecord, location clientLocation, agent string, valid bool) {
	name = strings.TrimSpace(name)
	if name == "" || len(name) > yggdrasilIdentifierMax || password == "" || len(password) > yggdrasilPasswordMax {
		writeYggdrasilInvalidCredentials(w)
		return
	}
	location = s.yggdrasilClientLocation(r)
	agent = boundedYggdrasilUserAgent(r)
	account, err := s.findYggdrasilAccount(r.Context(), name)
	var uid *int64
	hash := account.LauncherPassword
	if err == nil {
		uid = &account.UserID
	} else if !errors.Is(err, pgx.ErrNoRows) {
		writeYggdrasilInternalError(w)
		return
	}
	if !strings.HasPrefix(hash, "argon2id$") {
		hash = yggdrasilDummyPasswordHash
	}
	id, err := s.reserveLauncherAttempt(r.Context(), uid, location.IP)
	if err != nil {
		if errors.Is(err, errLauncherQuota) {
			w.Header().Set("Retry-After", "900")
		}
		writeYggdrasilInternalError(w)
		return
	}
	failed := false
	defer func() {
		if !failed {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 2*time.Second)
			defer cancel()
			if _, e := s.db.Exec(ctx, `delete from launcher_attempts where id=$1`, id); e != nil {
				loginAuditFailures.Add(1)
			}
		}
	}()
	match, ok := verifyCredential(r.Context(), password, hash)
	if !ok {
		writeYggdrasilInternalError(w)
		return
	}
	if uid == nil || !match || hash != account.LauncherPassword {
		failed = true
		reason := "yggdrasil_invalid_credentials"
		if !login {
			reason = "yggdrasil_signout_invalid_credentials"
		}
		if err = s.recordYggdrasilLogin(r.Context(), uid, name, location, agent, false, reason); err != nil {
			writeYggdrasilInternalError(w)
			return
		}
		writeYggdrasilInvalidCredentials(w)
		return
	}
	if login {
		allowed, e := s.yggdrasilUserAllowed(r.Context(), account.UserID)
		if e != nil {
			writeYggdrasilInternalError(w)
			return
		}
		if !allowed {
			writeYggdrasilInvalidCredentials(w)
			return
		}
	}
	valid = true
	return
}
