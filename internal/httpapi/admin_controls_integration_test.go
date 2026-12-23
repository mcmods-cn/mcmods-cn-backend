package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"mcmods-cn-backend/internal/activity"
	"mcmods-cn-backend/internal/antiabuse"
	"mcmods-cn-backend/internal/database"
	"mcmods-cn-backend/internal/domain"
)

func TestAdminRiskControlRevisionsAndPages(t *testing.T) {
	f := newTEST013Fixture(t)
	grantTEST044Permissions(t, f.ctx, f.db, f.userIDs[f.reviewer], "security.anti-abuse.write", "security.anti-abuse.read")
	var user string
	if err := f.db.QueryRow(f.ctx, `select public_id from users where id=$1`, f.userIDs[f.editor]).Scan(&user); err != nil {
		t.Fatal(err)
	}
	call := func(method, path string, b any, n int) []byte {
		return f.require(t, f.reviewer, method, "/api/v1/admin/anti-abuse/"+path, b, n)
	}
	risk := "users/" + user
	call("PATCH", risk, map[string]any{"trustLevel": "trusted"}, 400)
	call("PATCH", risk, map[string]any{"expectedRevision": 0, "riskScore": 712, "manuallyTrusted": true}, 200)
	call("PATCH", risk, map[string]any{"expectedRevision": 0, "riskScore": 0}, 409)
	call("PATCH", risk, map[string]any{"expectedRevision": 1, "trustLevel": "restricted"}, 200)
	got := decodeTEST022Data[riskState](t, call("GET", risk, nil, 200))
	if got.RiskScore != 712 || !got.ManuallyTrusted || got.Revision != 2 {
		t.Fatal(got)
	}
	call("PATCH", risk, map[string]any{"expectedRevision": 2, "riskScore": 0, "manuallyTrusted": false}, 200)
	got = decodeTEST022Data[riskState](t, call("GET", risk, nil, 200))
	if got.RiskScore != 0 || got.ManuallyTrusted || got.TrustLevel != "restricted" {
		t.Fatal(got)
	}
	cfg := decodeTEST022Data[antiabuse.Settings](t, call("GET", "config", nil, 200))
	cfg.EmergencyMode = true
	body := struct {
		antiabuse.Settings
		Expected int64 `json:"expectedRevision"`
	}{cfg, cfg.Revision}
	call("PUT", "config", body, 200)
	call("PUT", "config", body, 409)
	call("POST", "config/reset", map[string]int64{"expectedRevision": cfg.Revision}, 409)
	next := decodeTEST022Data[antiabuse.Settings](t, call("GET", "config", nil, 200))
	if !next.EmergencyMode || next.Revision != cfg.Revision+1 {
		t.Fatal(next)
	}
	grantTEST044Permissions(t, f.ctx, f.db, f.userIDs[f.otherEditor], "security.anti-abuse.write")
	preview := decodeTEST022Data[antiabuse.Settings](t, call("GET", "config/reset", nil, 200))
	if preview.EmergencyMode || preview.Revision != 0 {
		t.Fatalf("reset preview must contain defaults: %+v", preview)
	}
	reset, err := json.Marshal(map[string]int64{"expectedRevision": next.Revision})
	if err != nil {
		t.Fatal(err)
	}
	statuses := runTEST048ConcurrentRequests(t, f.ctx, f.origin.Client(), f.origin.URL,
		[]string{f.reviewer, f.otherEditor}, "/api/v1/admin/anti-abuse/config/reset", string(reset))
	if statuses[0] != 200 || statuses[1] != 409 {
		t.Fatalf("concurrent resets: %v", statuses)
	}
	saved := decodeTEST022Data[antiabuse.Settings](t, call("GET", "config", nil, 200))
	if saved.EmergencyMode || saved.Revision != next.Revision+1 {
		t.Fatalf("unexpected reset result: %+v", saved)
	}
	b := antiAbuseRestrictionRequest{UserID: user, Mode: "no_upload", Reason: "integration", DurationMinutes: 43201}
	call("POST", "restrictions", b, 400)
	b.DurationMinutes = 5
	call("POST", "restrictions", b, 201)
	call("POST", "restrictions", b, 201)
	path := "restrictions?userId=" + user + "&status=active&limit=1"
	type page struct {
		Items      []map[string]any
		NextCursor string
		HasMore    bool
	}
	first := decodeTEST022Data[page](t, call("GET", path, nil, 200))
	if !first.HasMore || len(first.Items) != 1 || first.Items[0]["state"] != "active" {
		t.Fatal(first)
	}
	suffix := "&cursor=" + url.QueryEscape(first.NextCursor)
	last := decodeTEST022Data[page](t, call("GET", path+suffix, nil, 200))
	if last.HasMore || len(last.Items) != 1 || first.Items[0]["public_id"] == last.Items[0]["public_id"] {
		t.Fatal(last)
	}
	call("GET", "restrictions?status=expired"+suffix, nil, 400)
	var id string
	if err := f.db.QueryRow(f.ctx, `insert into anti_abuse_events(action,outcome,user_id) values('upload.create','deny',$1),('upload.create','deny',$1) returning public_id`, f.userIDs[f.editor]).Scan(&id); err != nil {
		t.Fatal(err)
	}
	first = decodeTEST022Data[page](t, call("GET", "events?userId="+user+"&limit=1", nil, 200))
	if !first.HasMore || first.NextCursor == "" {
		t.Fatal(first)
	}
	review := map[string]any{"expectedRevision": 1, "disposition": "acknowledged", "note": "first"}
	call("PATCH", "events/"+id, review, 200)
	call("PATCH", "events/"+id, review, 409)
	call("GET", "overview", nil, 200)
	var reviews int
	if err := f.db.QueryRow(f.ctx, `select count(*) from anti_abuse_review_history where event_public_id=$1 and revision=2 and note='first'`, id).Scan(&reviews); err != nil || reviews != 1 {
		t.Fatal(reviews, err)
	}
	var bot = map[string]string{"kind": "allowed_bot", "label": "Test crawler", "token": "integration-secret-for-a-bot"}
	rule := decodeTEST022Data[struct{ ID string }](t, call("POST", "bot-rules", bot, 201))
	if _, err := f.db.Exec(f.ctx, `alter table app_logs add constraint reject_bot_delete check (action <> 'delete_anti_abuse_bot_rule')`); err != nil {
		t.Fatal(err)
	}
	call("DELETE", "bot-rules/"+rule.ID, nil, 500)
	if _, err := f.db.Exec(f.ctx, `alter table app_logs drop constraint reject_bot_delete`); err != nil {
		t.Fatal(err)
	}
	call("DELETE", "bot-rules/"+rule.ID, nil, 200)
	var total int
	if err := f.db.QueryRow(f.ctx, `select count(*) from app_logs where target=$1 and payload->>'label'='Test crawler'
    and payload->>'kind'='allowed_bot' and payload::text not like '%secret%' and payload::text not like '%hash%'
    and ((action='create_anti_abuse_bot_rule' and status=201) or (action='delete_anti_abuse_bot_rule' and status=200))`, rule.ID).Scan(&total); err != nil || total != 2 {
		t.Fatal(total, err)
	}
}

