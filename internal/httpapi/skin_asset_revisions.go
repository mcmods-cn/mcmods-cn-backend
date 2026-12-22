package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/jackc/pgx/v5"
	"log"
	"net/http"
	"strings"
)

func writeMediaReadFailure(w http.ResponseWriter, err error) {
	log.Printf("media dependency failed: %v", err)
	writeAPIError(w, 503, "MEDIA_READ_RETRY", "image temporarily unavailable", 1, nil)
}

func (s *Server) createSkin(w http.ResponseWriter, r *http.Request) {
	claims := currentClaims(r)
	if claims.Subject <= 0 {
		writeError(w, http.StatusUnauthorized, "authentication required")
		return
	}
	var request skinAssetCreateRequest
	if !decodeSkinJSON(w, r, &request) {
		return
	}
	if err := normalizeSkinAssetCreate(&request); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if !checkWebSkinCreationCapacity(w, r, s.db, claims.Subject, skinAssetLimit(claims.PermissionRules), request.LibraryOnly) {
		return
	}
	file, err := resolveTrustedRasterOSSFilePublicID(r.Context(), s.db, request.FileID, ossRasterBindingScope{UploaderID: claims.Subject})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) || errors.Is(err, errOSSFileNotBindable) {
			var pending bool
			if e := s.db.QueryRow(r.Context(), `select exists(select 1 from oss_files where public_id=$1 and uploader_id=$2 and status='active' and scan_status='pending')`, request.FileID, claims.Subject).Scan(&pending); e != nil {
				writeMediaReadFailure(w, e)
				return
			}
			if pending {
				writeAPIError(w, 409, "TEXTURE_SCAN_PENDING", "texture is awaiting verification", 0, nil)
				return
			}
			writeAPIError(w, 400, "TEXTURE_UNAVAILABLE", "texture file is invalid or unavailable", 0, nil)
		} else {
			writeMediaReadFailure(w, err)
		}
		return
	}
	release, acquired := acquireMinecraftTextureProcessing(r.Context())
	if !acquired {
		writeError(w, 429, "texture processing service is busy")
		return
	}
	texture, storageClient, storageConfig, err := s.loadMinecraftTextureUpload(r.Context(), file, request.Kind)
	release()
	if err != nil {
		log.Printf("import web skin texture for user %d: %v", claims.Subject, err)
		if errors.Is(err, errMediaRead) && !errors.Is(err, errOSSByteMismatch) {
			writeMediaReadFailure(w, err)
			return
		}
		writeAPIError(w, 400, "TEXTURE_INVALID", "invalid texture PNG or dimensions", 0, nil)
		return
	}
	pendingTextureUpload, err := stageMinecraftTexture(r.Context(), s.db, storageClient, storageConfig, texture)
	defer func() { s.compensateUncommittedMinecraftTextureUpload(pendingTextureUpload) }()
	if err != nil {
		writeError(w, 503, "texture storage is unavailable")
		return
	}
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to create skin asset")
		return
	}
	defer tx.Rollback(r.Context())
	if !lockSkinAccount(w, r, tx, claims.Subject) {
		return
	}
	claims, ok := requireCurrentWritePermission(w, r, tx, "skin.library.upload")
	if !ok {
		return
	}
	if !checkWebSkinCreationCapacity(w, r, tx, claims.Subject, skinAssetLimit(claims.PermissionRules), request.LibraryOnly) {
		return
	}
	// Source lookup before decoding protects the read. Hold its current record
	// through publication as the scan decision or object can change during I/O.
	currentFile, err := resolveTrustedRasterOSSFilePublicID(r.Context(), tx, request.FileID, ossRasterBindingScope{UploaderID: claims.Subject})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) && !errors.Is(err, errOSSFileNotBindable) {
		writeMediaReadFailure(w, err)
		return
	}
	if err != nil || currentFile != file {
		writeError(w, http.StatusBadRequest, "texture file is invalid or unavailable")
		return
	}
	reviewRequired := catalogMutationReviewRequired(loadReviewConfig(r.Context(), tx), "create") && !catalogMutationBypassesReview(claims)
	if antiAbuseModerationRequired(r) {
		reviewRequired = true
	}
	if err = s.lockOSSSettingsRevision(r.Context(), tx, storageConfig); err != nil {
		writeMediaReadFailure(w, err)
		return
	}
	blob, adopted, err := persistSanitizedMinecraftTextureTx(r.Context(), tx, pendingTextureUpload, texture, storageConfig)
	if err != nil {
		log.Printf("persist web skin texture for user %d: %v", claims.Subject, err)
		writeError(w, http.StatusServiceUnavailable, "texture storage is unavailable")
		return
	}
	created, err := persistSkinAssetCreationTx(r.Context(), tx, claims.Subject, blob.Hash, request, reviewRequired, r)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to record skin asset")
		return
	}
	if !request.LibraryOnly {
		if _, err = addSkinToWardrobeTx(r.Context(), tx, claims.Subject, created.AssetID, claims.Subject); errors.Is(err, errSkinWardrobeLimit) {
			writeError(w, http.StatusForbidden, errSkinWardrobeLimit.Error())
			return
		} else if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to add skin asset to wardrobe")
			return
		}
	}
	if err = enqueueRequestActivityTx(r, tx); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to persist skin library activity")
		return
	}
	record, err := skinAssetByPublicID(r.Context(), tx, created.PublicID, claims.Subject)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load created skin asset")
		return
	}
	if err = tx.Commit(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to create skin asset")
		return
	}
	if adopted != nil {
		pendingTextureUpload = nil
	}
	writeJSON(w, http.StatusCreated, skinAssetJSON(record, claims))
}

