package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"mcmods-cn-backend/internal/activity"
	"mcmods-cn-backend/internal/queue"
)

func TestCommunityTranslationRejectsMalformedLocalesBeforeStorage(t *testing.T) {
	s := &Server{}
	for _, locale := range []string{"", "!", "en--US", "中文", strings.Repeat("a", 64)} {
		raw, _ := json.Marshal(map[string]string{"targetLocale": locale})
		r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(string(raw)))
		w := httptest.NewRecorder()
		s.requestCommunityPostTranslation(w, r)
		if w.Code != 400 || !strings.Contains(w.Body.String(), `"code":"HTTP_400"`) {
			t.Fatalf("locale %q: %d %s", locale, w.Code, w.Body.String())
		}
		if _, err := s.enqueueCommunityPostTranslation(t.Context(), "post00001", 1, 2, "zh-CN", locale, "title", "body", 5, 10, aiConfigPayload{}, nil); err == nil {
			t.Fatalf("internal task admitted locale %q", locale)
		}
	}
}

func TestCleanupAndReviewTargetLookupErrorsIntegration(t *testing.T) {
	f := newAuditFixGRFixture(t)
	var users []string
	if err := f.db.QueryRow(f.ctx, `select array_agg(public_id order by id desc) from users where id=any($1::bigint[])`,
		[]int64{f.userIDs[f.editor], f.userIDs[f.reviewer]}).Scan(&users); err != nil {
		t.Fatal(err)
	}
	filter := activityCleanupFilterRequest{Users: []string{strings.ToUpper(users[0]), users[1], users[0]},
		Objects: []activityObjectFilter{{"MOD", f.otherModCode}, {"mod", f.modCode}, {"mod", f.otherModCode}}, Actions: []string{"view"}}
	got, err := f.server.normalizeActivityCleanupFilter(f.ctx, filter, time.Now())
	if err != nil || !slices.Equal(got.UserIDs, []int64{f.userIDs[f.reviewer], f.userIDs[f.editor]}) || len(got.ObjectRouteIDs) != 2 {
		t.Fatalf("batched identities: %+v, err=%v", got, err)
	}
	var routeIDs []int64
	if err = f.db.QueryRow(f.ctx, `select array_agg(id order by public_id=$1 desc) from public_routes where entity_type='mod' and public_id=any($2::text[])`,
		f.otherModCode, []string{f.modCode, f.otherModCode}).Scan(&routeIDs); err != nil || !slices.Equal(got.ObjectRouteIDs, routeIDs) {
		t.Fatalf("object order=%v want %v err=%v", got.ObjectRouteIDs, routeIDs, err)
	}
	request := func(handler http.HandlerFunc, method, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "/", strings.NewReader(body)).WithContext(f.ctx)
		r.SetPathValue("entityType", "mod")
		r.SetPathValue("publicId", "missing01")
		w := httptest.NewRecorder()
		handler(w, r)
		return w
	}
	for _, tc := range []struct {
		handler      http.HandlerFunc
		method, body string
		status       int
	}{
		{f.server.reviewLock, "GET", "", 404}, {f.server.subscribeReviewCompletion, "POST", "", 404},
		{f.server.previewActivityCleanup, "POST", `{"users":["missing01"],"actions":["view"]}`, 400},
		{f.server.previewActivityCleanup, "POST", `{"objects":[{"type":"mod","id":"missing01"}],"actions":["view"]}`, 400},
	} {
		w := request(tc.handler, tc.method, tc.body)
		if w.Code != tc.status {
			t.Fatalf("missing target: %d %s, want %d", w.Code, w.Body.String(), tc.status)
		}
	}
	// Exercise a failing target query inside a successfully opened transaction.
	if _, err := f.db.Exec(f.ctx, "alter table public_routes rename to unavailable_routes"); err != nil {
		t.Fatal(err)
	}
	defer f.db.Exec(f.ctx, "alter table unavailable_routes rename to public_routes")
	for _, tc := range []struct {
		handler               http.HandlerFunc
		method, body, message string
	}{
		{f.server.reviewLock, "GET", "", "review target is temporarily unavailable"},
		{f.server.subscribeReviewCompletion, "POST", "", "review target is temporarily unavailable"},
		{f.server.previewActivityCleanup, "POST", `{"users":["missing01"],"actions":["view"]}`, "failed to resolve activity cleanup filter"},
	} {
		w := request(tc.handler, tc.method, tc.body)
		status, code := 503, `"code":"REVIEW_TARGET_UNAVAILABLE"`
		if tc.body != "" {
			status, code = 500, `"code":"HTTP_500"`
		}
		if w.Code != status || !strings.Contains(w.Body.String(), tc.message) || !strings.Contains(w.Body.String(), code) {
			t.Fatalf("failed lookup: %d %s", w.Code, w.Body.String())
		}
	}
}