func TestAdminRiskRestrictionStatesAndEventLink(t *testing.T) {
	f := newTEST013Fixture(t)
	grantTEST044Permissions(t, f.ctx, f.db, f.userIDs[f.reviewer], "security.anti-abuse.read", "security.anti-abuse.write")
	call := func(method, path string, body any, status int) []byte {
		t.Helper()
		return f.require(t, f.reviewer, method, "/api/v1/admin/anti-abuse/"+path, body, status)
	}
	var account string
	uid := f.userIDs[f.editor]
	if err := f.db.QueryRow(f.ctx, "select public_id from users where id=$1", uid).Scan(&account); err != nil {
		t.Fatal(err)
	}
	var linked string
	if err := f.db.QueryRow(f.ctx, `with fixture as (
 insert into anti_abuse_restrictions(user_id,mode,actions,source,starts_at,ends_at,decision_source)
 values ($1,'cooldown',array['upload.create'],'automatic',now()-interval '1 hour',now()+interval '1 hour','test-decision'),
        ($1,'cooldown',array['upload.create'],'automatic',now()-interval '2 hours',now()-interval '1 hour',null),
        ($1,'cooldown',array['upload.create'],'automatic',now()+interval '1 hour',now()+interval '2 hours',null)
 returning public_id,decision_source
 ), event as (
 insert into anti_abuse_events(user_id,action,outcome,rule_codes,crawler_class,decision_source,created_at)
 values ($1,'upload.create','temp_block',array['rate_hour_user'],'suspicious_bot','test-decision','2026-01-02T00:00:00Z')
 )
 select public_id from fixture where decision_source='test-decision'`, uid).Scan(&linked); err != nil {
		t.Fatal(err)
	}

	type eventPage struct {
		Items []struct {
			Action, Outcome, Disposition, CrawlerClass, RestrictionID string
			Rules                                                     []string
		}
		Labels map[string]string
	}
	path := "events?userId=" + account + "&disposition=unreviewed&outcome=temp_block"
	events := decodeTEST022Data[eventPage](t, call("GET", path+"&from=2026-01-02T00:00:00Z", nil, 200))
	if len(events.Items) != 1 || events.Items[0].RestrictionID != linked {
		t.Fatalf("event did not link to its restriction: %+v", events.Items)
	}
	e := events.Items[0]
	if e.Action != "upload.create" || e.Outcome != "temp_block" || e.Disposition != "unreviewed" || e.CrawlerClass != "suspicious_bot" || len(e.Rules) != 1 || e.Rules[0] != "rate_hour_user" {
		t.Fatalf("lost stable event codes: %+v", e)
	}
	for _, code := range []string{e.Action, e.Outcome, e.Disposition, e.CrawlerClass, e.Rules[0]} {
		if label := events.Labels[code]; label == "" || label == code {
			t.Fatalf("missing event label %q", code)
		}
	}
	if p := decodeTEST022Data[eventPage](t, call("GET", path+"&to=2026-01-02T00:00:00Z", nil, 200)); len(p.Items) != 0 {
		t.Fatalf("upper time bound must be exclusive: %+v", p.Items)
	}
	call("GET", path+"&from=2026-01-02T00:00:00Z&to=2026-01-02T00:00:00Z", nil, 400)
	call("GET", path+"&disposition=acknowledged", nil, 400)

	type restrictionPage struct {
		Items []struct {
			ID    string `json:"public_id"`
			State string
			AsOf  time.Time
		}
		Modes   map[string]restrictionMode
		Actions []string
	}
	check := func(state, id string) string {
		t.Helper()
		path := "restrictions?mode=cooldown&userId=" + account + "&status=" + state
		if id != "" {
			path += "&id=" + id
		}
		p := decodeTEST022Data[restrictionPage](t, call("GET", path, nil, 200))
		if len(p.Items) != 1 || p.Items[0].State != state || p.Items[0].ID == "" || p.Items[0].AsOf.IsZero() || id != "" && p.Items[0].ID != id {
			t.Fatalf("unexpected %s restriction: %+v", state, p.Items)
		}
		if !p.Modes["cooldown"].RequiresActions || !p.Modes["read_only"].Global || !slices.Equal(p.Modes["no_upload"].DefaultActions, []string{"upload.create"}) || !slices.Contains(p.Actions, "upload.create") {
			t.Fatalf("unexpected restriction options: %+v", p)
		}
		return p.Items[0].ID
	}
	check("active", linked)
	reason := map[string]string{"reason": "verified account"}
	for _, state := range []string{"expired", "scheduled"} {
		call("PATCH", "restrictions/"+check(state, ""), reason, 404)
	}
	active := func() int {
		return decodeTEST022Data[struct{ ActiveRestrictions int }](t, call("GET", "overview", nil, 200)).ActiveRestrictions
	}
	before := active()
	call("PATCH", "restrictions/"+linked, reason, 200)
	check("lifted", linked)
	call("PATCH", "restrictions/"+linked, reason, 404)
	if after := active(); before != 1 || after != 0 {
		t.Fatalf("overview counts: before=%d after=%d", before, after)
	}
}

