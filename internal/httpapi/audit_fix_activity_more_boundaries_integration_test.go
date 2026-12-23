package httpapi

import (
	"bytes"
	"fmt"
	"net/http"
	"testing"

	"mcmods-cn-backend/internal/activity"
)

func auditFixInjectActivityFailure(t *testing.T, f test013Fixture, actor int64, on bool) {
	t.Helper()
	statement := `alter table activity_event_outbox drop constraint audit_reject_activity_boundary`
	if on {
		statement = fmt.Sprintf(`alter table activity_event_outbox add constraint audit_reject_activity_boundary check(user_id<>%d) not valid`, actor)
	}
	if _, err := f.db.Exec(f.ctx, statement); err != nil {
		t.Fatal(err)
	}
}
func auditFixRequireSpecificActivityError(t *testing.T, raw []byte, message string) {
	t.Helper()
	if !bytes.Contains(raw, []byte(message)) {
		t.Fatalf("unrelated error satisfied activity failure assertion: %s", raw)
	}
}

func TestAuditFixCMP003ServerCreateUpdateActivityIsAtomic(t *testing.T) {
	f := newTEST015ServerFixture(t)
	proof := f.proof(t, f.editor, "active", "clean", 100)
	request := test015Submission("atomic-activity.invalid:25565", proof)
	auditFixInjectActivityFailure(t, f.test013Fixture, f.userIDs[f.editor], true)
	before := f.serverFacts(t)
	raw := f.require(t, f.editor, http.MethodPost, "/api/v1/servers", request, 500)
	auditFixRequireSpecificActivityError(t, raw, "failed to persist server activity")
	f.serverUnchanged(t, before)
	auditFixInjectActivityFailure(t, f.test013Fixture, f.userIDs[f.editor], false)
	internalID, publicID := f.create(t, f.editor, request)
	grantTEST044Permissions(t, f.ctx, f.db, f.userIDs[f.editor], "project.edit."+publicID)
	update := updateMinecraftServerRequest{BaseProfileVersion: 1, serverProfile: serverProfile{Name: "Atomic updated server", ShortDescription: "summary", BodyMarkdown: "An updated server body with additional words", MinecraftVersions: []string{"1.21.1"}, Languages: []string{"en-US"}, PrimaryTag: "survival", OnlineMode: true, Links: []createServerLinkRequest{{Kind: "website", URL: "https://updated.example.invalid"}}, Mods: []createServerModRequest{{ID: "atomic_updated_mod", Version: "v2"}}}}
	auditFixInjectActivityFailure(t, f.test013Fixture, f.userIDs[f.editor], true)
	before = f.serverFacts(t)
	raw = f.require(t, f.editor, http.MethodPatch, "/api/v1/servers/"+publicID, update, 500)
	auditFixRequireSpecificActivityError(t, raw, "failed to persist server activity")
	f.serverUnchanged(t, before)
	auditFixInjectActivityFailure(t, f.test013Fixture, f.userIDs[f.editor], false)
	f.require(t, f.editor, http.MethodPatch, "/api/v1/servers/"+publicID, update, 200)
	var creates, edits, added, removed int
	if err := f.db.QueryRow(f.ctx, `select count(*) filter(where action_id=$2),count(*) filter(where action_id=$3),
 coalesce(sum(markdown_added_bytes) filter(where action_id=$3),0),coalesce(sum(markdown_deleted_bytes) filter(where action_id=$3),0)
 from activity_event_outbox where object_entity_type='minecraft_server' and object_internal_id=$1`, internalID, activity.ActionCreate, activity.ActionEdit).Scan(&creates, &edits, &added, &removed); err != nil {
		t.Fatal(err)
	}
	wantAdded, wantRemoved := activity.MarkdownDeltaBytes(request.BodyMarkdown, update.BodyMarkdown)
	if creates != 1 || edits != 1 || added != wantAdded || removed != wantRemoved {
		t.Fatalf("server create/edit/markdown=%d/%d/%d/%d want1/1/%d/%d", creates, edits, added, removed, wantAdded, wantRemoved)
	}
}

