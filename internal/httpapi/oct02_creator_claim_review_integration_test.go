package httpapi

import (
	"net/http"
	"testing"
)

func TestOCT02CreatorIdentityClaimRequiresIndependentReviewerIntegration(t *testing.T) {
	f := newTEST013Fixture(t)
	var creatorID int64
	var claimPublicID string
	if err := f.db.QueryRow(f.ctx, `insert into creators(kind,name,normalized_name,review_status)
	 values('author','Synthetic independent author','synthetic independent author','approved') returning id`).Scan(&creatorID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.Exec(f.ctx, `insert into content_creator_bindings(subject_type,subject_id,creator_id,status,permission_granting)
	 values('mod',$1,$2,'approved',true)`, f.modID, creatorID); err != nil {
		t.Fatal(err)
	}
	if err := f.db.QueryRow(f.ctx, `insert into creator_claims(creator_id,user_id,proof_markdown) values($1,$2,'Synthetic proof') returning public_id`, creatorID, f.userIDs[f.editor]).Scan(&claimPublicID); err != nil {
		t.Fatal(err)
	}
	for _, token := range []string{f.editor, f.reviewer} {
		grantTEST044Permissions(t, f.ctx, f.db, f.userIDs[token], "creator.claim.review")
	}
	review := func(token string, status int) {
		f.require(t, token, http.MethodPatch, "/api/v1/admin/creator-claims/"+claimPublicID,
			map[string]any{"status": "approved", "note": "Synthetic independent review"}, status)
	}
	review(f.editor, http.StatusForbidden)
	var state string
	var derived bool
	if err := f.db.QueryRow(f.ctx, `select status from creator_claims where public_id=$1`, claimPublicID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if err := f.db.QueryRow(f.ctx, `select exists(select 1 from effective_project_access where user_id=$1 and source_type='author_claim' and project_id=$2)`, f.userIDs[f.editor], f.modID).Scan(&derived); err != nil {
		t.Fatal(err)
	}
	if state != "pending" || derived {
		t.Fatalf("self-review changed claim=%s derivedaccess=%v", state, derived)
	}
	if _, err := f.db.Exec(f.ctx, `with competitors as (
 insert into users(username,email,password_hash) select 'rival'||n, 'rival'||n||'@example.test','x' from generate_series(1,100)n returning id)
 insert into creator_claims(creator_id,user_id,proof_markdown) select $1,id,'Rival' from competitors`, creatorID); err != nil {
		t.Fatal(err)
	}
	review(f.reviewer, http.StatusOK)
	var rejected int
	if err := f.db.QueryRow(f.ctx, `select count(*) from creator_claims c join nats_outbox o on o.operation_id='creator-claim-rejected:'||c.public_id
 where c.creator_id=$1 and c.status='rejected' and o.event_type='creator.claim.rejected' and o.payload->>'recipientId'=c.user_id::text and o.payload#>>'{data,claimId}'=c.public_id`, creatorID).Scan(&rejected); err != nil || rejected != 100 {
		t.Fatal(rejected, err)
	}
	if err := f.db.QueryRow(f.ctx, `select exists(select 1 from effective_project_access where user_id=$1 and source_type='author_claim' and project_id=$2)`, f.userIDs[f.editor], f.modID).Scan(&derived); err != nil || !derived {
		t.Fatalf("independent approved claim missing derivedaccess=%v err=%v", derived, err)
	}
}