// Serialize changes to one user's wardrobe, profiles and quotas before
// locking individual assets and profiles. Authorization uses the live session
// after those locks have been acquired.
func lockSkinAccount(w http.ResponseWriter, r *http.Request, tx pgx.Tx, userID int64) bool {
	var status string
	err := tx.QueryRow(r.Context(), `select status from users where id=$1 for update`, userID).Scan(&status)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && status != "active" {
		writeError(w, http.StatusForbidden, "account is unavailable")
		return false
	}
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "failed to check account status")
		return false
	}
	return true
}

// Keep the inventory and daily budgets in one snapshot. The daily count also
// includes creations that were subsequently deleted.
func readSkinCreationUsage(ctx context.Context, db databaseQuery, userID int64) (active, recent int, err error) {
	err = db.QueryRow(ctx, `select
		(select count(*) from skin_assets where owner_id=$1 and status='active'),
		(select count(*) from (select 1 from skin_assets where owner_id=$1 and created_at>=statement_timestamp()-interval '24 hours' limit $2) recent)`, userID, maximumSkinAssetCreatesPerDay).Scan(&active, &recent)
	return
}

func checkWebSkinCreationCapacity(w http.ResponseWriter, r *http.Request, db databaseQuery, userID int64, limit int, libraryOnly bool) bool {
	if !libraryOnly {
		var full bool
		if err := db.QueryRow(r.Context(), `select exists(select 1 from skin_wardrobe where user_id=$1 offset $2)`, userID, maximumSkinWardrobeItems-1).Scan(&full); err != nil {
			writeMediaReadFailure(w, err)
			return false
		}
		if full {
			writeAPIError(w, 403, "WARDROBE_FULL", errSkinWardrobeLimit.Error(), 0, nil)
			return false
		}
	}
	active, recent, err := readSkinCreationUsage(r.Context(), db, userID)
	switch {
	case err != nil:
		writeError(w, http.StatusInternalServerError, "failed to inspect skin library usage")
	case active >= limit:
		writeError(w, http.StatusForbidden, "skin library asset limit reached")
	case recent >= maximumSkinAssetCreatesPerDay:
		writeError(w, http.StatusTooManyRequests, "skin library daily creation limit reached")
	default:
		return true
	}
	return false
}