func TestCommentPinAfterDeletionDoesNotRecordActivityIntegration(t *testing.T) {
	f := newTEST038Fixture(t)
	item := f.comment(t, f.editor, f.modCode, "pin-race", "concurrent pin", "")
	var before int
	if err := f.db.QueryRow(f.ctx, "select count(*) from activity_event_outbox where object_public_id=$1 and action_id=$2", item.ID, activity.ActionEdit).Scan(&before); err != nil {
		t.Fatal(err)
	}
	tx, err := f.db.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(f.ctx)
	if _, err = tx.Exec(f.ctx, `update comments set status='deleted',body='',deleted_at=now() where public_id=$1`, item.ID); err != nil {
		t.Fatal(err)
	}
	result := auditCompletionAsyncJSON(f.test013Fixture, f.editor, http.MethodPut, "/api/v1/comments/"+item.ID+"/pin", nil)
	auditCompletionAwaitLocks(t, f.test013Fixture, 1)
	if err = tx.Commit(f.ctx); err != nil {
		t.Fatal(err)
	}
	got := <-result
	if got.err != nil || got.status != 409 || !strings.Contains(string(got.raw), `"code":"HTTP_409"`) {
		t.Fatalf("concurrent delete: %d %s err=%v", got.status, got.raw, got.err)
	}
	var after int
	if err = f.db.QueryRow(f.ctx, "select count(*) from activity_event_outbox where object_public_id=$1 and action_id=$2", item.ID, activity.ActionEdit).Scan(&after); err != nil || before != after {
		t.Fatalf("activity intents %d -> %d err=%v", before, after, err)
	}
}

type explainReportNeighbors struct{ reportSnapshotQueryer }

func (q explainReportNeighbors) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	return q.reportSnapshotQueryer.Query(ctx, "explain (analyze, costs off, timing off) "+sql, args...)
}

func TestReportCommentNeighborsUseBothIndexesAndOriginalTieOrderIntegration(t *testing.T) {
	f := newAuditFixGRFixture(t)
	tx, err := f.db.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(f.ctx)
	// Only the indexed comment facts are needed for this transaction-local scale fixture.
	if _, err = tx.Exec(f.ctx, "alter table comments disable trigger user"); err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	if _, err = tx.Exec(f.ctx, `insert into comments(target_type,target_id,author_id,body,status,created_at)
		select 'mod',$1,$2,'neighbor '||n,case when n%13=0 then 'hidden' when n%12=0 then 'deleted' else 'published' end,
		$3::timestamptz+((n-2500)/12)*interval '1 second' from generate_series(1,5000) n`, f.modID, f.userIDs[f.editor], at); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(f.ctx, "analyze comments"); err != nil {
		t.Fatal(err)
	}
	var anchorID int64
	if err = tx.QueryRow(f.ctx, "select min(id) from comments where created_at=$1", at).Scan(&anchorID); err != nil {
		t.Fatal(err)
	}
	for _, offset := range []time.Duration{0, 400 * time.Millisecond, 500 * time.Millisecond, 600 * time.Millisecond} {
		when := at.Add(offset)
		var want []string
		if err = tx.QueryRow(f.ctx, `select array(select public_id from comments where id<>$1 and target_type='mod' and target_id=$2
			and target_version_id is null and status in ('published','deleted') order by abs(extract(epoch from (created_at-$3::timestamptz))),id limit 4)`,
			anchorID, f.modID, when).Scan(&want); err != nil {
			t.Fatal(err)
		}
		rows, err := queryReportCommentNeighbors(f.ctx, tx, anchorID, "mod", f.modID, nil, when)
		if err != nil {
			t.Fatal(err)
		}
		got, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (string, error) {
			var id string
			err := row.Scan(&id, nil, nil, nil, nil, nil, nil)
			return id, err
		})
		if err != nil || !slices.Equal(got, want) {
			t.Fatalf("offset %v got %v want %v err=%v", offset, got, want, err)
		}
	}
	rows, err := queryReportCommentNeighbors(f.ctx, explainReportNeighbors{tx}, anchorID, "mod", f.modID, nil, at)
	if err != nil {
		t.Fatal(err)
	}
	lines, err := pgx.CollectRows(rows, pgx.RowTo[string])
	plan := strings.Join(lines, "\n")
	if err != nil || !strings.Contains(plan, "idx_comments_report_context_before") || !strings.Contains(plan, "idx_comments_report_context_after") {
		t.Fatalf("indexed report plan: %s, err=%v", plan, err)
	}
}

