package httpapi

import (
	"errors"
	"net/http"

	"github.com/jackc/pgx/v5"
	"mcmods-cn-backend/internal/security"
)

func projectMutationBypassesReview(claims security.Claims) bool {
	return claimsAllow(claims, "admin.*") || claimsAllow(claims, "project.no-review") || claimsAllow(claims, "content.no-review")
}

// Preserve a scoped denial even when a global or admin grant is present.
func projectPermission(claims security.Claims, permission, publicID string) bool {
	if publicID != "" {
		if rule := selectedPermissionRule(claims.PermissionRules, permission+"."+publicID); rule != nil {
			return rule.Allow
		}
	}
	if rule := selectedPermissionRule(claims.PermissionRules, permission); rule != nil {
		return rule.Allow
	}
	return claimsAllow(claims, "admin.*")
}

func canEditProjectRevision(claims security.Claims, projectType, publicID string) bool {
	return projectType != "" && publicID != "" && projectPermission(claims, "project.edit", publicID)
}

func bypassProjectReview(claims security.Claims, publicID string) bool {
	if rule := selectedPermissionRule(claims.PermissionRules, "project.no-review."+publicID); rule != nil && !rule.Allow {
		return false
	}
	return projectPermission(claims, "project.no-review", publicID) || claimsAllow(claims, "content.no-review")
}

func projectEditReviewRequired(config reviewConfig, claims security.Claims, projectType, publicID string) bool {
	var enabled bool
	switch projectType {
	case "mod":
		enabled = config.ModEdit
	case "modpack":
		enabled = config.ModpackEdit
	default:
		enabled = simpleProjectReviewRequired(config, projectType, "edit")
	}
	return enabled && !bypassProjectReview(claims, publicID)
}

type manualProjectEdit struct {
	createdContentRevision
	actor  security.Claims
	status string
}

// The caller owns the transaction and applies an approved snapshot with the
// same actor that authorized the revision after both target locks were held.
func createManualProjectEdit(w http.ResponseWriter, r *http.Request, tx pgx.Tx, params createContentRevisionParams) (manualProjectEdit, bool) {
	var edit manualProjectEdit
	if err := lockContentRevisionTx(r.Context(), tx, &params); err != nil {
		if errors.Is(err, errProjectRevisionBaseChanged) {
			writeError(w, http.StatusConflict, errProjectRevisionBaseChanged.Error())
		} else {
			writeError(w, http.StatusInternalServerError, "failed to lock project revision")
		}
		return edit, false
	}
	actor, ok := requireCurrentWriteActor(w, r, tx)
	if !ok {
		return edit, false
	}
	if !canEditProjectRevision(actor, params.EntityType, params.AggregateKey) {
		writeError(w, http.StatusForbidden, "permission denied")
		return edit, false
	}
	params.ActorID = actor.Subject
	params.Status = "approved"
	if antiAbuseModerationRequired(r) || projectEditReviewRequired(loadReviewConfig(r.Context(), tx), actor, params.EntityType, params.AggregateKey) {
		params.Status = "pending"
	}
	created, err := insertLockedContentRevisionTx(r.Context(), tx, params)
	if err != nil {
		if errors.Is(err, errReviewInProgress) {
			writeError(w, http.StatusConflict, errReviewInProgress.Error())
		} else {
			writeError(w, http.StatusInternalServerError, "failed to create project revision")
		}
		return edit, false
	}
	return manualProjectEdit{createdContentRevision: created, actor: actor, status: params.Status}, true
}
