package httpapi

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5"

	"mcmods-cn-backend/internal/security"
)

type modExportEntryContentSnapshot struct {
	PublicID        string `json:"publicId"`
	ModID           string `json:"modId"`
	Registry        string `json:"registry"`
	ObjectID        string `json:"objectId"`
	Locale          string `json:"locale"`
	ContentMarkdown string `json:"contentMarkdown"`
}

func (s *Server) reviewContentRevision(w http.ResponseWriter, r *http.Request) {
	revisionPublicID := strings.ToLower(strings.TrimSpace(r.PathValue("revisionId")))
	if !validCatalogPublicID(revisionPublicID) {
		writeError(w, http.StatusBadRequest, "invalid revision")
		return
	}
	var request reviewModRevisionRequest
	if err := decodeJSON(r, &request); err != nil || (request.Status != "approved" && request.Status != "rejected") {
		writeError(w, http.StatusBadRequest, "invalid review result")
		return
	}

	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to start review")
		return
	}
	defer tx.Rollback(r.Context())
	var changeRequestID int64
	var revisionID int64
	var submittedBy int64
	var aggregateType, aggregateKey, status, revisionEntityType string
	var revisionEntityID int64
	var baseRevisionID *int64
	var snapshotRaw, metadataRaw []byte
	err = tx.QueryRow(r.Context(), `
		select revision.id,request.id,coalesce(request.submitted_by,0),request.status,request.base_revision_id,revision.aggregate_type,
		       revision.aggregate_key,revision.snapshot,coalesce(revision.entity_type,''),coalesce(revision.entity_id,0),request.metadata
		from change_requests request join content_revisions revision on revision.id=request.proposed_revision_id
		where revision.public_id=$1 for update of request`, revisionPublicID,
	).Scan(&revisionID, &changeRequestID, &submittedBy, &status, &baseRevisionID, &aggregateType, &aggregateKey, &snapshotRaw, &revisionEntityType, &revisionEntityID, &metadataRaw)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "revision not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load revision")
		return
	}
	if status != "pending" {
		writeError(w, http.StatusConflict, "revision has already been reviewed")
		return
	}
	canReview := func(claims security.Claims) bool {
		allowed, lookupErr := canReviewContentSubmission(r.Context(), tx, claims, submittedBy,
			revisionEntityType, revisionEntityID, aggregateType, aggregateKey, snapshotRaw, metadataRaw)
		if lookupErr != nil {
			writeReviewLookupError(w, lookupErr)
			return false
		}
		if !allowed {
			writeError(w, 403, "permission denied")
		}
		return allowed
	}
	if !canReview(currentClaims(r)) {
		return
	}
	var claims security.Claims
	authorizeAfterLock := func() bool {
		var active bool
		claims, active = requireCurrentWriteActor(w, r, tx)
		if !active {
			return false
		}
		return canReview(claims)
	}
	if aggregateType == projectChangelogAggregate {
		var snapshot projectChangelogSnapshot
		if err = json.Unmarshal(snapshotRaw, &snapshot); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to decode changelog revision")
			return
		}
		var parent projectChangelogTarget
		err = tx.QueryRow(r.Context(), `select target.id,target.entity_type,target.internal_id,target.canonical_path
			from project_changelogs entry join public_routes target on target.id=entry.object_route_id
			where entry.public_id=$1`, aggregateKey).Scan(&parent.RouteID, &parent.EntityType, &parent.InternalID, &parent.CanonicalPath)
		var parentStatus string
		if err == nil {
			parent.Name, parentStatus, err = readProjectNameAndStatus(r.Context(), tx, parent.EntityType, parent.InternalID, true)
		}
		if errors.Is(err, pgx.ErrNoRows) {
			writeError(w, http.StatusNotFound, "changelog target not found")
			return
		}
		if err != nil {
			writeError(w, http.StatusServiceUnavailable, "failed to load changelog target")
			return
		}
		if request.Status == "approved" && parentStatus != "approved" {
			writeError(w, http.StatusConflict, "changelog target is no longer published")
			return
		}
		var changelogID int64
		var publishedRevisionID *int64
		var entryStatus string
		err = tx.QueryRow(r.Context(), `select id,published_revision_id,status from project_changelogs
			where public_id=$1 and object_route_id=$2 for update`, aggregateKey, parent.RouteID).Scan(&changelogID, &publishedRevisionID, &entryStatus)
		if errors.Is(err, pgx.ErrNoRows) {
			writeError(w, http.StatusNotFound, "changelog not found")
			return
		}
		if err != nil {
			writeError(w, http.StatusServiceUnavailable, "failed to load changelog")
			return
		}
		if request.Status == "approved" && entryStatus != "active" {
			writeError(w, http.StatusConflict, "changelog is no longer active")
			return
		}
		if !authorizeAfterLock() {
			return
		}
		if request.Status == "approved" && !sameRevision(baseRevisionID, publishedRevisionID) {
			if err = markChangeRequestConflictedTx(r.Context(), tx, changeRequestID, claims.Subject, request.Note, r); err == nil {
				err = tx.Commit(r.Context())
			}
			if err != nil {
				writeError(w, http.StatusInternalServerError, "failed to record changelog conflict")
				return
			}
			writeError(w, http.StatusConflict, "changelog changed after this request was submitted")
			return
		}
		if request.Status == "approved" {
			if err = applyProjectChangelogSnapshotTx(r.Context(), tx, changelogID, parent.RouteID, revisionID, claims.Subject, snapshot); err != nil {
				if errors.Is(err, errInvalidMinecraftVersionCodes) || errors.Is(err, errUnknownMinecraftVersionCodes) {
					writeError(w, http.StatusConflict, "the Minecraft version catalog changed after this request was submitted")
					return
				}
				writeError(w, http.StatusInternalServerError, "failed to publish changelog")
				return
			}
		} else if _, err = tx.Exec(r.Context(), `update project_changelogs set
			review_status=case when published_revision_id is null then 'rejected' else 'approved' end,updated_at=now() where id=$1`, changelogID); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to reject changelog")
			return
		}
		if err = appendReviewResolutionTx(r.Context(), tx, changeRequestID, request.Status, claims.Subject, request.Note, r); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to record changelog review")
			return
		}
		if request.Status == "approved" {
			if err = appendCatalogPublishedReviewEventTx(r.Context(), tx, changeRequestID, claims.Subject, request.Note, r); err != nil {
				writeError(w, http.StatusInternalServerError, "failed to record changelog publication")
				return
			}
		}
		code := "review_approved"
		if request.Status == "rejected" {
			code = "review_rejected"
		}
		if err = enqueueTemplatedNotificationTx(r.Context(), tx, "project_changelog.review."+request.Status, submittedBy, claims.Subject, code, map[string]string{
			"name": parent.Name + " - " + snapshot.ProjectVersion, "reason": request.Note,
		}, map[string]any{"changelogId": aggregateKey, "targetLabel": parent.Name, "url": parent.CanonicalPath + "?tab=changelog"}, ""); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to enqueue changelog review notification")
			return
		}
		if err = tx.Commit(r.Context()); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to commit changelog review")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"revisionId": revisionPublicID, "status": request.Status, "publicId": aggregateKey})
		return
	}
	if modContentAggregate(aggregateType) {
		var snapshot modContentSnapshot
		if err = json.Unmarshal(snapshotRaw, &snapshot); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to decode mod content revision")
			return
		}
		if err = tx.QueryRow(r.Context(), `select id,slug from mods where project_code=$1`, snapshot.ModPublicID).
			Scan(&snapshot.ModID, &snapshot.ModSiteID); err != nil {
			writeError(w, http.StatusNotFound, "mod content owner not found")
			return
		}
		if modContentSnapshotAggregateKey(snapshot) != aggregateKey {
			writeError(w, http.StatusConflict, "mod content revision identity mismatch")
			return
		}
		publishedRevisionID, publishedErr := publishedModContentRevisionTx(r.Context(), tx, snapshot)
		if retryableContentWrite(publishedErr) {
			writeModContentSubmissionError(w, publishedErr)
			return
		}
		if publishedErr != nil && !errors.Is(publishedErr, errCatalogEditorConflict) {
			writeError(w, http.StatusNotFound, "mod content subject not found")
			return
		}
		if err = lockContentAggregateTx(r.Context(), tx, aggregateType, aggregateKey); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to lock mod content")
			return
		}
		if !authorizeAfterLock() {
			return
		}
		if request.Status == "approved" && (publishedErr != nil || !sameRevision(baseRevisionID, publishedRevisionID)) {
			if err = markChangeRequestConflictedTx(r.Context(), tx, changeRequestID, claims.Subject, request.Note, r); err != nil {
				writeError(w, http.StatusInternalServerError, "failed to record mod content conflict")
				return
			}
			if err = tx.Commit(r.Context()); err != nil {
				writeError(w, http.StatusInternalServerError, "failed to commit mod content conflict")
				return
			}
			writeError(w, http.StatusConflict, "mod content changed after this request was submitted")
			return
		}
		if request.Status == "approved" {
			if err = publishModContentSnapshotTx(r.Context(), tx, revisionID, snapshot, claims.Subject); err != nil {
				if errors.Is(err, errCatalogEditorConflict) || retryableContentWrite(err) {
					writeModContentSubmissionError(w, err)
					return
				}
				writeError(w, http.StatusInternalServerError, "failed to publish mod content")
				return
			}
		} else if err = rejectPendingModContentCreateTx(r.Context(), tx, snapshot); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to reject mod content")
			return
		}
		if err = appendReviewResolutionTx(r.Context(), tx, changeRequestID, request.Status, claims.Subject, request.Note, r); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to record mod content review")
			return
		}
		if request.Status == "approved" {
			if err = appendCatalogPublishedReviewEventTx(r.Context(), tx, changeRequestID, claims.Subject, request.Note, r); err != nil {
				writeError(w, http.StatusInternalServerError, "failed to record mod content publication")
				return
			}
		}
		if err = tx.Commit(r.Context()); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to commit mod content review")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"revisionId": revisionPublicID, "status": request.Status, "publicId": snapshot.PublicID})
		return
	}
	if aggregateType == communityPostAggregate {
		var snapshot communityPostSnapshot
		if err = json.Unmarshal(snapshotRaw, &snapshot); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to decode community post revision")
			return
		}
		var postID, postAuthorID int64
		var publishedRevisionID *int64
		var title string
		if err = tx.QueryRow(r.Context(), `select id,author_id,published_revision_id,title from community_posts where public_id=$1 for update`, aggregateKey).
			Scan(&postID, &postAuthorID, &publishedRevisionID, &title); err != nil {
			writeError(w, http.StatusNotFound, "community post not found")
			return
		}
		if !authorizeAfterLock() {
			return
		}
		if request.Status == "approved" && !sameRevision(baseRevisionID, publishedRevisionID) {
			if err = markChangeRequestConflictedTx(r.Context(), tx, changeRequestID, claims.Subject, request.Note, r); err == nil {
				err = tx.Commit(r.Context())
			}
			if err != nil {
				writeError(w, http.StatusInternalServerError, "failed to record community post conflict")
				return
			}
			writeError(w, http.StatusConflict, "community post changed after this request was submitted")
			return
		}
		if request.Status == "approved" {
			if err = resolveCommunityPostCover(r.Context(), tx, submittedBy, postID, &snapshot); errors.Is(err, errCommunityPostCoverUnavailable) {
				writeAPIError(w, http.StatusConflict, "COMMUNITY_POST_COVER_UNAVAILABLE", err.Error(), 0, nil)
				return
			} else if err != nil {
				writeError(w, http.StatusInternalServerError, "failed to resolve community post cover")
				return
			}
			if err = applyCommunityPostSnapshotTx(r.Context(), tx, postID, revisionID, snapshot, security.Claims{Subject: submittedBy}); errors.Is(err, errCommunityPostProjectReferenceNotVisible) {
				writeError(w, http.StatusConflict, "community post project reference is no longer visible")
				return
			} else if err != nil {
				writeError(w, http.StatusInternalServerError, "failed to publish community post")
				return
			}
		} else {
			if publishedRevisionID == nil {
				if err = refundCommunityPostBountyTx(r.Context(), tx, postID, postAuthorID, aggregateKey, "review_rejected"); err != nil {
					writeError(w, http.StatusInternalServerError, "failed to refund rejected question bounty")
					return
				}
			}
			if _, err = tx.Exec(r.Context(), `update community_posts set
				review_status=case when published_revision_id is null then 'rejected' else 'approved' end,
 updated_at=case when published_revision_id is null then now() else updated_at end where id=$1`, postID); err != nil {
				writeError(w, http.StatusInternalServerError, "failed to reject community post")
				return
			}
		}
		if err = appendReviewResolutionTx(r.Context(), tx, changeRequestID, request.Status, claims.Subject, request.Note, r); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to record community post review")
			return
		}
		if request.Status == "approved" {
			if err = appendCatalogPublishedReviewEventTx(r.Context(), tx, changeRequestID, claims.Subject, request.Note, r); err != nil {
				writeError(w, http.StatusInternalServerError, "failed to record community post publication")
				return
			}
		}
		code := "review_approved"
		if request.Status == "rejected" {
			code = "review_rejected"
		}
		if err = enqueueTemplatedNotificationTx(r.Context(), tx, "community_post.review."+request.Status, submittedBy, claims.Subject, code, map[string]string{"name": title, "reason": request.Note}, map[string]any{
			"communityPostId": aggregateKey, "targetLabel": title, "url": communityPostPath(snapshot.Kind, aggregateKey),
		}, r.Header.Get("X-Request-ID")); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to persist community post review notification")
			return
		}
		if err = tx.Commit(r.Context()); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to commit community post review")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"revisionId": revisionPublicID, "status": request.Status, "publicId": aggregateKey})
		return
	}
	if aggregateType == modpackAggregate {
		var snapshot createModpackRequest
		if err = json.Unmarshal(snapshotRaw, &snapshot); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to decode modpack revision")
			return
		}
		var modpackID int64
		var publishedRevisionID *int64
		var title string
		if err = tx.QueryRow(r.Context(), `select id,published_revision_id,primary_name from modpacks where public_id=$1 for update`, aggregateKey).
			Scan(&modpackID, &publishedRevisionID, &title); err != nil {
			writeError(w, http.StatusNotFound, "modpack not found")
			return
		}
		if !authorizeAfterLock() {
			return
		}
		if request.Status == "approved" && !sameRevision(baseRevisionID, publishedRevisionID) {
			if err = markChangeRequestConflictedTx(r.Context(), tx, changeRequestID, claims.Subject, request.Note, r); err == nil {
				err = tx.Commit(r.Context())
			}
			if err != nil {
				writeError(w, http.StatusInternalServerError, "failed to record modpack conflict")
				return
			}
			writeError(w, http.StatusConflict, "modpack changed after this request was submitted")
			return
		}
		if request.Status == "approved" {
			canManageAuthors, canManageTeams := projectRelationshipPermissionsForClaims(claims)
			if !s.revalidatePublicationImages(w, r, tx, revisionID, "modpack", modpackID, &snapshot.IconURL, snapshot.GalleryImages) {
				return
			}
			if err = applyModpackSnapshotTx(r.Context(), tx, modpackID, revisionID, claims.Subject,
				canManageAuthors, canManageTeams, snapshot); err != nil {
				if errors.Is(err, errProjectModerationHidden) {
					writeProjectModerationConflict(w, r, tx, changeRequestID, claims.Subject)
					return
				}
				if writeProjectBindingConflict(w, err) {
					return
				}
				writeError(w, http.StatusInternalServerError, "failed to publish modpack")
				return
			}
		} else {
			if !allowProjectRevisionRejection(w, r, tx, modpackAggregate, modpackID, changeRequestID, claims.Subject) {
				return
			}
			if _, err = tx.Exec(r.Context(), `update modpacks set
				review_status=case when published_revision_id is null then 'rejected' else 'approved' end,updated_at=now() where id=$1`, modpackID); err != nil {
				writeError(w, http.StatusInternalServerError, "failed to reject modpack")
				return
			}
		}
		if err = appendReviewResolutionTx(r.Context(), tx, changeRequestID, request.Status, claims.Subject, request.Note, r); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to record modpack review")
			return
		}
		if request.Status == "approved" {
			if err = appendCatalogPublishedReviewEventTx(r.Context(), tx, changeRequestID, claims.Subject, request.Note, r); err != nil {
				writeError(w, http.StatusInternalServerError, "failed to record modpack publication")
				return
			}
		}
		code := "review_approved"
		if request.Status == "rejected" {
			code = "review_rejected"
		}
		if submittedBy > 0 {
			if err = enqueueTemplatedNotificationTx(r.Context(), tx, "notification.direct", submittedBy, 0, code, map[string]string{"name": title, "reason": request.Note}, map[string]any{
				"modpackId": aggregateKey, "targetLabel": title, "url": "/modpacks/" + snapshot.SiteID,
			}, ""); err != nil {
				writeError(w, http.StatusInternalServerError, "failed to persist modpack review notification")
				return
			}
		}
		if err = tx.Commit(r.Context()); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to commit modpack review")
			return
		}
		if !s.requireSecurityVersionRefresh(w, r, "review_modpack_revision", 0,
			s.refreshProjectACLVersion(r.Context())) {
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"revisionId": revisionPublicID, "status": request.Status, "publicId": aggregateKey})
		return
	}
	if aggregateType == simpleProjectAggregate {
		var snapshot simpleProjectSnapshot
		if err = json.Unmarshal(snapshotRaw, &snapshot); err != nil || normalizeSimpleProjectType(snapshot.ProjectType) == "" {
			writeError(w, http.StatusInternalServerError, "failed to decode project revision")
			return
		}
		var projectID int64
		var publishedRevisionID *int64
		var title string
		if err = tx.QueryRow(r.Context(), `select id,published_revision_id,primary_name from simple_projects
			where public_id=$1 and project_type=$2 for update`, aggregateKey, snapshot.ProjectType).
			Scan(&projectID, &publishedRevisionID, &title); err != nil {
			writeError(w, http.StatusNotFound, "project not found")
			return
		}
		if !authorizeAfterLock() {
			return
		}
		if request.Status == "approved" && !sameRevision(baseRevisionID, publishedRevisionID) {
			if err = markChangeRequestConflictedTx(r.Context(), tx, changeRequestID, claims.Subject, request.Note, r); err == nil {
				err = tx.Commit(r.Context())
			}
			if err != nil {
				writeError(w, http.StatusInternalServerError, "failed to record project conflict")
				return
			}
			writeError(w, http.StatusConflict, "project changed after this request was submitted")
			return
		}
		if request.Status == "approved" {
			canManageAuthors, canManageTeams := projectRelationshipPermissionsForClaims(claims)
			if !validModSiteID(snapshot.SiteID) {
				writeError(w, http.StatusConflict, errSimpleProjectRevisionSiteID.Error())
				return
			}
			parents, parentErr := resolveSimpleProjectParentsTx(r.Context(), tx, snapshot.ParentProjects)
			if errors.Is(parentErr, errUnavailableSimpleProjectParent) {
				writeError(w, http.StatusConflict, errUnavailableSimpleProjectParent.Error())
				return
			}
			if parentErr != nil {
				writeSimpleProjectParentValidationError(w, parentErr)
				return
			}
			if err = applySimpleProjectSnapshotTx(r.Context(), tx, projectID, revisionID, claims.Subject,
				canManageAuthors, canManageTeams, snapshot, parents); err != nil {
				if errors.Is(err, errProjectModerationHidden) {
					writeProjectModerationConflict(w, r, tx, changeRequestID, claims.Subject)
					return
				}
				writeError(w, http.StatusInternalServerError, "failed to publish project")
				return
			}
		} else {
			if !allowProjectRevisionRejection(w, r, tx, simpleProjectAggregate, projectID, changeRequestID, claims.Subject) {
				return
			}
			if _, err = tx.Exec(r.Context(), `update simple_projects set
				review_status=case when published_revision_id is null then 'rejected' else 'approved' end,updated_at=now()
				where id=$1`, projectID); err != nil {
				writeError(w, http.StatusInternalServerError, "failed to reject project")
				return
			}
		}
		if err = appendReviewResolutionTx(r.Context(), tx, changeRequestID, request.Status, claims.Subject, request.Note, r); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to record project review")
			return
		}
		if request.Status == "approved" {
			if err = appendCatalogPublishedReviewEventTx(r.Context(), tx, changeRequestID, claims.Subject, request.Note, r); err != nil {
				writeError(w, http.StatusInternalServerError, "failed to record project publication")
				return
			}
		}
		code := "review_approved"
		if request.Status == "rejected" {
			code = "review_rejected"
		}
		if submittedBy > 0 {
			if err = enqueueTemplatedNotificationTx(r.Context(), tx, "notification.direct", submittedBy, 0, code, map[string]string{"name": title, "reason": request.Note}, map[string]any{
				"projectId": aggregateKey, "projectType": snapshot.ProjectType, "targetLabel": title,
				"url": simpleProjectWebPath(snapshot.ProjectType, snapshot.SiteID),
			}, ""); err != nil {
				writeError(w, http.StatusInternalServerError, "failed to persist project review notification")
				return
			}
		}
		if err = tx.Commit(r.Context()); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to commit project review")
			return
		}
		if !s.requireSecurityVersionRefresh(w, r, "review_simple_project_revision", 0,
			s.refreshProjectACLVersion(r.Context())) {
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"revisionId": revisionPublicID, "status": request.Status, "publicId": aggregateKey})
		return
	}
	if catalogEditorAggregate(aggregateType) {
		if err = lockContentAggregateTx(r.Context(), tx, aggregateType, aggregateKey); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to lock catalog content")
			return
		}
		publishedRevisionID, publishedErr := publishedCatalogEditorRevisionTx(r.Context(), tx, aggregateKey)
		if publishedErr != nil {
			writeError(w, catalogEditorHTTPStatus(publishedErr), catalogEditorErrorMessage(publishedErr))
			return
		}
		if !authorizeAfterLock() {
			return
		}
		if request.Status == "approved" && !sameRevision(baseRevisionID, publishedRevisionID) {
			if err = markChangeRequestConflictedTx(r.Context(), tx, changeRequestID, claims.Subject, request.Note, r); err != nil {
				writeError(w, http.StatusInternalServerError, "failed to record catalog conflict")
				return
			}
			if err = tx.Commit(r.Context()); err != nil {
				writeError(w, http.StatusInternalServerError, "failed to commit catalog conflict")
				return
			}
			writeError(w, http.StatusConflict, "catalog content changed after this request was submitted")
			return
		}
		if request.Status == "approved" {
			if err = publishCatalogEditorSnapshotTx(r.Context(), tx, revisionID, snapshotRaw, claims.Subject); err != nil {
				writeError(w, catalogEditorHTTPStatus(err), catalogEditorErrorMessage(err))
				return
			}
		}
		if err = appendReviewResolutionTx(r.Context(), tx, changeRequestID, request.Status, claims.Subject, request.Note, r); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to record catalog review")
			return
		}
		if request.Status == "approved" {
			if err = appendCatalogPublishedReviewEventTx(r.Context(), tx, changeRequestID, claims.Subject, request.Note, r); err != nil {
				writeError(w, http.StatusInternalServerError, "failed to record catalog publication")
				return
			}
		}
		if err = tx.Commit(r.Context()); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to commit catalog review")
			return
		}
		s.cache.InvalidatePrefix(r.Context(), "global-tags:")
		s.cache.InvalidatePrefix(r.Context(), "recipe-types:")
		writeJSON(w, http.StatusOK, map[string]any{"revisionId": revisionPublicID, "status": request.Status})
		return
	}
	if aggregateType == catalogAggregateLocalization {
		var snapshot catalogLocalizationSnapshot
		if err = json.Unmarshal(snapshotRaw, &snapshot); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to decode localization revision")
			return
		}
		approvedAI := request.Status == "approved" && snapshot.Provenance == "ai"
		var taskCheck error
		if approvedAI {
			// Internal identifiers belong to the durable revision envelope.
			snapshot.EntityID = revisionEntityID
			taskCheck = verifyPendingCatalogTranslationTx(r.Context(), tx, snapshot)
			if taskCheck != nil && !errors.Is(taskCheck, errAIExecutionPolicy) {
				writeError(w, 500, "failed to verify translation task")
				return
			}
		}
		if err = lockContentAggregateTx(r.Context(), tx, aggregateType, aggregateKey); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to lock localization")
			return
		}
		if taskCheck != nil {
			if !authorizeAfterLock() {
				return
			}
			if err = markChangeRequestConflictedTx(r.Context(), tx, changeRequestID, claims.Subject, "translation source changed after this request was submitted", r); err != nil {
				writeError(w, http.StatusInternalServerError, "failed to record localization source conflict")
				return
			}
			if err = tx.Commit(r.Context()); err != nil {
				writeError(w, http.StatusInternalServerError, "failed to commit localization source conflict")
				return
			}
			writeError(w, http.StatusConflict, "translation source or target changed after this request was submitted")
			return
		}
		publicID := strings.ToLower(strings.TrimSpace(snapshot.SubjectPublicID))
		entityType := strings.TrimSpace(snapshot.SubjectType)
		entityID := snapshot.EntityID
		if publicID == "" || entityType == "" {
			if entityID <= 0 {
				writeError(w, http.StatusNotFound, "localized content subject not found")
				return
			}
			if err = tx.QueryRow(r.Context(), `select public_id,entity_type from catalog_entities where id=$1`, entityID).Scan(&publicID, &entityType); err != nil {
				writeProjectReadError(w, err, "localized content subject not found")
				return
			}
		}
		entity, _, loadErr := loadEditableContentSubjectTx(r.Context(), tx, publicID)
		if loadErr != nil && !errors.Is(loadErr, pgx.ErrNoRows) && !errors.Is(loadErr, errCatalogEditorNotFound) {
			writeError(w, 500, "failed to load localization subject")
			return
		}
		if loadErr != nil || entity.EntityType != entityType || (entityID > 0 && entity.EntityID != entityID) {
			writeError(w, http.StatusConflict, "localized content subject changed")
			return
		}
		entityID = entity.EntityID
		var publishedRevisionID *int64
		err = tx.QueryRow(r.Context(), `select published_revision_id from content_localizations
			where subject_id=$1 and subject_type=$2 and locale=$3 for update`, entityID, entityType, normalizeContentLocale(snapshot.Locale)).Scan(&publishedRevisionID)
		if errors.Is(err, pgx.ErrNoRows) {
			publishedRevisionID, err = nil, nil
		}
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to read published localization")
			return
		}
		if !authorizeAfterLock() {
			return
		}
		if request.Status == "approved" && !sameRevision(baseRevisionID, publishedRevisionID) {
			if err = markChangeRequestConflictedTx(r.Context(), tx, changeRequestID, claims.Subject, request.Note, r); err != nil {
				writeError(w, http.StatusInternalServerError, "failed to record localization conflict")
				return
			}
			if err = tx.Commit(r.Context()); err != nil {
				writeError(w, http.StatusInternalServerError, "failed to commit localization conflict")
				return
			}
			writeError(w, http.StatusConflict, "localization changed after this request was submitted")
			return
		}
		if request.Status == "approved" {
			if err = publishCatalogLocalizationSnapshotTx(r.Context(), tx, revisionID, snapshotRaw, claims.Subject); err != nil {
				writeError(w, http.StatusInternalServerError, "failed to publish localization")
				return
			}
		}
		if err = appendReviewResolutionTx(r.Context(), tx, changeRequestID, request.Status, claims.Subject, request.Note, r); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to record localization review")
			return
		}
		if request.Status == "approved" {
			if err = appendCatalogPublishedReviewEventTx(r.Context(), tx, changeRequestID, claims.Subject, request.Note, r); err != nil {
				writeError(w, http.StatusInternalServerError, "failed to record localization publication")
				return
			}
		}
		if err = tx.Commit(r.Context()); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to commit localization review")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"revisionId": revisionPublicID, "status": request.Status})
		return
	}
	if aggregateType == "creator" {
		var snapshot creatorSnapshot
		if err = json.Unmarshal(snapshotRaw, &snapshot); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to decode creator revision")
			return
		}
		var creatorID int64
		var kind, name string
		var publishedRevisionID *int64
		if err = tx.QueryRow(r.Context(), `select id,kind,name,published_revision_id
			from creators where public_id=$1 for update`, aggregateKey).
			Scan(&creatorID, &kind, &name, &publishedRevisionID); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to load creator")
			return
		}
		if !authorizeAfterLock() {
			return
		}
		if request.Status == "approved" && !sameRevision(baseRevisionID, publishedRevisionID) {
			if err = markChangeRequestConflictedTx(r.Context(), tx, changeRequestID, claims.Subject, request.Note, r); err != nil {
				writeError(w, http.StatusInternalServerError, "failed to record creator conflict")
				return
			}
			if err = tx.Commit(r.Context()); err != nil {
				writeError(w, http.StatusInternalServerError, "failed to commit creator conflict")
				return
			}
			writeError(w, http.StatusConflict, "creator changed after this request was submitted")
			return
		}
		if request.Status == "approved" {
			canManageMembers := claimsAllow(claims, "team.members.review") || claimsAllow(claims, "team.members.manage") || claimsAllow(claims, "admin.*")
			if err = s.applyCreatorSnapshotTx(r.Context(), tx, creatorID, revisionID, claims.Subject,
				submittedBy, canManageMembers, snapshot); err != nil {
				writeError(w, http.StatusInternalServerError, "failed to publish creator")
				return
			}
		} else if _, err = tx.Exec(r.Context(), `update creators set
			review_status=case when published_revision_id is null then 'rejected' else 'approved' end,
			updated_at=now() where id=$1`, creatorID); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to reject creator")
			return
		}
		if err = appendReviewResolutionTx(r.Context(), tx, changeRequestID, request.Status, claims.Subject, request.Note, r); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to record creator review")
			return
		}
		code := "review_approved"
		if request.Status == "rejected" {
			code = "review_rejected"
		}
		if submittedBy > 0 {
			if err = enqueueTemplatedNotificationTx(r.Context(), tx, "notification.direct", submittedBy, 0, code, map[string]string{"name": name, "reason": request.Note}, map[string]any{
				"creatorId": aggregateKey, "targetLabel": name, "url": creatorPath(kind, aggregateKey),
			}, ""); err != nil {
				writeError(w, http.StatusInternalServerError, "failed to persist creator review notification")
				return
			}
		}
		if err = tx.Commit(r.Context()); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to commit creator review")
			return
		}
		if !s.requireSecurityVersionRefresh(w, r, "review_creator_revision", 0,
			s.refreshProjectACLVersion(r.Context())) {
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"revisionId": revisionPublicID, "status": request.Status})
		return
	}
	if aggregateType == "blueprint" {
		var snapshot blueprintContentSnapshot
		if err = json.Unmarshal(snapshotRaw, &snapshot); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to decode blueprint revision")
			return
		}
		if err = lockContentAggregateTx(r.Context(), tx, aggregateType, aggregateKey); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to lock blueprint")
			return
		}
		var blueprintID int64
		var publishedRevisionID *int64
		if err = tx.QueryRow(r.Context(), `select id,published_revision_id from blueprints where public_id=$1 for update`, aggregateKey).Scan(&blueprintID, &publishedRevisionID); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to load published blueprint")
			return
		}
		if !authorizeAfterLock() {
			return
		}
		if request.Status == "approved" && !sameRevision(baseRevisionID, publishedRevisionID) {
			if err = markChangeRequestConflictedTx(r.Context(), tx, changeRequestID, claims.Subject, request.Note, r); err != nil {
				writeError(w, http.StatusInternalServerError, "failed to record blueprint conflict")
				return
			}
			if err = tx.Commit(r.Context()); err != nil {
				writeError(w, http.StatusInternalServerError, "failed to commit blueprint conflict")
				return
			}
			writeError(w, http.StatusConflict, "blueprint changed after this request was submitted")
			return
		}
		if request.Status == "approved" {
			if err = applyBlueprintContentSnapshotTx(r.Context(), tx, blueprintID, revisionID, submittedBy, snapshot); err != nil {
				writeError(w, http.StatusInternalServerError, "failed to publish blueprint")
				return
			}
		} else if _, err = tx.Exec(r.Context(), `update blueprints set review_status=case when published_revision_id is null then 'rejected' else 'approved' end,updated_at=now() where public_id=$1`, aggregateKey); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to reject blueprint")
			return
		}
		if err = appendReviewResolutionTx(r.Context(), tx, changeRequestID, request.Status, claims.Subject, request.Note, r); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to record blueprint review")
			return
		}
		code := "review_approved"
		if request.Status == "rejected" {
			code = "review_rejected"
		}
		if err = enqueueTemplatedNotificationTx(r.Context(), tx, "blueprint.review."+request.Status, submittedBy, claims.Subject, code, map[string]string{"name": snapshot.Title, "reason": request.Note}, map[string]any{
			"blueprintId": aggregateKey, "targetLabel": snapshot.Title, "url": "/blueprints/" + aggregateKey,
		}, r.Header.Get("X-Request-ID")); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to persist blueprint review notification")
			return
		}
		if err = tx.Commit(r.Context()); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to commit blueprint review")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"revisionId": revisionPublicID, "status": request.Status})
		return
	}
	if aggregateType == "skin" {
		var snapshot skinAssetContentSnapshot
		if err = json.Unmarshal(snapshotRaw, &snapshot); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to decode skin revision")
			return
		}
		if err = lockContentAggregateTx(r.Context(), tx, aggregateType, aggregateKey); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to lock skin revision")
			return
		}
		var assetID, ownerID int64
		var publishedRevisionID *int64
		if err = tx.QueryRow(r.Context(), `select id,owner_id,published_revision_id from skin_assets
			where public_id=$1 and status='active' for update`, aggregateKey).Scan(&assetID, &ownerID, &publishedRevisionID); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to load published skin")
			return
		}
		if !authorizeAfterLock() {
			return
		}
		if request.Status == "approved" && !sameRevision(baseRevisionID, publishedRevisionID) {
			if err = markChangeRequestConflictedTx(r.Context(), tx, changeRequestID, claims.Subject, request.Note, r); err != nil {
				writeError(w, http.StatusInternalServerError, "failed to record skin conflict")
				return
			}
			if err = tx.Commit(r.Context()); err != nil {
				writeError(w, http.StatusInternalServerError, "failed to commit skin conflict")
				return
			}
			writeError(w, http.StatusConflict, "skin changed after this request was submitted")
			return
		}
		if request.Status == "approved" {
			if err = applySkinAssetSnapshotTx(r.Context(), tx, assetID, ownerID, revisionID, submittedBy, snapshot); err != nil {
				if errors.Is(err, errPrivateSkinProfileConflict) {
					writeError(w, http.StatusConflict, errPrivateSkinProfileConflict.Error())
					return
				}
				writeError(w, http.StatusInternalServerError, "failed to publish skin revision")
				return
			}
		} else if err = rejectSkinRevisionTx(r.Context(), tx, assetID, publishedRevisionID == nil); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to reject skin revision")
			return
		}
		if err = appendReviewResolutionTx(r.Context(), tx, changeRequestID, request.Status, claims.Subject, request.Note, r); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to record skin review")
			return
		}
		code := "review_approved"
		if request.Status == "rejected" {
			code = "review_rejected"
		}
		if err = enqueueTemplatedNotificationTx(r.Context(), tx, "skin.review."+request.Status, submittedBy, claims.Subject, code, map[string]string{"name": snapshot.Name, "reason": request.Note}, map[string]any{
			"skinId": aggregateKey, "targetLabel": snapshot.Name, "url": "/skins/" + aggregateKey,
		}, r.Header.Get("X-Request-ID")); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to persist skin review notification")
			return
		}
		if err = tx.Commit(r.Context()); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to commit skin review")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"revisionId": revisionPublicID, "status": request.Status})
		return
	}
	if aggregateType != "catalog_resource" {
		writeError(w, http.StatusBadRequest, "unsupported content revision")
		return
	}
	var snapshot modExportEntryContentSnapshot
	if err = json.Unmarshal(snapshotRaw, &snapshot); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to decode revision")
		return
	}
	var entityID int64
	if err = tx.QueryRow(r.Context(), `select id from catalog_entities where public_id=$1 and entity_type='resource'`, snapshot.PublicID).Scan(&entityID); err != nil {
		writeError(w, http.StatusNotFound, "content resource not found")
		return
	}
	if err = lockContentAggregateTx(r.Context(), tx, aggregateType, aggregateKey); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to lock content")
		return
	}
	var publishedRevisionID *int64
	err = tx.QueryRow(r.Context(), `select published_revision_id from knowledge_pages
		where entity_id=$1 and locale=$2 for update`, entityID, snapshot.Locale).Scan(&publishedRevisionID)
	if errors.Is(err, pgx.ErrNoRows) {
		publishedRevisionID = nil
	} else if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load published content")
		return
	}
	if !authorizeAfterLock() {
		return
	}
	if request.Status == "approved" && !sameRevision(baseRevisionID, publishedRevisionID) {
		if err = markChangeRequestConflictedTx(r.Context(), tx, changeRequestID, claims.Subject, request.Note, r); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to record revision conflict")
			return
		}
		if err = tx.Commit(r.Context()); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to commit revision conflict")
			return
		}
		writeError(w, http.StatusConflict, "content changed after this request was submitted")
		return
	}
	if request.Status == "approved" {
		if err = publishModExportEntryContentTx(r.Context(), tx, revisionID, entityID, snapshot.Locale, snapshot.ContentMarkdown, claims.Subject); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to publish entry content")
			return
		}
	}
	if err = appendReviewResolutionTx(r.Context(), tx, changeRequestID, request.Status, claims.Subject, request.Note, r); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to record review")
		return
	}
	if err = tx.Commit(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to commit review")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"revisionId": revisionPublicID, "status": request.Status})
}
