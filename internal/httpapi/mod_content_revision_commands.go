package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"time"

	"mcmods-cn-backend/internal/activity"

	"github.com/jackc/pgx/v5"
)

func (s *Server) submitExistingModContentMutation(w http.ResponseWriter, r *http.Request, identity modIdentityRecord, snapshot modContentSnapshot, baseRevisionID *int64) {
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to start mod content revision")
		return
	}
	defer tx.Rollback(r.Context())
	result, err := s.createModContentRevisionTx(r, tx, identity, snapshot, baseRevisionID)
	if err != nil {
		log.Printf("submit mod content mutation failed: site=%s kind=%s operation=%s public_id=%s: %v",
			identity.SiteID, snapshot.Kind, snapshot.Operation, snapshot.PublicID, err)
		writeModContentSubmissionError(w, err)
		return
	}
	if err = tx.Commit(r.Context()); err != nil {
		log.Printf("commit mod content mutation failed: site=%s kind=%s operation=%s public_id=%s: %v",
			identity.SiteID, snapshot.Kind, snapshot.Operation, snapshot.PublicID, err)
		writeError(w, http.StatusInternalServerError, "failed to commit mod content revision")
		return
	}
	writeJSON(w, http.StatusOK, result)
}

type modContentAuthorizationError struct{ error }

func retryableContentWrite(err error) bool {
	var pg interface{ SQLState() string }
	if !errors.As(err, &pg) {
		return false
	}
	switch pg.SQLState() {
	case "40001", "40P01", "55P03":
		return true
	}
	return false
}

func writeModContentSubmissionError(w http.ResponseWriter, err error) {
	if retryableContentWrite(err) {
		writeAPIError(w, http.StatusConflict, "MOD_CONTENT_RETRY", "concurrent update, reload and retry", 0, nil)
		return
	}
	if errors.Is(err, errVersionImportConflict) {
		writeAPIError(w, 409, "MOD_CONTENT_IMPORT_ENVIRONMENT_CONFLICT", "Create a separate version or deactivate the incompatible import first", 0, nil)
		return
	}
	if errors.Is(err, errCatalogEditorConflict) || errors.Is(err, errReviewInProgress) {
		writeError(w, 409, err.Error())
		return
	}
	var auth modContentAuthorizationError
	if errors.As(err, &auth) {
		writeCurrentWriteActorFailure(w, auth.error)
		return
	}
	writeError(w, catalogEditorHTTPStatus(err), catalogEditorErrorMessage(err))
}

