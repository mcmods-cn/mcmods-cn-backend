package httpapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestAccountDraftWindowGenerationAndByteBudget(t *testing.T) {
	f := newTEST013Fixture(t)
	uid := f.userIDs[f.editor]
	grantTEST044Permissions(t, f.ctx, f.db, uid, "user.draft.retention_seconds.3600")
	version := f.version(t, f.editor, "test013-mod", "generation-test")
	const route = "/api/v1/users/me/drafts"
	save := func(gen, base, seq int64, text string) map[string]any {
		return map[string]any{"draftKey": "mod:new", "projectKey": "mod:mine", "editUrl": "/mods/new", "kind": "mod", "title": "Window", "payload": map[string]string{"value": text}, "generation": gen, "baseRevision": base, "clientSequence": seq}
	}
	first := decodeTEST022Data[userDraftSummary](t, f.require(t, f.editor, "POST", route, save(1, 0, 1, "initial"), 200))
	if first.Generation != 1 || first.Revision != 1 || first.ClientSequence != 1 {
		t.Fatal("missing version", first)
	}
	a := auditCompletionAsyncJSON(f, f.editor, "POST", route, save(1, 1, 2, "left"))
	b := auditCompletionAsyncJSON(f, f.editor, "POST", route, save(1, 1, 3, "right"))
	x, y := <-a, <-b
	if x.status == 409 {
		x, y = y, x
	}
	if x.status != 200 || y.status != 409 || !bytes.Contains(y.raw, []byte("recoveryPayload")) {
		t.Fatalf("write conflict: %+v %+v", x, y)
	}
	f.require(t, f.editor, "POST", route, save(1, 2, 1, "stale sequence"), 409)
	complete := save(1, 2, 4, "最终稿")
	complete["projectTitle"], complete["targetUrl"], complete["changeRequestId"] = "Project", "/mods/mine", version.ChangeRequestID
	for range 2 {
		f.require(t, f.editor, "POST", route+"/complete", complete, 200)
	}
	raw := f.require(t, f.editor, "POST", route, save(1, 2, 5, "late"), 409)
	if !bytes.Contains(raw, []byte(`"generation":2`)) {
		t.Fatal("old generation not closed")
	}
	var completed, active int
	var correct bool
	if err := f.db.QueryRow(f.ctx, `select count(*) filter(where submitted_at is not null),count(*) filter(where submitted_at is null),bool_and(payload_bytes=octet_length(payload::text) and payload->>'value'='最终稿' and revision=3) from user_drafts where user_id=$1`, uid).Scan(&completed, &active, &correct); err != nil || completed != 1 || active != 0 || !correct {
		t.Fatalf("completion %d %d %v %v", completed, active, correct, err)
	}
	next := decodeTEST022Data[userDraftSummary](t, f.require(t, f.editor, "POST", route, save(2, 0, 1, "new"), 200))
	if next.ID == first.ID || next.Generation != 2 {
		t.Fatal("new draft overwrote history")
	}
	f.require(t, f.editor, "DELETE", route+"/"+next.ID, nil, 200)
	f.require(t, f.editor, "POST", route, save(2, 1, 2, "late"), 409)
}

