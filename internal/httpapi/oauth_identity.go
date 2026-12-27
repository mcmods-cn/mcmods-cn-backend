package httpapi

import (
	"context"
	"errors"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"

	"mcmods-cn-backend/internal/security"
)

var errOAuthChoice = errors.New("OAuth identity needs confirmation")
var errOAuthConflict = errors.New("OAuth identity conflict")
var errOAuthProviderBound = errors.New("another account is bound for the provider")

type oauthLink struct {
	claims security.Claims
	config oauthProviderConfig
}

const oauthOwnersSQL = `select array(
	select user_id from oauth_accounts where provider=$1 and provider_user_id=$2
	union select user_id from wechat_identities where alias=any($3)
)`

func (s *Server) bindOAuth(ctx context.Context, profile oauthProviderProfile, location clientLocation, link *oauthLink, create bool) (loginAccount, error) {
	var user loginAccount
	created := false
	if _, supported := supportedOAuthProviders[profile.Provider]; !supported || strings.TrimSpace(profile.ProviderUserID) == "" || len(profile.ProviderUserID) > 1024 || len(profile.UnionID) > 512 {
		return user, errOAuthIdentityUnavailable
	}
	if link != nil {
		if link.claims.Subject <= 0 || link.claims.SessionID == "" {
			return user, errOAuthSession
		}
		// An explicit link always targets the authenticated account. It never
		// needs an extra email scope, email matching or account creation.
		profile.loadVerifiedEmail = nil
	}
	if profile.loadVerifiedEmail != nil {
		var known bool
		if err := s.db.QueryRow(ctx, `select exists(select from oauth_accounts where provider=$1 and provider_user_id=$2)`, profile.Provider, profile.ProviderUserID).Scan(&known); err != nil {
			return user, err
		}
		if known {
			profile.loadVerifiedEmail = nil
		}
	}
	if profile.loadVerifiedEmail != nil {
		email, err := profile.loadVerifiedEmail(ctx)
		if err != nil {
			return user, errors.Join(errOAuthIdentityUnavailable, err)
		}
		profile.Email, profile.EmailVerified = email, email != ""
	}

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return user, err
	}
	defer tx.Rollback(ctx)
	keys := []string{profile.Provider + ":" + profile.ProviderUserID}
	if profile.Provider == "wechat" && profile.UnionID != "" {
		keys = append(keys, "union:"+profile.UnionID)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if _, err = tx.Exec(ctx, `select pg_advisory_xact_lock(hashtextextended($1,119))`, key); err != nil {
			return user, err
		}
	}
	var owners []int64
	err = tx.QueryRow(ctx, oauthOwnersSQL, profile.Provider, profile.ProviderUserID, keys).Scan(&owners)
	if err != nil {
		return user, err
	}
	if len(owners) > 1 || len(owners) == 1 && link != nil && owners[0] != link.claims.Subject {
		return user, errOAuthConflict
	}
	var id int64
	if link != nil {
		id = link.claims.Subject
	} else if len(owners) == 1 {
		id = owners[0]
	}
	if id > 0 {
		err = tx.QueryRow(ctx, `select id,public_id,username,email,email_verified,status,created_at,last_login_at,avatar_url,signature,auth_version from users where id=$1 for update`, id).Scan(&user.ID, &user.PublicID, &user.Username, &user.Email, &user.EmailVerified, &user.Status, &user.CreatedAt, &user.LastLoginAt, &user.AvatarURL, &user.Signature, &user.authVersion)
		if err != nil {
			return user, err
		}
		if link != nil {
			cfg, err := s.checkOAuthMutationTx(ctx, tx, link.claims)
			if err != nil {
				return user, err
			}
			if !link.config.loginReady() || cfg.Providers[profile.Provider] != link.config {
				return user, errOAuthSettingsUnavailable
			}
		} else {
			// An unbind may have committed while this login waited for the
			// user row. Never restore a removed login from an earlier snapshot.
			if err = tx.QueryRow(ctx, oauthOwnersSQL, profile.Provider, profile.ProviderUserID, keys).Scan(&owners); err != nil {
				return user, err
			}
			if len(owners) != 1 || owners[0] != user.ID {
				return user, errOAuthConflict
			}
		}
	} else {
		if !create && (!profile.EmailVerified || profile.Email == "") {
			return user, errOAuthChoice
		}
		findVerifiedOwner := func() error {
			if !profile.EmailVerified || strings.TrimSpace(profile.Email) == "" {
				return pgx.ErrNoRows
			}
			return tx.QueryRow(
				ctx,
				`select id,public_id,username,email,email_verified,status,created_at,last_login_at,avatar_url,signature,auth_version
			 from users where lower(email)=lower($1) for update`,
				profile.Email,
			).Scan(&user.ID, &user.PublicID, &user.Username, &user.Email, &user.EmailVerified, &user.Status, &user.CreatedAt, &user.LastLoginAt, &user.AvatarURL, &user.Signature, &user.authVersion)
		}
		err = findVerifiedOwner()
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return user, err
		}
		if errors.Is(err, pgx.ErrNoRows) {
			nonce, err := randomState()
			if err != nil {
				return user, err
			}
			base := "player_" + nonce[:14]
			placeholder := !profile.EmailVerified || strings.TrimSpace(profile.Email) == ""
			email := profile.Email
			if placeholder {
				email = nonce + "@oauth.invalid"
			}
			username := base
			for attempt := 0; attempt < 8; attempt++ {
				if attempt > 0 {
					suffix, randomErr := randomState()
					if randomErr != nil {
						return user, randomErr
					}
					username = base[:min(len(base), 23)] + "_" + suffix[:8]
					if placeholder {
						email = suffix + "@oauth.invalid"
					}
				}
				err = tx.QueryRow(ctx, `insert into users(username,email,password_hash,email_verified,status,
				registration_ip,registration_country_code,registration_city)
				values($1,$2,'oauth-login-disabled',$3,'active',$4,$5,$6) on conflict do nothing
				returning id,public_id,username,email,email_verified,status,created_at,last_login_at,auth_version`,
					username, email, profile.EmailVerified, location.IP, location.CountryCode, location.City).Scan(
					&user.ID, &user.PublicID, &user.Username, &user.Email, &user.EmailVerified, &user.Status, &user.CreatedAt, &user.LastLoginAt, &user.authVersion)
				if err == nil {
					created = true
					break
				}
				if !errors.Is(err, pgx.ErrNoRows) {
					return user, err
				}
				err = findVerifiedOwner()
				if err == nil {
					break
				}
				if !errors.Is(err, pgx.ErrNoRows) {
					return user, err
				}
			}
			if user.ID == 0 {
				return user, errors.New("could not allocate OAuth account identity")
			}
		}
	}
	if created {
		if err := s.assignConfiguredRoleTx(ctx, tx, user.ID, "registered"); err != nil {
			return user, err
		}
	} else if link != nil || len(owners) == 0 {
		// The schema uniquely owns a subject. The user lock also serializes
		// distinct subjects racing to occupy the same provider slot.
		var bound, same bool
		err = tx.QueryRow(ctx, `select count(*)>0, count(*) filter(where provider_user_id=$3)>0
			from oauth_accounts where user_id=$1 and provider=$2`, user.ID, profile.Provider, profile.ProviderUserID).Scan(&bound, &same)
		if err != nil {
			return user, err
		}
		if same {
			return user, tx.Commit(ctx)
		}
		if bound {
			return user, errOAuthProviderBound
		}
	}
	if profile.Provider == "wechat" {
		for _, key := range keys {
			tag, e := tx.Exec(ctx, `insert into wechat_identities(alias,user_id) values($1,$2) on conflict(alias) do update set user_id=excluded.user_id where wechat_identities.user_id=excluded.user_id`, key, user.ID)
			if isUniqueViolation(e) || e == nil && tag.RowsAffected() != 1 {
				return user, errOAuthConflict
			}
			if e != nil {
				return user, e
			}
		}
	}
	tag, err := tx.Exec(
		ctx, `insert into oauth_accounts (user_id, provider, provider_user_id, username, email, avatar_url, updated_at)
		 values ($1, $2, $3, $4, $5, $6, now())
		 on conflict (provider, provider_user_id) do update
		 set username = excluded.username, email = excluded.email, avatar_url = excluded.avatar_url, updated_at = now() where oauth_accounts.user_id=excluded.user_id`,
		user.ID,
		profile.Provider,
		profile.ProviderUserID,
		profile.Username,
		profile.Email,
		profile.AvatarURL,
	)
	if err != nil {
		return user, err
	}
	if tag.RowsAffected() != 1 {
		return user, errOAuthConflict
	}
	if link != nil {
		if err = auditOAuthAccountTx(ctx, tx, link.claims, profile.Provider, "oauth.bind"); err != nil {
			return user, err
		}
	}
	return user, tx.Commit(ctx)
}
