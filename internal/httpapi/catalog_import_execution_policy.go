package httpapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/jackc/pgx/v5"
	"mcmods-cn-backend/internal/security"
	"mcmods-cn-backend/internal/systemactor"
)

var errCatalogImportPolicyCancel = errors.New("catalog import cancelled by current execution policy")

type catalogImportPolicyCancellation struct{ Code string }

func (e catalogImportPolicyCancellation) Error() string { return e.Code }
func (e catalogImportPolicyCancellation) Is(target error) bool {
	return target == errCatalogImportPolicyCancel
}

func catalogImportRequestedMode(claims security.Claims, projectID string) string {
	if rule := selectedPermissionRule(claims.PermissionRules, "project.no-review."+projectID); rule != nil && !rule.Allow {
		return "review"
	}
	if automationScopedPermission(claims, "project.no-review", projectID) || claimsAllow(claims, "content.no-review") {
		return "automatic"
	}
	return "review"
}

// Share the same identity and permission checks at enqueue, execution and
// publication. The seeded non-login actor is the only system identity eligible.
func catalogImportCreatorTx(ctx context.Context, tx pgx.Tx, creatorID int64, projectID string) (security.Claims, error) {
	var eligible bool
	err := tx.QueryRow(ctx, `select (status='active' and username<>$2) or
		(status=$3 and username=$2 and lower(email)=lower($4) and password_hash='password-login-disabled')
		from users where id=$1 for share`, creatorID, systemactor.AutobotUsername,
		systemactor.AutobotStatus, systemactor.AutobotEmail).Scan(&eligible)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && !eligible {
		return security.Claims{}, catalogImportPolicyCancellation{"creator_unavailable_reupload_required"}
	}
	if err != nil {
		return security.Claims{}, err
	}
	resolved, err := resolveUsersRootPermissionsQuery(ctx, tx, []int64{creatorID})
	if err != nil {
		return security.Claims{}, err
	}
	actor := security.Claims{Subject: creatorID, PermissionRules: resolved[creatorID].Permissions}
	if claimsExplicitlyAllow(actor, "account.banned") || !automationScopedPermission(actor, "project.edit", projectID) {
		return security.Claims{}, catalogImportPolicyCancellation{"creator_permission_revoked_reupload_required"}
	}
	return actor, nil
}

func requireCatalogImportMode(w http.ResponseWriter, r *http.Request, tx pgx.Tx, projectID string) (string, bool) {
	requester := currentClaims(r)
	actor, err := catalogImportCreatorTx(r.Context(), tx, requester.Subject, projectID)
	if err != nil {
		if errors.Is(err, errCatalogImportPolicyCancel) {
			writeError(w, http.StatusForbidden, "没有导入该模组资料的权限")
		} else {
			writeError(w, http.StatusServiceUnavailable, "暂时无法核实导入权限")
		}
		return "", false
	}
	// A later grant must not upgrade a request made in review mode.
	if catalogImportRequestedMode(requester, projectID) == "review" {
		return "review", true
	}
	return catalogImportRequestedMode(actor, projectID), true
}

// Queue requirements are recorded, never granted. Current account and RBAC
// are resolved on this transaction's connection before execution/publication.
func catalogImportEligibilityTx(ctx context.Context, tx pgx.Tx, jobID, runToken string) (bool, error) {
	var creatorID, targetVersionID int64
	var projectID, mode string
	err := tx.QueryRow(ctx, `select coalesce(job.created_by,0),mod.project_code,job.requested_publication_mode,version.id
 from catalog_import_jobs job join mods mod on mod.id=job.mod_id
 join mod_content_versions version on version.id=job.target_version_id and version.mod_id=job.mod_id
 where job.id=$1 and job.run_token=$2 and job.status in ('validating','importing')`, jobID, runToken).Scan(&creatorID, &projectID, &mode, &targetVersionID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, errModExportLeaseLost
	}
	if err != nil {
		return false, err
	}
	// Use the same advisory -> target-row order as review/publication. Taking
	// a share lock here and upgrading it after the advisory lock can deadlock
	// concurrent automatic imports or an independent review of this version.
	if _, err = lockImportedContentVersionTx(ctx, tx, targetVersionID); errors.Is(err, pgx.ErrNoRows) {
		return false, catalogImportPolicyCancellation{"target_archived_reupload_required"}
	} else if err != nil {
		return false, err
	}
	if mode != "review" && mode != "automatic" {
		return false, catalogImportPolicyCancellation{"queue_mode_invalid_reupload_required"}
	}
	actor, err := catalogImportCreatorTx(ctx, tx, creatorID, projectID)
	if err != nil {
		return false, err
	}
	canActivate := mode == "automatic"
	if canActivate && catalogImportRequestedMode(actor, projectID) != "automatic" {
		return false, catalogImportPolicyCancellation{"automatic_permission_revoked_reupload_required"}
	}
	return canActivate, nil
}

func (s *Server) enforceCatalogImportExecutionPolicy(ctx context.Context, jobID, runToken string) (bool, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)
	_, err = catalogImportEligibilityTx(ctx, tx, jobID, runToken)
	if err == nil {
		return false, tx.Commit(ctx)
	}
	if !errors.Is(err, errCatalogImportPolicyCancel) {
		return false, err
	}
	cause := err
	if err = tx.Rollback(ctx); err != nil {
		return false, err
	}
	if err = s.cancelCatalogImportForPolicy(ctx, jobID, runToken, cause); err != nil {
		return false, err
	}
	return true, nil
}

func (s *Server) cancelCatalogImportForPolicy(ctx context.Context, jobID, runToken string, cause error) error {
	var policy catalogImportPolicyCancellation
	if !errors.As(cause, &policy) {
		return fmt.Errorf("invalid cancellation cause: %w", cause)
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err = lockCatalogImportAttemptTx(ctx, tx, jobID, runToken); err != nil {
		return err
	}
	if err = s.compensateCatalogImportArtifactsTx(ctx, tx, jobID, runToken, "catalog-import-policy-cancelled"); err != nil {
		return err
	}
	if err = deleteCatalogImportStagingTx(ctx, tx, jobID, runToken); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `insert into catalog_import_job_logs(job_id,level,stage,message) values($1,'warn','cancelled',$2)`, jobID, policy.Code); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `insert into audit_events(aggregate_type,aggregate_key,action,metadata) values('catalog_import_job',$1,'execution_cancelled',jsonb_build_object('reason',$2::text,'source','current_execution_policy'))`, jobID, policy.Code); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `update catalog_import_jobs set status='cancelled',current_stage='cancelled',progress=least(progress,99),error_code=$3,error_detail=jsonb_build_object('message','Import cancelled by current permissions or target state; upload again.'),finished_at=now(),heartbeat_at=now(),updated_at=now(),run_token='' where id=$1 and run_token=$2`, jobID, runToken, policy.Code); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