func persistSkinAssetCreationTx(
	ctx context.Context,
	tx pgx.Tx,
	ownerID int64,
	blobHash string,
	request skinAssetCreateRequest,
	reviewRequired bool,
	auditRequest *http.Request,
) (createdSkinAsset, error) {
	var result createdSkinAsset
	reviewStatus := "approved"
	if reviewRequired {
		reviewStatus = "pending"
	}
	if err := tx.QueryRow(ctx, `insert into skin_assets(
		owner_id,blob_hash,kind,model,display_name,description,tags,visibility,review_status,status)
		values($1,$2,$3,$4,$5,$6,$7,$8,$9,'active') returning id,public_id`, ownerID,
		blobHash, request.Kind, request.Model, request.Name, request.Description, request.Tags, request.Visibility, reviewStatus).
		Scan(&result.AssetID, &result.PublicID); err != nil {
		return result, fmt.Errorf("insert skin asset: %w", err)
	}
	snapshot := skinAssetContentSnapshot{
		PublicID: result.PublicID, Model: request.Model, Name: request.Name, Description: request.Description,
		Tags: request.Tags, Visibility: request.Visibility, DefaultLocale: request.DefaultLocale,
		Localizations: request.Localizations, ReplaceLocalizations: true,
	}
	snapshotRaw, err := json.Marshal(snapshot)
	if err != nil {
		return result, fmt.Errorf("encode skin creation revision: %w", err)
	}
	result.Revision, err = createContentRevisionTx(ctx, tx, createContentRevisionParams{
		EntityType: "skin", EntityID: result.AssetID,
		AggregateType: "skin", AggregateKey: result.PublicID, Snapshot: snapshotRaw,
		Reason: "New skin", ActorID: ownerID, Status: reviewStatus, Source: "skin_upload",
		Metadata: map[string]any{"skinId": result.PublicID, "name": request.Name, "operation": "create"}, Request: auditRequest,
	})
	if err != nil {
		return result, fmt.Errorf("create skin revision: %w", err)
	}
	if !reviewRequired {
		if err = applySkinAssetSnapshotTx(ctx, tx, result.AssetID, ownerID, result.Revision.RevisionID, ownerID, snapshot); err != nil {
			return result, fmt.Errorf("publish skin creation: %w", err)
		}
		return result, nil
	}
	if _, err = tx.Exec(ctx, `update content_subjects set default_locale=$3,updated_at=now()
		where subject_type=$1 and subject_id=$2`, "skin", result.AssetID, request.DefaultLocale); err != nil {
		return result, fmt.Errorf("set pending skin content language: %w", err)
	}
	for _, localization := range request.Localizations {
		if _, err = tx.Exec(ctx, `insert into content_localizations(
			subject_type,subject_id,locale,name,summary,content_markdown,provenance,editable,review_status,updated_by)
			values('skin',$1,$2,$3,$4,$5,'human',true,'pending',$6)`, result.AssetID, localization.Locale,
			localization.Name, localization.Summary, localization.ContentMarkdown, ownerID); err != nil {
			return result, fmt.Errorf("insert pending skin localization: %w", err)
		}
	}
	return result, nil
}

func (s *Server) skinDetail(w http.ResponseWriter, r *http.Request) {
	publicID := normalizedSkinPublicID(r.PathValue("publicId"))
	if publicID == "" {
		writeError(w, http.StatusNotFound, "skin asset was not found")
		return
	}
	switch r.Method {
	case http.MethodGet:
		s.getSkinDetail(w, r, publicID)
	case http.MethodPut:
		s.updateSkinDetail(w, r, publicID)
	case http.MethodDelete:
		s.deleteSkin(w, r, publicID)
	default:
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func (s *Server) getSkinDetail(w http.ResponseWriter, r *http.Request, publicID string) {
	w.Header().Set("Cache-Control", "private, no-store")
	claims := currentClaims(r)
	record, err := skinAssetByPublicID(r.Context(), s.db, publicID, claims.Subject)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusInternalServerError, "failed to load skin asset")
		return
	}
	if err != nil || !canReadSkinAsset(record, claims) {
		writeError(w, http.StatusNotFound, "skin asset was not found")
		return
	}
	writeJSON(w, http.StatusOK, skinAssetJSON(record, claims))
}

