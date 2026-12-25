package httpapi

import (
	"context"
	"errors"
	"net/http"

	"github.com/jackc/pgx/v5"
	"mcmods-cn-backend/internal/security"
)

type projectCreationTransactionResult struct {
	Response         any
	ProjectType      string
	ProjectID        int64
	ProjectPublicID  string
	SiteID           string
	ProjectTitle     string
	TargetURL        string
	ReviewStatus     string
	ChangeRequestID  int64
	ChangeRequestUID string
}

// The crawler has a service identity and a lease. Its callbacks run on the
// creation transaction so a project and its external source commit together.
type projectCreationTransactionHook struct {
	actor  func(context.Context, pgx.Tx) (security.Claims, error)
	finish func(context.Context, pgx.Tx, projectCreationTransactionResult) error
}

type projectCreationCommand struct {
	claims  security.Claims
	request *http.Request
	hook    *projectCreationTransactionHook
}
type projectCreationError struct {
	status  int
	message string
	cause   error
}

func (e *projectCreationError) Error() string { return e.message }
func (e *projectCreationError) Unwrap() error { return e.cause }
func projectFailure(status int, message string, cause error) (projectCreationTransactionResult, error) {
	return projectCreationTransactionResult{}, &projectCreationError{status, message, cause}
}

type projectActorFailure struct{ error }
type projectParentFailure struct{ error }

func writeCreationFailure(w http.ResponseWriter, err error) {
	if writeProjectIconFailure(w, err) || writeProjectReceiptError(w, err) {
		return
	}
	if errors.Is(err, errAutomationPermissionDenied) {
		writeCreateDenied(w)
		return
	}
	if errors.Is(err, errModSiteIDTaken) {
		writeAPIError(w, 409, "MOD_SITE_ID_CONFLICT", "模组站内 ID 已被占用", 0, map[string]any{"field": "siteId"})
		return
	}
	if writeCreatorChoice(w, err) {
		return
	}
	switch e := err.(type) {
	case *projectCreationError:
		writeError(w, e.status, e.message)
	case projectActorFailure:
		if errors.Is(e.error, errWriteAccountBanned) {
			writeAPIError(w, 403, "account_banned", "account is banned", 0, nil)
			return
		}
		if errors.Is(e.error, errWritePermissionDenied) {
			writeCreateDenied(w)
			return
		}
		writeCurrentWriteActorFailure(w, e.error)
	case projectParentFailure:
		writeSimpleProjectParentValidationError(w, e.error)
	default:
		writeModCreationError(w, err)
	}
}

func currentProjectCreation(w http.ResponseWriter, r *http.Request, tx pgx.Tx, kind string) (security.Claims, string, bool) {
	a, status, err := (projectCreationCommand{claims: currentClaims(r), request: r}).authorize(r.Context(), tx, kind)
	if err != nil {
		writeCreationFailure(w, err)
		return a, "", false
	}
	return a, status, true
}
func (cmd projectCreationCommand) authorize(ctx context.Context, tx pgx.Tx, projectType string) (security.Claims, string, error) {
	var actor security.Claims
	var err error
	if cmd.hook != nil {
		actor, err = cmd.hook.actor(ctx, tx)
		if err != nil {
			return actor, "", err
		}
	} else {
		actor, err = resolveCurrentWriteActorTx(ctx, tx, cmd.claims)
		if err != nil {
			return actor, "", projectActorFailure{err}
		}
	}
	config := loadReviewConfig(ctx, tx)
	allowed := claimsAllow(actor, projectCreatePermission(projectType))
	var review bool
	switch projectType {
	case "mod":
		review = config.ModCreate && !projectMutationBypassesReview(actor)
	case "modpack":
		review = config.ModpackCreate && !claimsAllow(actor, "content.no-review") && !claimsAllow(actor, "admin.*")
	default:
		review = simpleProjectReviewRequired(config, projectType, "create") && !projectMutationBypassesReview(actor)
	}
	if !allowed {
		return actor, "", &projectCreationError{http.StatusForbidden, "project creation permission is required", errAutomationPermissionDenied}
	}
	if review || cmd.request != nil && antiAbuseModerationRequired(cmd.request) {
		return actor, "pending", nil
	}
	return actor, "approved", nil
}

func (cmd projectCreationCommand) finish(ctx context.Context, tx pgx.Tx, result projectCreationTransactionResult) error {
	if cmd.hook != nil {
		if err := cmd.hook.finish(ctx, tx, result); err != nil {
			return err
		}
	}
	if cmd.request != nil {
		return enqueueRequestActivityTx(cmd.request, tx)
	}
	return nil
}