func TestAuditFixCMP003AdminBalanceAdjustmentActivityAndLedgerAreAtomic(t *testing.T) {
	f := newTEST013Fixture(t)
	grantTEST044Permissions(t, f.ctx, f.db, f.userIDs[f.reviewer], "economy.balance.write")
	var target string
	if err := f.db.QueryRow(f.ctx, `select public_id from users where id=$1`, f.userIDs[f.denied]).Scan(&target); err != nil {
		t.Fatal(err)
	}
	path := "/api/v1/admin/users/" + target + "/balances"
	request := adminBalanceAdjustmentRequest{CurrencyCode: "diamond", Mode: "adjust", Amount: new(int64(30)), IdempotencyKey: "adjust-30", Reason: "owned atomic activity fixture"}
	facts := func() (balance, ledgers int) {
		t.Helper()
		if err := f.db.QueryRow(f.ctx, `select coalesce((select balance.balance from user_currency_balances balance join currencies currency on currency.id=balance.currency_id where balance.user_id=$1 and currency.code='diamond'),0),(select count(*) from currency_transactions where user_id=$1)`, f.userIDs[f.denied]).Scan(&balance, &ledgers); err != nil {
			t.Fatal(err)
		}
		return
	}
	auditFixInjectActivityFailure(t, f, f.userIDs[f.reviewer], true)
	raw := f.require(t, f.reviewer, http.MethodPost, path, request, 500)
	auditFixRequireSpecificActivityError(t, raw, "failed to persist balance activity")
	if b, l := facts(); b != 0 || l != 0 {
		t.Fatalf("failed activity changed balance/ledger=%d/%d", b, l)
	}
	auditFixInjectActivityFailure(t, f, f.userIDs[f.reviewer], false)
	statuses := runTEST048ConcurrentRequests(t, f.ctx, f.origin.Client(), f.origin.URL, []string{f.reviewer, f.reviewer}, path, `{"currencyCode":"diamond","mode":"adjust","amount":30,"idempotencyKey":"adjust-30","reason":"owned atomic activity fixture"}`)
	if statuses[0] != 200 || statuses[1] != 200 {
		t.Fatalf("idempotent concurrent adjustment: %v", statuses)
	}
	if b, l := facts(); b != 30 || l != 1 {
		t.Fatalf("recovered balance/ledger=%d/%d", b, l)
	}
	f.require(t, f.reviewer, http.MethodPost, path, request, 200)
	request.Amount = new(int64(40))
	f.require(t, f.reviewer, http.MethodPost, path, request, 409)
	request.Mode, request.IdempotencyKey = "set", "set-30"
	request.Amount = new(int64(30))
	request.ExpectedBalance = new(int64(0))
	f.require(t, f.reviewer, http.MethodPost, path, request, 409)
	request.ExpectedBalance = request.Amount
	auditFixInjectActivityFailure(t, f, f.userIDs[f.reviewer], true)
	f.require(t, f.reviewer, http.MethodPost, path, request, 200)
	auditFixInjectActivityFailure(t, f, f.userIDs[f.reviewer], false)
	f.require(t, f.reviewer, http.MethodPost, path, request, 200)
	if b, l := facts(); b != 30 || l != 1 {
		t.Fatalf("set-to-current changed financial facts=%d/%d", b, l)
	}
	var intents int
	if err := f.db.QueryRow(f.ctx, `select count(*) from activity_event_outbox where user_id=$1`, f.userIDs[f.reviewer]).Scan(&intents); err != nil || intents != 1 {
		t.Fatalf("balance activity intents=%d want1 err=%v", intents, err)
	}
	for _, fields := range []map[string]any{{"mode": "set"}, {"mode": "set", "amount": nil}, {"mode": "set", "amount": -1}, {"amount": 0}} {
		fields["currencyCode"], fields["reason"], fields["expectedBalance"], fields["idempotencyKey"] = "diamond", "explicit zero", 30, "set-zero"
		f.require(t, f.reviewer, http.MethodPost, path, fields, 400)
	}
	request.IdempotencyKey = "set-zero"
	request.Amount = new(int64(0))
	f.require(t, f.reviewer, http.MethodPost, path, request, 200)
	if b, l := facts(); b != 0 || l != 2 {
		t.Fatalf("zero balance/ledger=%d/%d", b, l)
	}

}

