package httpapi

import (
	"context"
	"github.com/jackc/pgx/v5"
)

func enforceFavoritePatchQuotaTx(ctx context.Context, tx pgx.Tx, userID int64, entityType string, entityID int64, add, remove []string, policy favoriteQuotaPolicy) error {
	return checkFavoriteChangeQuota(ctx, tx, userID, entityType, entityID, favoriteChange{CollectionIDs: add, Remove: remove}, policy)
}
func enforceFavoriteReplacementQuotaTx(ctx context.Context, tx pgx.Tx, userID int64, entityType string, entityID int64, desired []string, policy favoriteQuotaPolicy) error {
	return checkFavoriteChangeQuota(ctx, tx, userID, entityType, entityID, favoriteChange{CollectionIDs: desired, Replace: true}, policy)
}
func checkFavoriteChangeQuota(ctx context.Context, tx pgx.Tx, userID int64, entityType string, entityID int64, change favoriteChange, policy favoriteQuotaPolicy) error {
	_, _, _, err := change.plan(ctx, tx, userID, entityType, entityID, policy)
	return err
}