func (s *Server) updateSkinDetail(w http.ResponseWriter, r *http.Request, publicID string) {
	claims := currentClaims(r)
	if claims.Subject <= 0 {
		writeError(w, http.StatusUnauthorized, "authentication required")
		return
	}
	var request skinAssetUpdateRequest
	if !decodeSkinJSON(w, r, &request) {
		return
	}
	replaceLocalizations, normalizeErr := normalizeSkinAssetUpdateRequest(&request)
	if normalizeErr != nil {
		writeError(w, http.StatusBadRequest, normalizeErr.Error())
		return
	}
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to update skin asset")
		return
	}
	defer tx.Rollback(r.Context())
	if !lockSkinAccount(w, r, tx, claims.Subject) {
		return
	}
	var record skinAssetRecord
	var baseRevisionID *int64
	err = tx.QueryRow(r.Context(), `select id,public_id,owner_id,blob_hash,kind,model,display_name,description,tags,
		visibility,review_status,status,downloads,created_at,updated_at,published_revision_id
		from skin_assets where public_id=$1 for update`, publicID).
		Scan(&record.ID, &record.PublicID, &record.OwnerID, &record.BlobHash, &record.Kind, &record.Model,
			&record.Name, &record.Description, &record.Tags, &record.Visibility, &record.ReviewStatus,
			&record.Status, &record.Downloads, &record.CreatedAt, &record.UpdatedAt, &baseRevisionID)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "skin asset was not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load skin asset")
		return
	}
	if record.Status != "active" {
		writeError(w, http.StatusNotFound, "skin asset was not found")
		return
	}
	claims, ok := requireCurrentWriteActor(w, r, tx)
	if !ok {
		return
	}
	if claims.Subject != record.OwnerID && !isSkinAdmin(claims) {
		writeError(w, http.StatusForbidden, "permission denied")
		return
	}
	if err = applySkinAssetUpdate(&record, request); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	snapshot := skinAssetContentSnapshot{
		PublicID: publicID, Model: record.Model, Name: record.Name,
		Description: record.Description, Tags: record.Tags, Visibility: record.Visibility,
		DefaultLocale: request.DefaultLocale, Localizations: request.Localizations, ReplaceLocalizations: replaceLocalizations,
	}
	snapshotRaw, err := json.Marshal(snapshot)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to encode skin revision")
		return
	}
	reviewConfig := loadReviewConfig(r.Context(), tx)
	operation := "edit"
	reviewRequired := catalogMutationReviewRequired(reviewConfig, operation) && !catalogMutationBypassesReview(claims)
	reviewStatus := "approved"
	reason := strings.TrimSpace(request.Reason)
	if reason == "" {
		reason = "Skin information update"
	}
	if baseRevisionID == nil {
		operation = "create"
		reviewRequired = catalogMutationReviewRequired(reviewConfig, operation) && !catalogMutationBypassesReview(claims)
		if strings.TrimSpace(request.Reason) == "" {
			reason = "New skin"
		}
	}
	if antiAbuseModerationRequired(r) {
		reviewRequired = true
	}
	if reviewRequired {
		reviewStatus = "pending"
	}
	if reviewRequired && snapshot.Visibility == "private" {
		if _, err = lockSkinAssetProfilesForPrivateVisibility(r.Context(), tx, record.ID, record.OwnerID); err != nil {
			if errors.Is(err, errPrivateSkinProfileConflict) {
				writeError(w, http.StatusConflict, errPrivateSkinProfileConflict.Error())
				return
			}
			writeError(w, http.StatusInternalServerError, "failed to validate player profile visibility")
			return
		}
	}
	created, err := createContentRevisionTx(r.Context(), tx, createContentRevisionParams{
		EntityType: "skin", EntityID: record.ID,
		AggregateType: "skin", AggregateKey: publicID, BaseRevision: baseRevisionID, Snapshot: snapshotRaw,
		Reason: reason, ActorID: claims.Subject, Status: reviewStatus, Source: "skin_metadata",
		Metadata: map[string]any{"skinId": publicID, "name": record.Name, "operation": operation}, Request: r,
	})
	if err != nil {
		if errors.Is(err, errReviewInProgress) {
			writeError(w, http.StatusConflict, errReviewInProgress.Error())
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to create skin revision")
		return
	}
	if !reviewRequired {
		if err = applySkinAssetSnapshotTx(r.Context(), tx, record.ID, record.OwnerID, created.RevisionID, claims.Subject, snapshot); err != nil {
			if errors.Is(err, errPrivateSkinProfileConflict) {
				writeError(w, http.StatusConflict, errPrivateSkinProfileConflict.Error())
				return
			}
			writeError(w, http.StatusInternalServerError, "failed to publish skin revision")
			return
		}
	}
	if err = enqueueRequestActivityTx(r, tx); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to persist skin library activity")
		return
	}
	if !reviewRequired {
		record, err = skinAssetByPublicID(r.Context(), tx, publicID, claims.Subject)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to load updated skin asset")
			return
		}
	}
	if err = tx.Commit(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to update skin asset")
		return
	}
	if reviewRequired {
		writeJSON(w, http.StatusOK, map[string]any{
			"updated": false, "reviewRequired": true, "revisionId": created.RevisionPublicID, "changeRequestId": created.ChangeRequestPublicID,
		})
		return
	}
	writeJSON(w, http.StatusOK, skinAssetJSON(record, claims))
}

