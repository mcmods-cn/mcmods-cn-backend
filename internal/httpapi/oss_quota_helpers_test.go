package httpapi

import (
	"context"
	"errors"
	"github.com/jackc/pgx/v5"
	"time"
)

func (s *Server) loadOSSUserQuotaAdmissionSnapshots(ctx context.Context, userID int64) (ossUserQuotaSnapshot, ossUserQuotaSnapshot, error) {
	var total, daily ossUserQuotaSnapshot
	if err := s.db.QueryRow(ctx, `select active_source_bytes,active_stored_bytes,reserved_source_bytes,reserved_stored_bytes
		from oss_user_quota_usage where user_id=$1`, userID).Scan(
		&total.activeSource, &total.activeStored, &total.reservedSource, &total.reservedStored,
	); errors.Is(err, pgx.ErrNoRows) {
		total = ossUserQuotaSnapshot{}
	} else if err != nil {
		return ossUserQuotaSnapshot{}, ossUserQuotaSnapshot{}, err
	}
	if err := s.db.QueryRow(ctx, `select active_source_bytes,active_stored_bytes,reserved_source_bytes,reserved_stored_bytes
		from oss_user_daily_quota_usage where user_id=$1 and usage_date=(current_timestamp at time zone 'UTC')::date`, userID).Scan(
		&daily.activeSource, &daily.activeStored, &daily.reservedSource, &daily.reservedStored,
	); errors.Is(err, pgx.ErrNoRows) {
		daily = ossUserQuotaSnapshot{}
	} else if err != nil {
		return ossUserQuotaSnapshot{}, ossUserQuotaSnapshot{}, err
	}
	return total, daily, nil
}

func (s *Server) reserveUserOSSUploadQuota(
	ctx context.Context, userID int64, objectKey string,
	sourceBytes, storedBytes int64, expiresAt time.Time, limits ossUserQuotaLimits,
) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err = reserveUserOSSUploadQuotaTx(ctx, tx, userID, objectKey, sourceBytes, storedBytes, expiresAt, limits); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
