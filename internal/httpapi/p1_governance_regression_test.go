package httpapi

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func TestCleanupClaimRechecksExpiryAndPolicyAfterWaitingIntegration(t *testing.T) {
	f := newTEST013Fixture(t)
	grantTEST044Permissions(t, f.ctx, f.db, f.userIDs[f.reviewer], "log.write")
	for _, tc := range []struct {
		name string
		want int
	}{
		{"expiry", http.StatusNotFound}, {"policy", http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			token, hash, err := newCleanupConfirmationToken()
			if err != nil {
				t.Fatal(err)
			}
			var id string
			if err = f.db.QueryRow(f.ctx, `insert into activity_cleanup_runs(source,initiated_by,status,filters,confirmation_hash,expires_at)
				values('manual',$1,'preview','{"membershipVersion":1,"summary":{"actions":["view"]}}',$2,clock_timestamp()+interval '15 minutes')
				returning public_id`, f.userIDs[f.reviewer], hash).Scan(&id); err != nil {
				t.Fatal(err)
			}
			tx, err := f.db.Begin(f.ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(f.ctx)
			if err = lockActivityRetentionPolicyTx(f.ctx, tx); err != nil {
				t.Fatal(err)
			}
			result := auditCompletionAsyncJSON(f, f.reviewer, http.MethodPost, "/api/v1/admin/activity-logs/cleanup/execute",
				activityCleanupExecuteRequest{PreviewID: id, ConfirmationToken: token, Confirmation: "DELETE 0"})
			auditCompletionAwaitLocks(t, f, 1)
			if tc.name == "expiry" {
				// The expiry falls after transaction start and before lock release.
				_, err = tx.Exec(f.ctx, `update activity_cleanup_runs set expires_at=clock_timestamp() where public_id=$1`, id)
			} else {
				config := defaultActivityRetentionConfig()
				delete(config.Actions, "view")
				_, err = tx.Exec(f.ctx, `insert into system_settings(key,value) values($1,$2::jsonb)
					on conflict(key) do update set value=excluded.value`, activityRetentionSettingKey, config)
			}
			if err != nil {
				t.Fatal(err)
			}
			if err = tx.Commit(f.ctx); err != nil {
				t.Fatal(err)
			}
			res := <-result
			if res.err != nil || res.status != tc.want {
				t.Fatalf("status=%d body=%s err=%v", res.status, res.raw, res.err)
			}
			var status string
			if err = f.db.QueryRow(f.ctx, `select status from activity_cleanup_runs where public_id=$1`, id).Scan(&status); err != nil || status != "preview" {
				t.Fatalf("status=%s err=%v", status, err)
			}
		})
	}
}

func TestCommentReportFreezesAllAttachmentStatesIntegration(t *testing.T) {
	f := newTEST038Fixture(t)
	comment := f.comment(t, f.editor, f.modCode, "report-evidence", "attachment evidence", "")
	grantTEST044Permissions(t, f.ctx, f.db, f.userIDs[f.otherEditor], "report.create")
	var commentID int64
	if err := f.db.QueryRow(f.ctx, "select id from comments where public_id=$1", comment.ID).Scan(&commentID); err != nil {
		t.Fatal(err)
	}
	type attachment struct {
		ID    string  `json:"public_id"`
		Name  string  `json:"original_name"`
		MIME  string  `json:"content_type"`
		Size  int64   `json:"size_bytes"`
		SHA   string  `json:"sha256"`
		Kind  string  `json:"kind"`
		State string  `json:"processing_status"`
		Share *string `json:"log_share_code"`
	}
	expected := map[string]string{"file": "ready", "queued": "processing", "failed": "failed", "shared": "ready"}
	for name, state := range expected {
		kind := "log"
		if name == "file" {
			kind = "file"
		}
		var fileID int64
		if err := f.db.QueryRow(f.ctx, `insert into oss_files(object_key,original_name,source_original_name,content_type,size_bytes,sha256,scan_status,uploader_id)
			values($1,'stored-name',$1,'text/plain',27,repeat('a',64),'clean',$2) returning id`, name, f.userIDs[f.editor]).Scan(&fileID); err != nil {
			t.Fatal(err)
		}
		if _, err := f.db.Exec(f.ctx, `insert into comment_attachments(comment_id,attachment_file_id,kind,processing_status) values($1,$2,$3,$4)`, commentID, fileID, kind, state); err != nil {
			t.Fatal(err)
		}
		if name == "shared" {
			if _, err := f.db.Exec(f.ctx, `with share as (
				insert into log_shares(public_code,owner_user_id,source_type,source_file_id,comment_scope_id,status,expires_at)
				values('shared-log-code',$1,'file',$2,$3,'ready',now()+interval '1 day') returning id
			) insert into comment_log_bindings(comment_id,attachment_file_id,log_share_id) select $3,$2,id from share`, f.userIDs[f.editor], fileID, commentID); err != nil {
				t.Fatal(err)
			}
		}
	}
	report := decodeTEST022Data[struct {
		ID string `json:"id"`
	}](t, f.require(t, f.otherEditor, http.MethodPost, "/api/v1/reports",
		map[string]string{"targetType": "comment", "targetId": comment.ID, "reasonCode": "spam", "detail": "attachment evidence"}, http.StatusCreated))
	if _, err := f.db.Exec(f.ctx, `update comment_attachments set processing_status='ready' where comment_id=$1`, commentID); err != nil {
		t.Fatal(err)
	}
	var raw []byte
	if err := f.db.QueryRow(f.ctx, `select snapshot.payload->'attachments' from report_snapshots snapshot join reports report on report.id=snapshot.report_id where report.public_id=$1`, report.ID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var items []attachment
	if err := json.Unmarshal(raw, &items); err != nil || len(items) != len(expected) {
		t.Fatalf("snapshot=%s err=%v", raw, err)
	}
	for _, a := range items {
		state, found := expected[a.Name]
		if !found || a.State != state || a.ID == "" || a.MIME != "text/plain" || a.Size != 27 || a.SHA != strings.Repeat("a", 64) ||
			(a.Name == "file") != (a.Kind == "file") || (a.Name == "shared") != (a.Share != nil) || (a.Share != nil && *a.Share != "shared-log-code") {
			t.Fatalf("unexpected evidence %+v", a)
		}
		delete(expected, a.Name)
	}
}