func TestAdminTemplateCASAndLocaleDelta(t *testing.T) {
	f := newTEST013Fixture(t)
	grantTEST044Permissions(t, f.ctx, f.db, f.userIDs[f.reviewer], "admin.config.read", "admin.config.write")
	const path = "/api/v1/admin/mod-content-attribute-templates"
	type template struct {
		TemplatePublicID, DefaultLocale string
		UpdatedAt                       time.Time
		PageNames                       map[string]string
	}
	list := decodeTEST022Data[struct{ Items []template }](t, f.require(t, f.reviewer, "GET", path, nil, 200))
	if len(list.Items) == 0 {
		t.Fatal("missing builtins")
	}
	a := list.Items[0]
	endpoint := path + "/" + a.TemplatePublicID
	edit := adminModContentAttributeTemplateEdit{ExpectedUpdatedAt: a.UpdatedAt, Localizations: []catalogLocalizationEdit{{Locale: a.DefaultLocale, Name: "First"}}}
	changed := decodeTEST022Data[template](t, f.require(t, f.reviewer, "PUT", endpoint, edit, 200))
	f.require(t, f.reviewer, "PUT", endpoint, edit, 409)
	other := "zh-CN"
	if a.DefaultLocale == other {
		other = "en-US"
	}
	edit.ExpectedUpdatedAt = changed.UpdatedAt
	edit.Localizations = []catalogLocalizationEdit{{Locale: other, Name: "Second"}}
	changed = decodeTEST022Data[template](t, f.require(t, f.reviewer, "PUT", endpoint, edit, 200))
	if changed.PageNames[a.DefaultLocale] != "First" || changed.PageNames[other] != "Second" {
		t.Fatalf("translations lost: %v", changed)
	}
}
func TestActivityManualLockProtectsRunningAndSparseMembers(t *testing.T) {
	f := newTEST013Fixture(t)
	ctx := f.ctx
	var id string
	if err := f.db.QueryRow(ctx, `insert into activity_cleanup_runs(source,status,filters,started_at,matched_count)
 values('manual','running',jsonb_build_object('membershipVersion',1,'eventIds',array[9223372036854775806::bigint,9223372036854775807::bigint],'snapshotBefore',now(),'batchSize',1),now()-interval '3 minutes',2) returning public_id`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	assert := func(ctx context.Context, status string, offset int, present bool) {
		var actual string
		var count int
		var ids bool
		if err := f.db.QueryRow(ctx, `select status,member_offset,filters?'eventIds' from activity_cleanup_runs where public_id=$1`, id).Scan(&actual, &count, &ids); err != nil || actual != status || count != offset || ids != present {
			t.Fatalf("%s %d %t %v", actual, count, ids, err)
		}
	}
	if err := database.WithAdvisoryLock(ctx, f.db, activityRetentionLock, true, func(_ *pgxpool.Conn) error {
		repairActivityCleanupRuns(ctx, f.db)
		assert(ctx, "running", 0, true)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	repairActivityCleanupRuns(ctx, f.db)
	assert(ctx, "completed", 2, false)
}

func TestReportTakeoverCASAndScopedModerationReceipts(t *testing.T) {
	f := newTEST013Fixture(t)
	grantTEST044Permissions(t, f.ctx, f.db, f.userIDs[f.otherEditor], "report.create")
	for _, who := range []string{f.editor, f.denied, f.reviewer} {
		grantTEST044Permissions(t, f.ctx, f.db, f.userIDs[who], "report.review", "report.action.takeover", "report.action.delete")
	}
	create := func() string {
		created := decodeTEST022Data[struct{ ID string }](t, f.require(t, f.otherEditor, "POST", "/api/v1/reports", createUnifiedReportRequest{TargetType: "mod", TargetID: f.modCode, ReasonCode: "other", CustomReason: "Independent investigation", Detail: "Owned fixture"}, 201))
		path := "/api/v1/admin/reports/" + created.ID
		f.require(t, f.reviewer, "POST", path+"/claim", map[string]int{"expectedVersion": 1}, 200)
		return path
	}
	path := create()
	statuses := runTEST048ConcurrentRequests(t, f.ctx, f.origin.Client(), f.origin.URL, []string{f.editor, f.denied}, path+"/takeover", `{"expectedVersion":2,"reason":"independent review"}`)
	if statuses[0] != 200 || statuses[1] != 409 {
		t.Fatal(statuses)
	}
	decision := resolveUnifiedReportRequest{ExpectedVersion: 2, Conclusion: "valid", Note: "verified", DeleteTarget: true, IdempotencyKey: "same-client-key"}
	if reply := f.require(t, f.reviewer, "POST", path+"/resolve", decision, 409); !bytes.Contains(reply, []byte("REPORT_CHANGED")) {
		t.Fatal(string(reply))
	}
	f.require(t, f.reviewer, "POST", path+"/takeover", map[string]any{"expectedVersion": 3, "reason": "returned to me"}, 200)
	decision.ExpectedVersion = 4
	mine := decodeTEST022Data[adminReportPage](t, f.require(t, f.reviewer, "GET", "/api/v1/admin/reports?mine=true", nil, 200))
	if len(mine.Items) != 1 || !mine.Items[0].ClaimedByCurrentUser || mine.Items[0].LockVersion != 4 {
		t.Fatal(mine)
	}
	f.require(t, f.reviewer, "POST", path+"/resolve", decision, 200)
	for _, same := range []bool{true, false} {
		retry := decision
		if !same {
			retry.Note = "different judgement"
		}
		response := f.require(t, f.reviewer, "POST", path+"/resolve", retry, 409)
		var conflict struct {
			Details struct {
				AlreadyProcessed bool
				LockVersion      int
			}
		}
		if err := json.Unmarshal(response, &conflict); err != nil || conflict.Details.AlreadyProcessed != same || conflict.Details.LockVersion != 5 {
			t.Fatal(string(response), err)
		}
	}
	type detail struct {
		History           []struct{ Kind string }
		HistoryNextCursor string
	}
	first := decodeTEST022Data[detail](t, f.require(t, f.reviewer, "GET", path+"?historyLimit=1", nil, 200))
	if len(first.History) != 1 || first.History[0].Kind != "review" || first.HistoryNextCursor == "" {
		t.Fatal(first)
	}
	last := decodeTEST022Data[detail](t, f.require(t, f.reviewer, "GET", path+"?historyCursor="+url.QueryEscape(first.HistoryNextCursor), nil, 200))
	if len(last.History) != 3 || last.History[0].Kind != "assignment" || last.HistoryNextCursor != "" {
		t.Fatal(last)
	}
	if _, err := f.db.Exec(f.ctx, `update mods set review_status='approved' where id=$1`, f.modID); err != nil {
		t.Fatal(err)
	}
	second := create()
	decision.ExpectedVersion = 2
	if _, err := f.db.Exec(f.ctx, `update mods set review_status='rejected' where id=$1`, f.modID); err != nil {
		t.Fatal(err)
	}
	if reply := f.require(t, f.reviewer, "POST", second+"/resolve", decision, 409); !bytes.Contains(reply, []byte("MODERATION_TARGET_CHANGED")) {
		t.Fatal(string(reply))
	}
	if _, err := f.db.Exec(f.ctx, `update mods set review_status='approved' where id=$1`, f.modID); err != nil {
		t.Fatal(err)
	}
	f.require(t, f.reviewer, "POST", second+"/resolve", decision, 200)
	var reports int
	if err := f.db.QueryRow(f.ctx, `select count(distinct report_id) from moderation_actions where idempotency_key=$1`, decision.IdempotencyKey).Scan(&reports); err != nil || reports != 2 {
		t.Fatal(reports, err)
	}
}

func TestSkinGCSerializesScannersAndIsolatesFailedHashes(t *testing.T) {
	f := newTEST013Fixture(t)
	ctx := f.ctx
	worker := NewMaintenanceWorker(&Server{db: f.db})
	for i, hash := range []string{strings.Repeat("a", 64), strings.Repeat("b", 64)} {
		endpoint := "https://oss.example.test"
		if i == 0 {
			endpoint = ""
		}
		if _, err := f.db.Exec(ctx, `with file as (insert into oss_files(bucket,endpoint,region,object_key,category,source,original_name,source_original_name,content_type,size_bytes,source_size_bytes,sha256,status,scan_status)
 values('gc',$1,'cn-test',$2,$3,'minecraft_texture_derived','gc.png','gc.png','image/png',128,0,$4,'active','trusted_generated') returning id)
 insert into skin_texture_blobs(hash,oss_file_id,object_key,width,height,size_bytes) select $4,id,$2,64,64,128 from file`, endpoint, "gc/"+hash+".png", ossSharedSkinTextureCategory(), hash); err != nil {
			t.Fatal(err)
		}
	}
	check := func(want, retries int) {
		var deleted, delayed int
		if err := f.db.QueryRow(ctx, `select count(*) filter(where f.status='deleted'),count(*) filter(where b.cleanup_after>now() and cleanup_attempts=1) from skin_texture_blobs b join oss_files f on f.id=b.oss_file_id`).Scan(&deleted, &delayed); err != nil || deleted != want || delayed != retries {
			t.Fatalf("deleted=%d deferred=%d %v", deleted, delayed, err)
		}
	}
	if err := database.WithAdvisoryLock(ctx, f.db, "skin-texture-gc", true, func(*pgxpool.Conn) error { worker.pruneSkinTextureBlobs(ctx); check(0, 0); return nil }); err != nil {
		t.Fatal(err)
	}
	worker.pruneSkinTextureBlobs(ctx)
	worker.pruneSkinTextureBlobs(ctx)
	check(1, 1)
	if _, err := f.db.Exec(ctx, `update oss_files set endpoint='https://oss.example.test' where endpoint=''; update skin_texture_blobs set cleanup_after=now()`); err != nil {
		t.Fatal(err)
	}
	worker.pruneSkinTextureBlobs(ctx)
	check(2, 0)
}

func TestAdminUserSearchPagePlanAndDiagnosticScope(t *testing.T) {
	f := newTEST013Fixture(t)
	grantTEST044Permissions(t, f.ctx, f.db, f.userIDs[f.reviewer], "user.read")
	if _, err := f.db.Exec(f.ctx, `insert into users(username,email,password_hash)
 values('needle','needle@example.invalid','x'),('one_needle','one@example.invalid','x'),('two_needle','two@example.invalid','x');
 insert into users(username,email,password_hash) select 'u'||i,'u'||i||'@invalid.test','x' from generate_series(1,18000) i;
 analyze users`); err != nil {
		t.Fatal(err)
	}
	plan := paginationScalePlan(t, f.ctx, f.db, adminUserPageSQL, "needle", 0, "", 2)
	if !strings.Contains(plan, "users_substring") {
		t.Fatal(plan)
	}
	const path = "/api/v1/admin/users"
	type page struct {
		Items      []domain.User
		NextCursor string
		HasMore    bool
	}
	first := decodeTEST022Data[page](t, f.require(t, f.reviewer, "GET", path+"?q=needle&limit=1", nil, 200))
	if len(first.Items) != 1 || first.Items[0].Username != "needle" || !first.HasMore || strings.Contains(first.Items[0].Email, "@") {
		t.Fatalf("%+v", first)
	}
	suffix := "&cursor=" + url.QueryEscape(first.NextCursor)
	second := decodeTEST022Data[page](t, f.require(t, f.reviewer, "GET", path+"?q=needle"+suffix, nil, 200))
	if len(second.Items) != 2 || second.HasMore || second.Items[0].Username == "needle" {
		t.Fatalf("%+v", second)
	}
	f.require(t, f.reviewer, "GET", path+"?q=other"+suffix, nil, 400)
	endpoint := path + "/" + first.Items[0].PublicID
	details := decodeTEST022Data[map[string]any](t, f.require(t, f.reviewer, "GET", endpoint, nil, 200))
	for _, field := range []string{"country", "registrationIp", "registrationCity", "registrationCountryCode", "lastLogin", "rootPermissions"} {
		if _, ok := details[field]; ok {
			t.Fatal(field)
		}
	}
	request := map[string]string{"purpose": "Support ticket 18"}
	f.require(t, f.reviewer, "POST", endpoint+"/diagnostics", request, 403)
	grantTEST044Permissions(t, f.ctx, f.db, f.userIDs[f.reviewer], "user.read", "user.diagnostics.read")
	f.require(t, f.reviewer, "POST", endpoint+"/diagnostics", map[string]string{}, 400)
	if reply := f.require(t, f.reviewer, "POST", endpoint+"/diagnostics", request, 200); !bytes.Contains(reply, []byte("needle@example.invalid")) {
		t.Fatal(string(reply))
	}
	var logs int
	if err := f.db.QueryRow(f.ctx, `select count(*) from app_logs where action='read_user_diagnostics' and payload->>'purpose'=$1`, request["purpose"]).Scan(&logs); err != nil || logs != 1 {
		t.Fatal(logs, err)
	}
}

func TestConflictingRoleNodesReportPositions(t *testing.T) {
	for _, same := range []bool{false, true} {
		req := roleRequest{PermissionEntries: []domain.RolePermissionEntry{{Code: "user.read", Allow: true}, {Code: " user.read ", Allow: same}}}
		normalizeRoleRequest(&req)
		rec := httptest.NewRecorder()
		if canonicalRoleEntries(rec, &req) != same || same && len(req.PermissionEntries) != 1 || !same && (rec.Code != 400 || !strings.Contains(rec.Body.String(), "firstIndex")) {
			t.Fatal(rec.Body.String())
		}
	}
}

type adminLogFailureWriter struct {
	attempts int
	failure  error
}

func (w *adminLogFailureWriter) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	w.attempts++
	if w.attempts == 1 {
		return pgconn.CommandTag{}, w.failure
	}
	return pgconn.NewCommandTag("INSERT 0 1"), nil
}
func TestAccessLogCloseRetainsOrdinaryWriteFailureAndDrains(t *testing.T) {
	for _, safe := range []bool{true, false} {
		w := &adminLogFailureWriter{failure: context.DeadlineExceeded}
		if safe {
			w.failure = &pgconn.PgError{Code: "40001"}
		}
		ing := newAccessLogIngestor(w, accessLogIngestorOptions{Capacity: 5, BatchSize: 1})
		for range 3 {
			if !ing.Enqueue(accessLogRecord{Payload: []byte("{}")}) {
				t.Fatal("queue rejected")
			}
		}
		deadline := time.Now().Add(2 * time.Second)
		for ing.Metrics().Flushed+ing.Metrics().Failed < 3 && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		err := ing.Close(t.Context())
		m := ing.Metrics()
		if safe && (err != nil || m.Retries != 1 || m.Flushed != 3) || !safe && (err == nil || m.Failed != 1 || m.Flushed != 2 || m.Retries != 0 || m.LastFailure == nil || m.LastFailure.Class != "timeout") {
			t.Fatalf("safe=%t metrics=%+v err=%v", safe, m, err)
		}
	}
}

func TestActivityCleanupPartialCommitAndActionSchedule(t *testing.T) {
	f := newTEST013Fixture(t)
	ctx := f.ctx
	for _, actor := range []string{f.editor, f.reviewer} {
		grantTEST044Permissions(t, ctx, f.db, f.userIDs[actor], "log.read", "log.write")
	}
	const path = "/api/v1/admin/activity-logs/"
	policy := activityRetentionPolicy{Enabled: true, AllowDelete: true, RetentionDays: 1, BatchSize: 100}
	cfg := defaultActivityRetentionConfig()
	cfg.Enabled = true
	cfg.Actions = map[string]activityRetentionPolicy{"edit": policy, "view": policy}
	body := struct {
		activityRetentionConfig
		Expected int64 `json:"expectedVersion"`
	}{cfg, 0}
	f.require(t, f.reviewer, "PUT", path+"retention", body, 200)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := f.db.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	count := func(want int, sql string, args ...any) {
		t.Helper()
		var n int
		if err := f.db.QueryRow(ctx, sql, args...).Scan(&n); err != nil || n != want {
			t.Fatalf("%s count=%d want=%d err=%v", sql, n, want, err)
		}
	}
	count(1, `select count(*) from app_logs where action='update_activity_retention' and actor_id=$1
      and payload#>>'{before,version}'='0' and payload#>>'{after,version}'='1' and payload->>'requestId'<>''`, f.userIDs[f.reviewer])
	exec(`insert into user_activity_events(user_id,action_id,object_type_id,occurred_at)
       select $1,$2,7,now()-interval '3 days' from generate_series(1,201)`, f.userIDs[f.editor], activityActionIDs["view"])
	filter := activityCleanupFilterRequest{Actions: []string{"view"}, To: time.Now().UTC().Format(time.RFC3339Nano)}
	preview := func() activityCleanupExecuteRequest {
		p := decodeTEST022Data[struct{ PreviewID, ConfirmationToken, ConfirmationText string }](t, f.require(t, f.reviewer, "POST", path+"cleanup/preview", filter, 200))
		return activityCleanupExecuteRequest{p.PreviewID, p.ConfirmationToken, p.ConfirmationText}
	}
	expired := preview()
	exec(`update activity_cleanup_runs set expires_at=now()-interval '1 second' where public_id=$1`, expired.PreviewID)
	request := preview()
	if err := database.WithAdvisoryLock(ctx, f.db, activityRetentionLock, true, func(*pgxpool.Conn) error {
		reply := f.require(t, f.reviewer, "POST", path+"cleanup/execute", request, 409)
		if !bytes.Contains(reply, []byte("ACTIVITY_CLEANUP_BUSY")) {
			t.Fatal(string(reply))
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// A missing first slice must not prevent deletion of the second.
	exec(`delete from user_activity_events where id in (select id from user_activity_events where action_id=$1 order by id limit 100)`, activityActionIDs["view"])
	exec(`alter table activity_cleanup_runs add constraint fail_last_batch check (member_offset<=200)`)
	reply := f.require(t, f.reviewer, "POST", path+"cleanup/execute", request, 500)
	type progress struct {
		PreviewID, Status          string
		MatchedCount, DeletedCount int
	}
	var failure struct {
		Code    string
		Details progress
	}
	want := progress{request.PreviewID, "failed", 201, 100}
	if err := json.Unmarshal(reply, &failure); err != nil || failure.Code != "ACTIVITY_CLEANUP_FAILED" || failure.Details != want {
		t.Fatal(string(reply), err)
	}
	endpoint := path + "cleanup/" + request.PreviewID
	if got := decodeTEST022Data[progress](t, f.require(t, f.reviewer, "GET", endpoint, nil, 200)); got != want {
		t.Fatal(got)
	}
	f.require(t, f.editor, "GET", endpoint, nil, 404)
	exec(`alter table activity_cleanup_runs drop constraint fail_last_batch`)
	repairActivityCleanupRuns(ctx, f.db)
	count(2, `select count(*) from activity_cleanup_runs where source='manual' and status='failed' and not filters?'eventIds' and confirmation_hash=''`)
	count(1, `select count(*) from user_activity_events where action_id=$1`, activityActionIDs["view"])
	exec(`insert into activity_cleanup_runs(source,status,filters,policy_version,action_id) values('automatic','completed','{}',1,$1)`, activityActionIDs["edit"])
	worker := NewActivityRetentionWorker(f.db)
	worker.prune(ctx)
	worker.prune(ctx)
	count(2, `select count(*) from activity_cleanup_runs where source='automatic' and status='completed' and policy_version=1`)
	count(0, `select count(*) from user_activity_events where action_id=$1`, activityActionIDs["view"])
}

func TestActivityHealthAndIdentityPatches(t *testing.T) {
	now := time.Now()
	old := now.Add(-6 * time.Minute)
	snap := activity.Snapshot{OldestDurableAt: &old, LastError: "unavailable"}
	if status, degraded, backlog := activityIngestionHealth(snap, now); status != "degraded" || !degraded || !backlog {
		t.Fatal(status, degraded, backlog)
	}
	snap.LastError = ""
	if status, degraded, backlog := activityIngestionHealth(snap, now); status != "backlogged" || degraded || !backlog {
		t.Fatal(status, degraded, backlog)
	}
	a := &requestActivity{}
	r := httptest.NewRequestWithContext(context.WithValue(t.Context(), requestActivityContextKey, a), "PATCH", "/test", nil)
	annotateActivityIDDelta(r, 1, 2, "mod", 10, 3, 4)
	if a.objectInternalID != 10 || a.objectEntityType != "mod" || a.markdownAddedBytes != 3 || a.markdownDeletedBytes != 4 {
		t.Fatal("missing internal annotation")
	}
	annotateActivityDelta(r, 2, 1, "newobject", 4, 3)
	if a.objectPublicID != "newobject" || a.objectInternalID != 0 || a.objectEntityType != "" || a.markdownAddedBytes != 4 || a.markdownDeletedBytes != 3 {
		t.Fatal("mixed object identifiers")
	}
}

func TestInstanceHeartbeatAndSharedDashboardSnapshot(t *testing.T) {
	f := newTEST013Fixture(t)
	ctx := f.ctx
	s := &Server{db: f.db, natsInstance: "wave-instance", natsApplied: "r1"}
	exec := func(stmt string) {
		t.Helper()
		if _, err := f.db.Exec(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	exec(`insert into nats_instances(instance_id,role,desired_revision,applied_revision,state,failure_code,generation,connected,heartbeat_at)
        values('retired','api','r0','r0','applied','',1,true,now()-interval '2 days')`)
	if err := s.recordNATS(ctx, "r1", ""); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := f.db.QueryRow(ctx, `select count(*) from nats_instances where instance_id in ('retired','wave-instance')`).Scan(&n); err != nil || n != 2 {
		t.Fatal(n, err)
	}
	view := natsConfigResponse{Revision: "r1"}
	s.populateFleet(ctx, &view, nil)
	if view.FleetStatus != "available" || view.Fleet.Applied != 1 {
		t.Fatal(view)
	}
	before := natsHeartbeatFailures.Load()
	exec(`alter table nats_instances add constraint heartbeat_down check(false) not valid`)
	err := s.recordNATS(ctx, "r1", "")
	s.populateFleet(ctx, &view, err)
	if err == nil || view.FleetStatus != "degraded" || view.FleetErrorCode != "NATS_HEARTBEAT_FAILED" || natsHeartbeatFailures.Load() <= before {
		t.Fatal(view, err)
	}
	exec(`alter table nats_instances drop constraint heartbeat_down`)
	NewMaintenanceWorker(s).prune(ctx)
	if err := f.db.QueryRow(ctx, `select count(*) from nats_instances where instance_id='retired'`).Scan(&n); err != nil || n != 0 {
		t.Fatal(n, err)
	}
	sample := func() time.Time {
		t.Helper()
		var at time.Time
		if err := f.db.QueryRow(ctx, `select sampled_at from dashboard_oss_snapshot()`).Scan(&at); err != nil {
			t.Fatal(err)
		}
		return at
	}
	first := sample()
	if !first.Equal(sample()) {
		t.Fatal("snapshot was recomputed within its lifetime")
	}
	exec(`update dashboard_oss_totals set sampled_at=sampled_at-interval '2 minutes'`)
	if !sample().After(first) {
		t.Fatal("stale snapshot not refreshed")
	}
}