func TestAuditFixCMP003RatingCreateUpdateDeleteActivityIsAtomic(t *testing.T) {
	f := newTEST013Fixture(t)
	grantTEST044Permissions(t, f.ctx, f.db, f.userIDs[f.editor], "rating.create")
	request := ratingUpsertRequest{OverallScore: 5, Scores: map[string]int{}, Message: "Owned atomic rating"}
	for _, dimension := range ratingDimensions["mod"] {
		request.Scores[dimension.Code] = 5
	}
	path := "/api/v1/ratings/mod/" + f.modCode
	auditFixInjectActivityFailure(t, f, f.userIDs[f.editor], true)
	raw := f.require(t, f.editor, http.MethodPut, path, request, 500)
	auditFixRequireSpecificActivityError(t, raw, "failed to persist rating activity")
	var rows, scores int
	if err := f.db.QueryRow(f.ctx, `select (select count(*) from content_ratings),(select count(*) from content_rating_scores)`).Scan(&rows, &scores); err != nil || rows != 0 || scores != 0 {
		t.Fatalf("failed create rating/scores=%d/%d err=%v", rows, scores, err)
	}
	auditFixInjectActivityFailure(t, f, f.userIDs[f.editor], false)
	f.require(t, f.editor, http.MethodPut, path, request, 200)
	// An identical PUT must not touch the rating, its dimensions, or the activity outbox.
	versions := func() string {
		var v string
		if err := f.db.QueryRow(f.ctx, `select xmin::text||':'||updated_at::text||':'||(select string_agg(xmin::text,',' order by dimension_code) from content_rating_scores) from content_ratings where author_id=$1`, f.userIDs[f.editor]).Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	original := versions()
	auditFixInjectActivityFailure(t, f, f.userIDs[f.editor], true)
	f.require(t, f.editor, http.MethodPut, path, request, 200)
	if versions() != original {
		t.Fatal("identical submission wrote rating rows")
	}
	auditFixInjectActivityFailure(t, f, f.userIDs[f.editor], false)
	request.OverallScore = 4
	for code := range request.Scores {
		request.Scores[code] = 4
	}
	auditFixInjectActivityFailure(t, f, f.userIDs[f.editor], true)
	raw = f.require(t, f.editor, http.MethodPut, path, request, 500)
	auditFixRequireSpecificActivityError(t, raw, "failed to persist rating activity")
	var overall int
	if err := f.db.QueryRow(f.ctx, `select overall_score from content_ratings where author_id=$1`, f.userIDs[f.editor]).Scan(&overall); err != nil || overall != 5 {
		t.Fatalf("failed update overall=%d err=%v", overall, err)
	}
	auditFixInjectActivityFailure(t, f, f.userIDs[f.editor], false)
	f.require(t, f.editor, http.MethodPut, path, request, 200)
	auditFixInjectActivityFailure(t, f, f.userIDs[f.editor], true)
	raw = f.require(t, f.editor, http.MethodDelete, path, nil, 500)
	auditFixRequireSpecificActivityError(t, raw, "failed to persist rating activity")
	if err := f.db.QueryRow(f.ctx, `select overall_score from content_ratings where author_id=$1`, f.userIDs[f.editor]).Scan(&overall); err != nil || overall != 4 {
		t.Fatalf("failed delete lost rating=%d err=%v", overall, err)
	}
	auditFixInjectActivityFailure(t, f, f.userIDs[f.editor], false)
	f.require(t, f.editor, http.MethodDelete, path, nil, 204)
	if err := f.db.QueryRow(f.ctx, `select (select count(*) from content_ratings),(select count(*) from content_rating_scores)`).Scan(&rows, &scores); err != nil || rows != 0 || scores != 0 {
		t.Fatalf("rating delete rows/scores=%d/%d err=%v", rows, scores, err)
	}
	var creates, edits, deletes int
	if err := f.db.QueryRow(f.ctx, `select count(*) filter(where action_id=$3),count(*) filter(where action_id=$4),count(*) filter(where action_id=$5)
 from activity_event_outbox where object_public_id=$1 and object_type_id=$2`, f.modCode, activity.ObjectRating, activity.ActionCreate, activity.ActionEdit, activity.ActionDelete).Scan(&creates, &edits, &deletes); err != nil || creates != 1 || edits != 1 || deletes != 1 {
		t.Fatalf("rating create/edit/delete intents=%d/%d/%d err=%v", creates, edits, deletes, err)
	}
}