func (s *Server) createModContentRevisionTx(r *http.Request, tx pgx.Tx, identity modIdentityRecord, snapshot modContentSnapshot, baseRevisionID *int64) (modContentMutationResult, error) {
	if err := lockModContentParent(r.Context(), tx, identity.ID, true); err != nil {
		return modContentMutationResult{}, err
	}
	snapshot.ModID = identity.ID
	snapshot.ModPublicID = identity.UniqueID
	if err := lockModContentScope(r.Context(), tx, snapshot); err != nil {
		return modContentMutationResult{}, err
	}
	raw, err := json.Marshal(snapshot)
	if err != nil {
		return modContentMutationResult{}, err
	}
	aggregateType := modContentAggregateVersion
	if snapshot.Kind == "template" {
		aggregateType = modContentAggregateTemplate
	} else if snapshot.Kind == "section" || snapshot.Kind == "layout" {
		aggregateType = modContentAggregateSection
	} else if snapshot.Kind == "resource" {
		aggregateType = modContentAggregateResource
	}
	reason := "Mod content " + snapshot.Operation
	if snapshot.Version != nil && snapshot.Version.Reason != "" {
		reason = snapshot.Version.Reason
	} else if snapshot.Template != nil && snapshot.Template.Reason != "" {
		reason = snapshot.Template.Reason
	} else if snapshot.Section != nil && snapshot.Section.Reason != "" {
		reason = snapshot.Section.Reason
	} else if snapshot.Layout != nil && snapshot.Layout.Reason != "" {
		reason = snapshot.Layout.Reason
	} else if snapshot.Resource != nil && snapshot.Resource.Reason != "" {
		reason = snapshot.Resource.Reason
	}
	aggregateKey := modContentSnapshotAggregateKey(snapshot)
	entityType := aggregateType
	if snapshot.Kind == "resource" {
		entityType = "resource"
	}
	var entityID int64
	if err = tx.QueryRow(r.Context(), `select internal_id from public_routes where public_id=$1 and entity_type=$2`,
		snapshot.PublicID, entityType).Scan(&entityID); err != nil {
		return modContentMutationResult{}, fmt.Errorf("resolve mod content public identity: %w", err)
	}
	params := createContentRevisionParams{
		EntityType: entityType, EntityID: entityID,
		AggregateType: aggregateType, AggregateKey: aggregateKey, BaseRevision: baseRevisionID, Snapshot: raw,
		Reason: reason, Source: "user",
		Metadata: map[string]any{"kind": snapshot.Kind, "operation": snapshot.Operation, "modId": identity.UniqueID, "siteId": identity.SiteID, "publicId": snapshot.PublicID}, Request: r,
	}
	if err = lockContentRevisionTx(r.Context(), tx, &params); err != nil {
		return modContentMutationResult{}, err
	}
	claims, err := resolveCurrentWriteActorTx(r.Context(), tx, currentClaims(r))
	if err != nil {
		return modContentMutationResult{}, modContentAuthorizationError{err}
	}
	if !canEditMod(claims, identity) {
		return modContentMutationResult{}, modContentAuthorizationError{errWritePermissionDenied}
	}
	config := loadReviewConfig(r.Context(), tx)
	status := "approved"
	if antiAbuseModerationRequired(r) || (modContentReviewRequired(config, snapshot) && !catalogMutationBypassesReview(claims) && !canSkipProjectReview(claims, identity)) {
		status = "pending"
	}
	params.ActorID = claims.Subject
	params.Status = status
	created, err := insertLockedContentRevisionTx(r.Context(), tx, params)
	if err != nil {
		return modContentMutationResult{}, err
	}
	if status == "approved" {
		if err = publishModContentSnapshotTx(r.Context(), tx, created.RevisionID, snapshot, claims.Subject); err != nil {
			return modContentMutationResult{}, err
		}
		if err = appendReviewResolutionTx(r.Context(), tx, created.ChangeRequestID, "approved", claims.Subject, "automatic approval", r); err != nil {
			return modContentMutationResult{}, err
		}
		if err = appendCatalogPublishedReviewEventTx(r.Context(), tx, created.ChangeRequestID, claims.Subject, "automatic publication", r); err != nil {
			return modContentMutationResult{}, err
		}
	}
	activityID, err := insertModContentActivityTx(r.Context(), tx, claims.Subject, snapshot)
	if err != nil {
		return modContentMutationResult{}, err
	}
	skipRequestActivity(r)
	return modContentMutationResult{PublicID: snapshot.PublicID, RevisionID: created.RevisionPublicID, ChangeRequestID: created.ChangeRequestPublicID, ReviewStatus: status, ActivityEventID: activityID}, nil
}

func modContentSnapshotAggregateKey(snapshot modContentSnapshot) string {
	aggregateKey := snapshot.PublicID
	if snapshot.Kind == "resource" && snapshot.Resource != nil {
		aggregateKey += ":" + snapshot.Resource.VersionPublicID
	}
	return aggregateKey
}

func modContentReviewRequired(config reviewConfig, snapshot modContentSnapshot) bool {
	if snapshot.Operation == "create" {
		if snapshot.Kind == "section" {
			if snapshot.Section != nil && snapshot.Section.ParentPublicID != "" {
				return config.CatalogCreate
			}
			return config.ModContentSectionCreate
		}
		return config.CatalogCreate
	}
	if snapshot.Operation == "delete" {
		return config.CatalogDelete
	}
	return config.CatalogEdit
}

func insertModContentActivityTx(ctx context.Context, tx pgx.Tx, actorID int64, snapshot modContentSnapshot) (string, error) {
	actionID := activity.ActionEdit
	if snapshot.Operation == "create" {
		actionID = activity.ActionCreate
	} else if snapshot.Operation == "delete" {
		actionID = activity.ActionDelete
	}
	var eventID string
	err := tx.QueryRow(ctx, `insert into user_activity_events(user_id,action_id,object_type_id,object_route_id,occurred_at)
		select $1,$2,$3,route.id,$5 from public_routes route
		where route.entity_type='mod' and route.internal_id=$4 returning id::text`, actorID, actionID, activity.ObjectMod, snapshot.ModID, time.Now().UTC()).Scan(&eventID)
	return eventID, err
}
