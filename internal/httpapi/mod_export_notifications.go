package httpapi

import (
	"context"
	"fmt"
	"github.com/jackc/pgx/v5"
	"net/url"
)

// Terminal job facts and their notification intent share the same transaction.
// The fenced state transition calls this once; event redelivery retains the
// committed event ID and the existing NotificationWorker deduplication.
func enqueueModExportResultTx(ctx context.Context, tx pgx.Tx, jobID, status, failureMessage string) error {
	var recipientID int64
	var siteID, modName, state string
	var skipped int
	err := tx.QueryRow(ctx,
		`select coalesce(j.created_by,0),m.slug,m.primary_name,coalesce((j.error_detail->>'translationValuesSkipped')::int,0),`+importReviewStateSQL+`
		 from catalog_import_jobs j join mods m on m.id=j.mod_id where j.id=$1`, jobID,
	).Scan(&recipientID, &siteID, &modName, &skipped, &state)
	if err != nil {
		return fmt.Errorf("load import notification recipient: %w", err)
	}
	// A deleted account has no recipient; preserve the existing policy.
	if recipientID <= 0 {
		return nil
	}
	code := "mod_import_success"
	values := map[string]string{"name": modName, "skipped": fmt.Sprintf("%d", skipped), "error": ""}
	if status == "review" {
		code = "mod_import_review"
	}
	if status == "partial" {
		code = "mod_import_partial"
	}
	if status == "failed" {
		code = "mod_import_failure"
		values["error"] = "未知错误"
		if failureMessage != "" {
			values["error"] = failureMessage
		}
	}
	values["stage"], values["stageEn"] = importReviewLabels(state)
	return enqueueTemplatedNotificationTx(ctx, tx, "notification.direct", recipientID, 0, code, values, map[string]any{
		"type": "mod_export_import", "jobId": jobID, "modSiteId": siteID, "status": status,
		"translationValuesSkipped": skipped, "targetLabel": modName, "reviewStatus": state, "url": "/mods/" + siteID + "?importJobId=" + url.QueryEscape(jobID),
	}, "")
}

// A superseded revision was published. A later import does not retroactively
// turn that decision into a rejection.
const importReviewStateSQL = `(select case
 when bool_or(r.status in ('ready','partial') and not r.is_active) then 'pending'
 when bool_or(r.status='rejected') and bool_or(r.activated_at is not null) then 'mixed'
 when bool_or(r.status='rejected') then 'rejected'
 when bool_or(r.activated_at is not null) then 'published'
 else 'none' end from catalog_import_revisions r where r.job_id=j.id)`

func importReviewLabels(state string) (string, string) {
	switch state {
	case "pending":
		return "待审核", "Awaiting review"
	case "published":
		return "已发布", "Published"
	case "mixed":
		return "部分通过", "Partially approved"
	case "rejected":
		return "未通过", "Rejected"
	default:
		return "已处理", "Processed"
	}
}
func recordImportReviewResult(ctx context.Context, tx pgx.Tx, revision string) error {
	var jobID, state string
	err := tx.QueryRow(ctx, `select j.id from catalog_import_jobs j join catalog_import_revisions r on r.job_id=j.id where r.id=$1 for update of j`, revision).Scan(&jobID)
	if err != nil {
		return err
	}
	if err = tx.QueryRow(ctx, `update catalog_import_jobs j set current_stage=`+importReviewStateSQL+`,updated_at=now() where j.id=$1 returning current_stage`, jobID).Scan(&state); err != nil {
		return err
	}
	if state == "pending" {
		return nil
	}
	return enqueueModExportResultTx(ctx, tx, jobID, "review", "")
}