func applySkinAssetSnapshotTx(ctx context.Context, tx pgx.Tx, assetID, ownerID, revisionID, actorID int64, snapshot skinAssetContentSnapshot) error {
	var oldModel, oldVisibility string
	var oldPublishedRevisionID *int64
	if err := tx.QueryRow(ctx, `select model,visibility,published_revision_id from skin_assets where id=$1 and status='active' for update`, assetID).
		Scan(&oldModel, &oldVisibility, &oldPublishedRevisionID); err != nil {
		return err
	}
	var profileIDs []int64
	var err error
	makePrivate := snapshot.Visibility == "private" && oldVisibility != "private"
	if makePrivate {
		profileIDs, err = lockSkinAssetProfilesForPrivateVisibility(ctx, tx, assetID, ownerID)
	} else if oldModel != snapshot.Model {
		profileIDs, err = lockProfilesUsingAsset(ctx, tx, assetID)
	}
	if err != nil {
		return err
	}
	if oldModel != snapshot.Model {
		if _, err = tx.Exec(ctx, `update player_profile_textures set model=$2 where asset_id=$1`, assetID, snapshot.Model); err != nil {
			return err
		}
	}
	if makePrivate {
		if _, err = tx.Exec(ctx, `delete from player_profile_textures texture using player_profiles profile
			where texture.profile_id=profile.id and texture.asset_id=$1 and profile.user_id<>$2`, assetID, ownerID); err != nil {
			return err
		}
		if _, err = tx.Exec(ctx, `delete from skin_wardrobe where asset_id=$1 and user_id<>$2`, assetID, ownerID); err != nil {
			return err
		}
	}
	if len(profileIDs) > 0 {
		if _, err = tx.Exec(ctx, `update player_profiles set updated_at=now() where id=any($1::bigint[])`, profileIDs); err != nil {
			return err
		}
	}
	command, err := tx.Exec(ctx, `update skin_assets set model=$2,display_name=$3,description=$4,tags=$5,
		visibility=$6,review_status='approved',published_revision_id=$7,updated_at=now() where id=$1 and status='active'`,
		assetID, snapshot.Model, snapshot.Name, snapshot.Description, snapshot.Tags, snapshot.Visibility, revisionID)
	if err != nil {
		return err
	}
	if command.RowsAffected() != 1 {
		return errors.New("skin asset was not updated")
	}
	if snapshot.ReplaceLocalizations {
		return replaceOwnedAssetLocalizationsTx(ctx, tx, "skin", assetID, revisionID, actorID, snapshot.DefaultLocale, snapshot.Localizations)
	}
	if oldPublishedRevisionID == nil {
		if _, err = tx.Exec(ctx, `update content_localizations set review_status='approved',published_revision_id=$3,updated_by=$4,updated_at=now()
			where subject_type=$1 and subject_id=$2`, "skin", assetID, revisionID, actorID); err != nil {
			return err
		}
	}
	return nil
}

func lockSkinAssetProfilesForPrivateVisibility(ctx context.Context, tx pgx.Tx, assetID, ownerID int64) ([]int64, error) {
	profileIDs, err := lockProfilesUsingAsset(ctx, tx, assetID)
	if err != nil || len(profileIDs) == 0 {
		return profileIDs, err
	}
	var conflict bool
	if err = tx.QueryRow(ctx, `select exists(select 1 from player_profile_textures texture
		join player_profiles profile on profile.id=texture.profile_id
		where texture.asset_id=$1 and profile.user_id=$2 and profile.status='active' and profile.visibility<>'private')`,
		assetID, ownerID).Scan(&conflict); err != nil {
		return nil, err
	}
	if conflict {
		return nil, errPrivateSkinProfileConflict
	}
	return profileIDs, nil
}