func TestAccountPermissionSnapshotAndProfilePreference(t *testing.T) {
	f := newTEST013Fixture(t)
	s := f.origin.Config.Handler.(*Server)
	uid := f.userIDs[f.denied]
	const setting = "/api/v1/users/me/profile-settings"
	var public string
	if err := f.db.QueryRow(f.ctx, "select public_id from users where id=$1", uid).Scan(&public); err != nil {
		t.Fatal(err)
	}
	run := func(q string, args ...any) {
		t.Helper()
		if _, err := f.db.Exec(f.ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	run(`insert into permissions(code,module,name) values('user.message.receive','user','Receive'),('snapshot.flag','test','Snapshot') on conflict do nothing;
 insert into roles(code,name,weight) values('snapshot_test','Snapshot',200);
 insert into role_permissions(role_id,permission_id,allow) select r.id,p.id,false from roles r,permissions p where r.code='snapshot_test' and p.code in ('user.message.receive','snapshot.flag')`)
	run(`insert into user_role_bindings(user_id,role_id,source,source_key) select $1,id,'manual','' from roles where code='snapshot_test'`, uid)
	v, e := readPermissionVersions(f.ctx, f.db, uid)
	if e != nil {
		t.Fatal(e)
	}
	f.require(t, f.denied, "PUT", setting, map[string]bool{"messageReceive": true}, 403)
	f.require(t, f.denied, "PUT", setting, map[string]bool{"messageReceive": false}, 200)
	var revision, again int64
	current := func(dst *int64) {
		t.Helper()
		if e := f.db.QueryRow(f.ctx, `select profile_revision_id from users where id=$1`, uid).Scan(dst); e != nil {
			t.Fatal(e)
		}
	}
	current(&revision)
	f.require(t, f.denied, "PUT", setting, map[string]bool{"messageReceive": false}, 200)
	current(&again)
	if again != revision {
		t.Fatal("no-op profile revision")
	}
	run(`update role_permissions set allow=true where role_id=(select id from roles where code='snapshot_test')`)
	if _, e = s.permissionSnapshot(f.ctx, uid, v); !errors.Is(e, errPermissionSnapshot) {
		t.Fatalf("accepted stale generation %v", e)
	}
	raw := f.require(t, f.denied, "GET", setting, nil, 200)
	if !bytes.Contains(raw, []byte(`"messageReceive":false`)) {
		t.Fatal("opt-out overridden")
	}
	f.require(t, f.denied, "PUT", setting, map[string]bool{"messageReceive": true}, 200)
	var rogue int
	if e := f.db.QueryRow(f.ctx, `select count(*) from user_permissions where user_id=$1 and source='user_preference'`, uid).Scan(&rogue); e != nil || rogue != 0 {
		t.Fatal("preference granted permission", rogue, e)
	}
	// Both rule values toggle together. A split read would observe an impossible combination.
	done := make(chan error, 1)
	go func() {
		for range 24 {
			if _, e := f.db.Exec(f.ctx, `update role_permissions set allow=not allow where role_id=(select id from roles where code='snapshot_test')`); e != nil {
				done <- e
				return
			}
		}
		done <- nil
	}()
	for range 20 {
		resolved, err := s.resolveUsersRootPermissions(f.ctx, []int64{uid, f.userIDs[f.editor]})
		if err != nil {
			t.Fatal(err)
		}
		p := resolved[uid].Permissions
		if permissionRulesAllow(p, "user.message.receive") != permissionRulesAllow(p, "snapshot.flag") {
			t.Fatal("mixed permission generations")
		}
	}
	if e := <-done; e != nil {
		t.Fatal(e)
	}
	var same bool
	started := time.Now()
	if e := f.db.QueryRow(f.ctx, `with small as (`+smallProjectAccessSQL+`),all_access as (select distinct user_id,access_level,project_public_id from effective_project_access where user_id=any($1)) select not exists((table small except table all_access) union all (table all_access except table small))`, []int64{uid, f.userIDs[f.editor]}).Scan(&same); e != nil || !same {
		t.Fatal("small project access mismatch", e)
	}
	t.Logf("project access symmetric difference empty in %s", time.Since(started))
	for _, p := range []string{"/showcase", "/contributions"} {
		f.require(t, "", "GET", "/api/v1/users/"+public+p, nil, 200)
	}
	run("update users set status='deleted' where id=$1", uid)
	for _, p := range []string{"/showcase", "/contributions", "/statistics"} {
		f.require(t, "", "GET", "/api/v1/users/"+public+p, nil, 404)
	}
}

func TestAccountFilePagesAndPublicReactions(t *testing.T) {
	f := newTEST013Fixture(t)
	s := f.origin.Config.Handler.(*Server)
	uid, other := f.userIDs[f.editor], f.userIDs[f.otherEditor]
	if _, e := f.db.Exec(f.ctx, `insert into oss_files(bucket,endpoint,region,object_key,category,source,original_name,content_type,size_bytes,sha256,uploader_id,status,scan_status,created_at)
 select 'old','https://old.invalid','old','test/user/'||$1::bigint::text||'/'||n,'avatar','user','cursor-'||n||'.jpg','image/jpeg',100,repeat('a',64),$1,'active','clean',now() from generate_series(1,503) n`, uid); e != nil {
		t.Fatal(e)
	}
	type page struct {
		Items []struct {
			ObjectKey   string
			CanDownload bool
		}
		HasMore    bool
		NextCursor string
	}
	const base = "/api/v1/users/me/files?category=avatar&name=cursor-&limit=500"
	first := decodeTEST022Data[page](t, f.require(t, f.editor, "GET", base, nil, 200))
	if !first.HasMore || len(first.Items) != 500 || first.NextCursor == "" {
		t.Fatalf("first page: %d %v", len(first.Items), first.HasMore)
	}
	tail := decodeTEST022Data[page](t, f.require(t, f.editor, "GET", base+"&cursor="+first.NextCursor, nil, 200))
	if tail.HasMore || len(tail.Items) != 3 || tail.NextCursor != "" {
		t.Fatal("tail", len(tail.Items))
	}
	keys := map[string]bool{}
	for _, v := range append(first.Items, tail.Items...) {
		if v.ObjectKey == "" || keys[v.ObjectKey] || v.CanDownload {
			t.Fatalf("invalid file page or location: %+v", v)
		}
		keys[v.ObjectKey] = true
	}
	f.require(t, f.otherEditor, "GET", base+"&cursor="+first.NextCursor, nil, 400)
	f.require(t, f.editor, "GET", strings.Replace(base, "avatar", "image", 1)+"&cursor="+first.NextCursor, nil, 400)
	if _, e := f.db.Exec(f.ctx, `with c as (insert into comments(target_type,target_id,author_id,body,status) values ('mod',$1,$2,'one','published'),('mod',$1,$2,'two','hidden') returning id)
 insert into comment_reactions(comment_id,user_id,reaction) select c.id,$3,reaction from c cross join unnest(array['thumbs_up','thumbs_down','heart','eyes']) reaction`, f.modID, uid, other); e != nil {
		t.Fatal(e)
	}
	for _, id := range []int64{uid, other} {
		var result userStatisticsResponse
		if e := s.loadUserPublicStatistics(httptest.NewRequest("GET", "/", nil).WithContext(f.ctx), id, false, &result); e != nil {
			t.Fatal(e)
		}
		stats := result.Community
		if id == uid && stats.LikesReceived != 2 || id == other && stats.LikesGiven != 2 {
			t.Fatal("reaction totals", stats)
		}
	}
}

func TestAccountRoleTrackReplayAndExpiry(t *testing.T) {
	f := newTEST013Fixture(t)
	grantTEST044Permissions(t, f.ctx, f.db, f.userIDs[f.reviewer], "permission.write")
	var public string
	if e := f.db.QueryRow(f.ctx, `select public_id from users where id=$1`, f.userIDs[f.editor]).Scan(&public); e != nil {
		t.Fatal(e)
	}
	if _, e := f.db.Exec(f.ctx, `insert into roles(code,name) values('wave_low','Low'),('wave_mid','Middle'),('wave_high','High');
 insert into permission_role_tracks(code,name) values('wave_track','Track');
 insert into permission_role_track_roles(track_code,role_id,position) select 'wave_track',id,case code when 'wave_low' then 0 when 'wave_mid' then 1 else 2 end from roles where code in ('wave_low','wave_mid','wave_high')`); e != nil {
		t.Fatal(e)
	}
	if _, e := f.db.Exec(f.ctx, `insert into user_role_bindings(user_id,role_id,source,source_key,expires_at) select $1,id,'manual','',now()-interval '1 hour' from roles where code='wave_low'`, f.userIDs[f.editor]); e != nil {
		t.Fatal(e)
	}
	route := "/api/v1/admin/users/" + public + "/role-tracks/wave_track/"
	invoke := func(direction, key string, status int) []byte {
		return f.require(t, f.reviewer, http.MethodPost, route+direction, map[string]string{"operationId": key}, status)
	}
	if !bytes.Contains(invoke("upgrade", "expired-operation", 200), []byte(`"changed":false`)) {
		t.Fatal("expired member advanced")
	}
	if _, e := f.db.Exec(f.ctx, `update user_role_bindings set expires_at=null where user_id=$1 and role_id=(select id from roles where code='wave_low')`, f.userIDs[f.editor]); e != nil {
		t.Fatal(e)
	}
	first := invoke("upgrade", "first-operation-key", 200)
	replay := invoke("upgrade", "first-operation-key", 200)
	if !bytes.Equal(first, replay) || !bytes.Contains(first, []byte("wave_mid")) {
		t.Fatalf("replay: %s %s", first, replay)
	}
	invoke("downgrade", "first-operation-key", 409)
	if !bytes.Contains(invoke("upgrade", "second-operation-key", 200), []byte("wave_high")) {
		t.Fatal("second step")
	}
	var n int
	if e := f.db.QueryRow(f.ctx, `select count(*) from permission_audit_logs where action='upgrade_role_track'`).Scan(&n); e != nil || n != 2 {
		t.Fatal("duplicated audit", n, e)
	}
	var role struct{ Version int64 }
	if e := f.db.QueryRow(f.ctx, "select edit_revision from roles where code='wave_low'").Scan(&role.Version); e != nil {
		t.Fatal(e)
	}
	url := "/api/v1/admin/roles/wave_low"
	req := map[string]any{"name": "Revised", "version": role.Version, "parents": []string{}, "permissionEntries": []map[string]any{{"code": "snapshot.edited", "allow": true}}}
	raw := f.require(t, f.reviewer, "PUT", url, req, 200)
	if !json.Valid(raw) {
		t.Fatal("role receipt")
	}
	f.require(t, f.reviewer, "PUT", url, req, 409)
	req["version"] = decodeTEST022Data[struct{ Version int64 }](t, raw).Version
	req["permissionEntries"] = []string{}
	f.require(t, f.reviewer, "PUT", url, req, 400)
	req["confirmClear"] = true
	f.require(t, f.reviewer, "PUT", url, req, 200)
}
