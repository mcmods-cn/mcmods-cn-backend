package httpapi

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
)

func replaceOwnedAssetLocalizationsTx(
	ctx context.Context,
	tx pgx.Tx,
	subjectType string,
	subjectID, revisionID, actorID int64,
	defaultLocale string,
	localizations []catalogLocalizationEdit,
) error {
	if subjectType != "skin" && subjectType != "blueprint" {
		return fmt.Errorf("unsupported owned asset type %q", subjectType)
	}
	if _, err := tx.Exec(ctx, `update content_subjects set default_locale=$3,updated_at=now()
		where subject_type=$1 and subject_id=$2`, subjectType, subjectID, defaultLocale); err != nil {
		return err
	}
	return publishCatalogLocalizationsTx(ctx, tx, subjectID, "", subjectType, localizations, revisionID, actorID)
}