func rejectSkinRevisionTx(ctx context.Context, tx pgx.Tx, assetID int64, initialSubmission bool) error {
	reviewStatus := "approved"
	if initialSubmission {
		reviewStatus = "rejected"
	}
	command, err := tx.Exec(ctx, `update skin_assets set review_status=$2,updated_at=now()
		where id=$1 and status='active'`, assetID, reviewStatus)
	if err != nil {
		return err
	}
	if command.RowsAffected() != 1 {
		return errors.New("skin asset was not rejected")
	}
	if initialSubmission {
		if _, err = tx.Exec(ctx, `update content_localizations set review_status='rejected',updated_at=now()
			where subject_type='skin' and subject_id=$1 and published_revision_id is null`, assetID); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) deleteSkin(w http.ResponseWriter, r *http.Request, publicID string) {
	claims := currentClaims(r)
	if claims.Subject <= 0 {
		writeError(w, http.StatusUnauthorized, "authentication required")
		return
	}
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to delete skin asset")
		return
	}
	defer tx.Rollback(r.Context())
	if !lockSkinAccount(w, r, tx, claims.Subject) {
		return
	}
	var assetID, ownerID int64
	var blobHash string
	var status string
	err = tx.QueryRow(r.Context(), `select id,owner_id,blob_hash,status from skin_assets where public_id=$1 for update`, publicID).
		Scan(&assetID, &ownerID, &blobHash, &status)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "skin asset was not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load skin asset")
		return
	}
	if status != "active" {
		writeError(w, http.StatusNotFound, "skin asset was not found")
		return
	}
	claims, ok := requireCurrentWriteActor(w, r, tx)
	if !ok {
		return
	}
	if claims.Subject != ownerID && !isSkinAdmin(claims) {
		writeError(w, http.StatusForbidden, "permission denied")
		return
	}
	if err = s.softDeleteSkinAssetTx(r.Context(), tx, assetID, blobHash, "skin_asset_deleted"); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to delete skin asset")
		return
	}
	if err = enqueueRequestActivityTx(r, tx); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to persist skin library activity")
		return
	}
	if err = tx.Commit(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to delete skin asset")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"deleted": true})
}

func (s *Server) softDeleteSkinAssetTx(ctx context.Context, tx pgx.Tx, assetID int64, blobHash, reason string) error {
	if err := lockMinecraftTextureLifecycleStore(ctx, tx, blobHash); err != nil {
		return fmt.Errorf("lock skin texture lifecycle: %w", err)
	}
	profileIDs, err := lockProfilesUsingAsset(ctx, tx, assetID)
	if err != nil {
		return fmt.Errorf("lock equipped player profiles: %w", err)
	}
	if _, err = tx.Exec(ctx, `delete from player_profile_textures where asset_id=$1`, assetID); err != nil {
		return fmt.Errorf("unlink equipped skin asset: %w", err)
	}
	if len(profileIDs) > 0 {
		if _, err = tx.Exec(ctx, `update player_profiles set updated_at=now() where id=any($1::bigint[])`, profileIDs); err != nil {
			return fmt.Errorf("update affected player profiles: %w", err)
		}
	}
	if _, err = tx.Exec(ctx, `delete from skin_wardrobe where asset_id=$1`, assetID); err != nil {
		return fmt.Errorf("update skin wardrobes: %w", err)
	}
	command, err := tx.Exec(ctx, `update skin_assets set status='deleted',updated_at=now() where id=$1 and status='active'`, assetID)
	if err != nil {
		return err
	}
	if command.RowsAffected() != 1 {
		return errors.New("skin asset is not active")
	}
	if err = s.tombstoneUnreferencedMinecraftTextureBlobTx(ctx, tx, blobHash, reason); err != nil {
		return fmt.Errorf("retire unreferenced skin texture blob: %w", err)
	}
	return nil
}
