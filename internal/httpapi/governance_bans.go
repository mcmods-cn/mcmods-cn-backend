package httpapi

import (
	"context"
	"errors"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"strconv"
	"strings"
	"time"
)

func validateTemporaryBanEnd(endsAt *time.Time, now time.Time) error {
	if endsAt != nil && endsAt.Before(now.Add(minimumTemporaryBanDuration)) {
		return governanceActionInputError("临时封禁结束时间必须至少晚于当前时间 1 分钟")
	}
	return nil
}

type banSubject struct {
	id               int64
	username, avatar string
}

func lockBanSubjectTx(ctx context.Context, tx pgx.Tx, publicID string, actorID int64) (banSubject, error) {
	// Release and expiration lock the active sanction before changing account
	// roles. A concurrent replacement must wait in the same order.
	var target banSubject
	if _, err := tx.Exec(ctx, `select ban.id from ban_records ban join users subject on subject.id=ban.user_id
		where subject.public_id=$1 and ban.status='active' for update of ban`, publicID); err != nil {
		return target, err
	}
	// Two moderators can act on one another. Lock both accounts in ID order.
	err := tx.QueryRow(ctx, `with locked as materialized (
		select id,public_id,username,avatar_url,status from users
		where public_id=$1 or id=$2 order by id for no key update
	) select id,username,avatar_url from locked where public_id=$1 and status<>'deleted'`, publicID, actorID).
		Scan(&target.id, &target.username, &target.avatar)
	if errors.Is(err, pgx.ErrNoRows) {
		return target, errBanSubjectMissing
	}
	return target, err
}

func createBanTx(ctx context.Context, tx pgx.Tx, target banSubject, moderatorID, reportID int64, reasonCode, customReason, publicMarkdown, internalNote string, endsAt *time.Time) (int64, string, error) {
	var now time.Time
	if err := tx.QueryRow(ctx, `select clock_timestamp()`).Scan(&now); err != nil {
		return 0, "", err
	}
	if err := validateTemporaryBanEnd(endsAt, now); err != nil {
		return 0, "", err
	}
	reasonCode = strings.TrimSpace(reasonCode)
	customReason = strings.TrimSpace(customReason)
	if reasonCode == "" || (reasonCode == "other" && customReason == "") {
		return 0, "", governanceActionInputError("封禁理由不能为空")
	}
	var active bool
	if err := tx.QueryRow(ctx, `select active from ban_reasons where code=$1 for share`, reasonCode).Scan(&active); errors.Is(err, pgx.ErrNoRows) || err == nil && !active {
		return 0, "", errBanReasonInactive
	} else if err != nil {
		return 0, "", err
	}
	if _, err := tx.Exec(ctx, expireAccountBansSQL, target.id); err != nil {
		return 0, "", err
	}
	var banID int64
	var banPublicID string
	err := tx.QueryRow(ctx, `insert into ban_records(user_id,moderator_id,report_id,reason_code,custom_reason,public_record_markdown,internal_note,username_snapshot,avatar_snapshot,ends_at) values($1,$2,nullif($3,0),$4,$5,$6,$7,$8,$9,$10) returning id,public_id`, target.id, moderatorID, reportID, reasonCode, customReason, publicMarkdown, internalNote, target.username, target.avatar, endsAt).Scan(&banID, &banPublicID)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && ((pgErr.Code == "23505" && pgErr.ConstraintName == "uq_ban_records_active_user") ||
			(pgErr.Code == "23503" && pgErr.ConstraintName == "ban_records_reason_code_fkey")) {
			return 0, "", governanceActionInputError("用户已有生效封禁或理由无效")
		}
		return 0, "", err
	}
	tag, err := tx.Exec(ctx, `insert into user_role_bindings(user_id,role_id,source,source_key,expires_at)
		select $1,id,$2,$3,$4 from roles where code='banned'`,
		target.id, authorizationSourceGovernanceBan, strconv.FormatInt(banID, 10), endsAt)
	if err == nil && tag.RowsAffected() != 1 {
		err = errors.New("封禁权限组不存在")
	}
	if err == nil {
		_, err = tx.Exec(ctx, `update users set auth_version=auth_version+1,updated_at=now() where id=$1`, target.id)
	}
	return target.id, banPublicID, err
}

// Both paths lock sanctions before account bindings and only remove grants
// owned by the expiring record. The publication survives a worker crash.
const expireBanRowsSQL = `), expired as (
 update ban_records ban set status='expired' from candidates where ban.id=candidates.id returning ban.id,ban.user_id
 ), removed as (
 delete from user_role_bindings binding using expired where binding.user_id=expired.user_id and binding.source='governance_ban'
 and binding.source_key=expired.id::text
 )
 insert into expired_ban_publications as p(user_id) select distinct user_id from expired
 on conflict(user_id) do update set generation=p.generation+1,attempts=0,available_at=now()`

const expireAccountBansSQL = `with candidates as (select id from ban_records where user_id=$1 and status='active' and ends_at<=clock_timestamp() for update` + expireBanRowsSQL
