package httpapi

import (
	"net/http"
	"testing"
)

// The applicant cannot issue their own grant, including through an admin wildcard.
func TestAuditREM_Q02EditorApplicationActualSelfReviewGateIntegration(t *testing.T) {
	for _, kind := range []string{"ordinary-applicant", "global-editor-reviewer", "content-reviewer", "scoped-content-reviewer", "scoped-editor-reviewer", "other-project-editor-reviewer", "administrator"} {
		t.Run(kind, func(t *testing.T) {
			f := newTEST013Fixture(t)
			actor := f.otherEditor
			grantTEST044Permissions(t, f.ctx, f.db, f.userIDs[actor], "project.editor.apply")
			app := decodeTEST022Data[projectEditorApplicationResponse](t, f.require(t, actor, http.MethodPost, "/api/v1/projects/mod/"+f.modCode+"/editor-applications", map[string]string{"proofMarkdown": "Synthetic current policy evidence"}, 201))
			permission := ""

			switch kind {
			case "global-editor-reviewer":
				permission = "project.editor.review"

			case "content-reviewer":
				permission = "content.review"
			case "scoped-content-reviewer":
				permission = "project.review." + f.modCode
			case "scoped-editor-reviewer":
				permission = "project.editor.review." + f.modCode
			case "other-project-editor-reviewer":
				permission = "project.editor.review." + f.otherModCode
			case "administrator":
				permission = "admin.*"

			}
			if permission != "" {
				grantTEST044Permissions(t, f.ctx, f.db, f.userIDs[actor], permission)
			}
			before := auditFixGovernanceActivityFacts(t, f)
			f.require(t, actor, http.MethodPatch, "/api/v1/admin/project-editor-applications/"+app.ID, map[string]string{"status": "approved", "note": "Current policy characterization"}, http.StatusForbidden)
			auditFixRequireProjectFactsUnchanged(t, before, auditFixGovernanceActivityFacts(t, f))
			grantTEST044Permissions(t, f.ctx, f.db, f.userIDs[f.reviewer], "project.editor.review")
			f.require(t, f.reviewer, http.MethodPatch, "/api/v1/admin/project-editor-applications/"+app.ID, map[string]string{"status": "approved", "note": "Independent reviewer"}, 200)
			var status string
			var applicant, reviewer int64
			var assignments int
			if err := f.db.QueryRow(f.ctx, `select status,user_id,reviewed_by,(select count(*) from project_editor_assignments where user_id=application.user_id and target_route_id=application.target_route_id and status='active') from project_editor_applications application where public_id=$1`, app.ID).Scan(&status, &applicant, &reviewer, &assignments); err != nil {
				t.Fatal(err)
			}
			if status != "approved" || applicant != f.userIDs[actor] || reviewer == applicant || reviewer != f.userIDs[f.reviewer] || assignments != 1 {
				t.Fatalf("policy facts=%s applicant=%d reviewer=%d assignments=%d", status, applicant, reviewer, assignments)
			}
		})
	}
}
