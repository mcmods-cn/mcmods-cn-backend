package httpapi

import (
	"context"
	"errors"
	"github.com/jackc/pgx/v5"
	"net/http"
	"strings"
)

func bindReusableBlueprintCoverTx(ctx context.Context, tx pgx.Tx, blueprintID, ownerID int64, filePublicID, objectKey string) error {
	var err error
	var locked int64
	var draft bool
	if err = tx.QueryRow(ctx, `select id,published_revision_id is null and cover_file_id is null and status in ('uploading','queued') from blueprints where id=$1 and owner_id=$2 and status<>'deleted' for update`, blueprintID, ownerID).Scan(&locked, &draft); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return errReusableBlueprintCoverChanged
		}
		return err
	}
	file, err := resolveTrustedRasterOSSFilePublicID(ctx, tx, filePublicID, ossRasterBindingScope{UploaderID: ownerID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) || errors.Is(err, errOSSFileNotBindable) {
			return errReusableBlueprintCoverChanged
		}
		return err
	}
	if file.ObjectKey != objectKey {
		return errReusableBlueprintCoverChanged
	}
	if !draft {
		return nil
	}
	command, err := tx.Exec(ctx, `update blueprints set cover_file_id=$2,cover_object_key=$3,updated_at=now() where id=$1`, locked, file.ID, file.ObjectKey)
	if err != nil {
		return err
	}
	if command.RowsAffected() != 1 {
		return errReusableBlueprintCoverChanged
	}
	return nil
}

func writeBlueprintUploadAssociationError(w http.ResponseWriter, err error, fallback string) {
	switch {
	case errors.Is(err, errBlueprintUserJobLimit):
		writeAPIError(w, http.StatusTooManyRequests, "BLUEPRINT_JOB_CONCURRENCY_LIMIT", "too many blueprint jobs are already active", 60, nil)
	case errors.Is(err, errBlueprintSourceTooLarge):
		writeAPIError(w, http.StatusRequestEntityTooLarge, "BLUEPRINT_SOURCE_SIZE_LIMIT", "blueprint source exceeds the processing size limit", 0, nil)
	default:
		writeError(w, http.StatusInternalServerError, fallback)
	}
}

func blueprintCoverPublicID(source string) (string, bool) {
	source = strings.ToLower(strings.TrimSpace(source))
	if !strings.HasPrefix(source, "blueprint_cover:") {
		return "", false
	}
	publicID := strings.TrimPrefix(source, "blueprint_cover:")
	return publicID, validCatalogPublicID(publicID)
}