func TestBroadcastEmailResumesAtDurableBatchBoundaryIntegration(t *testing.T) {
	f := newAuditFixGRFixture(t)
	if _, err := f.db.Exec(f.ctx, `update user_notification_settings set email_enabled=false`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.Exec(f.ctx, `with recipients as (
		insert into users(username,email,password_hash,email_verified) select 'batch-'||n,'batch-'||n||'@example.test','unused',true
		from generate_series(1,$1::int) n returning id)
		insert into user_notification_settings(user_id,email_enabled) select id,true from recipients
		on conflict(user_id) do update set email_enabled=true`, broadcastEmailBatchSize+5); err != nil {
		t.Fatal(err)
	}
	worker := &NotificationWorker{db: f.db, cache: f.server.cache}
	event := notificationEvent{Action: "system", Title: "batch test", Body: "frozen mail", SendEmail: true}
	ctx := queue.WithEventID(f.ctx, "broadcast-batch-source")
	if err := worker.createSystemNotification(ctx, event); err != nil {
		t.Fatal(err)
	}
	var id int64
	if err := f.db.QueryRow(f.ctx, "select notification_id from broadcast_email_fanouts").Scan(&id); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.Exec(f.ctx, "delete from notifications where id=$1", id); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.Exec(f.ctx, `with late as (insert into users(username,email,password_hash,email_verified)
		values('late-user','late@example.test','unused',true) returning id) insert into user_notification_settings(user_id,email_enabled)
		select id,true from late on conflict(user_id) do update set email_enabled=true`); err != nil {
		t.Fatal(err)
	}
	if err := worker.createSystemNotification(ctx, event); err != nil {
		t.Fatal(err)
	}
	if n := f.number(t, `select count(*) from notifications where source_event_id='broadcast-batch-source'`); n != 0 {
		t.Fatalf("redelivery resurrected %d deleted broadcasts", n)
	}
	firstID, first := readBroadcastEmailBatch(t, f, id, 0)
	for range 2 {
		if err := worker.handleEvent(queue.WithEventID(f.ctx, firstID), first); err != nil {
			t.Fatal(err)
		}
	}
	n := f.number(t, `select count(*) from nats_outbox where event_type='notification.email.requested'`)
	if n <= 0 || n > broadcastEmailBatchSize {
		t.Fatalf("first batch delivered %d", n)
	}
	var after int64
	if err := f.db.QueryRow(f.ctx, "select last_user_id from broadcast_email_fanouts where notification_id=$1", id).Scan(&after); err != nil || after <= 0 {
		t.Fatalf("cursor=%d err=%v", after, err)
	}
	nextID, next := readBroadcastEmailBatch(t, f, id, after)
	for range 2 {
		if err := worker.handleEvent(queue.WithEventID(f.ctx, nextID), next); err != nil {
			t.Fatal(err)
		}
	}
	if n := f.number(t, `select count(*) from nats_outbox where event_type='notification.email.requested'
		and payload->>'body'='frozen mail' and event_id='broadcast-event-broadcast-batch-source-user-'||(payload->>'recipientId')`); n != broadcastEmailBatchSize+5 {
		t.Fatalf("total recipients=%d, want %d", n, broadcastEmailBatchSize+5)
	}
	if n := f.number(t, `select count(*) from broadcast_email_fanouts`); n != 0 {
		t.Fatalf("leftover cursors=%d", n)
	}
}
