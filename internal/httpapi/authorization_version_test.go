package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"mcmods-cn-backend/internal/domain"
)

func TestLoginResultIncludesAllAuthorizationVersions(t *testing.T) {
	user := authenticatedResponse(domain.User{}, permissionVersions{User: 7, RBAC: 11, ProjectACL: 19}, nil, nil)
	w := httptest.NewRecorder()
	(&Server{}).writeLoginResult(w, httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", nil), http.StatusOK, issuedAuthSession{marker: "session"}, user)
	var result struct {
		Data struct {
			SessionMarker string                     `json:"sessionMarker"`
			User          map[string]json.RawMessage `json:"user"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || result.Data.SessionMarker != "session" {
		t.Fatalf("invalid session response %s: %v", w.Body, err)
	}
	for _, field := range []struct{ key, header, value string }{
		{"permissionVersion", "X-MCMods-Permission-Version", "7"},
		{"rbacVersion", "X-MCMods-RBAC-Version", "11"},
		{"projectAclVersion", "X-MCMods-Project-ACL-Version", "19"},
	} {
		if string(result.Data.User[field.key]) != field.value || w.Header().Get(field.header) != field.value {
			t.Errorf("%s JSON=%s, header=%q, want %s", field.key, result.Data.User[field.key], w.Header().Get(field.header), field.value)
		}
	}
}

func TestTeamMembershipRefreshesSessionAndOrdinaryResponseVersions(t *testing.T) {
	f := newTEST013Fixture(t)
	user := f.userIDs[f.denied]
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := f.db.Exec(f.ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	var team, author int64
	for kind, dest := range map[string]*int64{"team": &team, "author": &author} {
		if err := f.db.QueryRow(f.ctx, `insert into creators(kind,name,normalized_name,review_status)
            values($1,$2,$2,'approved') returning id`, kind, randomCatalogPublicID()).Scan(dest); err != nil {
			t.Fatal(err)
		}
	}
	exec(`insert into creator_claims(creator_id,user_id,status) values($1,$2,'approved')`, author, user)
	exec(`insert into content_creator_bindings(subject_type,subject_id,creator_id,role_id,status,permission_granting)
        select 'mod',$1,$2,id,'approved',true from creator_role_definitions where code='developer'`, f.modID, team)
	get := func(path string, authenticated bool) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, path, nil).WithContext(f.ctx)
		if authenticated {
			r.AddCookie(&http.Cookie{Name: authSessionCookieName, Value: f.denied})
		}
		w := httptest.NewRecorder()
		f.origin.Config.Handler.ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("GET %s: %d %s", path, w.Code, w.Body)
		}
		return w
	}
	session := func() authenticatedUserResponse {
		t.Helper()
		w := get("/api/v1/auth/me", true)
		var result struct {
			Data authenticatedUserResponse `json:"data"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		if result.Data.ProjectACLVersion <= 0 || w.Header().Get(projectACLVersionHeader) != strconv.FormatInt(result.Data.ProjectACLVersion, 10) {
			t.Fatalf("inconsistent session ACL version %d / %q", result.Data.ProjectACLVersion, w.Header().Get(projectACLVersionHeader))
		}
		return result.Data
	}
	before := session()
	perm := "project.edit." + f.modCode
	if permissionRulesAllow(before.PermissionRules, perm) {
		t.Fatal("edit permission before team membership")
	}
	exec(`insert into creator_team_members(team_id,member_creator_id,role_id,status)
        select $1,$2,id,'approved' from creator_role_definitions where code='developer'`, team, author)
	const ordinary = "/api/v1/servers/settings"
	h := get(ordinary, true).Header()
	after := session()
	if after.PermissionVersion != before.PermissionVersion || after.RBACVersion != before.RBACVersion ||
		after.ProjectACLVersion <= before.ProjectACLVersion || !permissionRulesAllow(after.PermissionRules, perm) {
		t.Fatalf("team membership versions %d/%d/%d -> %d/%d/%d, edit=%t", before.PermissionVersion, before.RBACVersion, before.ProjectACLVersion,
			after.PermissionVersion, after.RBACVersion, after.ProjectACLVersion, permissionRulesAllow(after.PermissionRules, perm))
	}
	for key, version := range map[string]int64{permissionVersionHeader: after.PermissionVersion, rbacVersionHeader: after.RBACVersion, projectACLVersionHeader: after.ProjectACLVersion} {
		if h.Get(key) != strconv.FormatInt(version, 10) {
			t.Errorf("%s=%q, want %d", key, h.Get(key), version)
		}
	}
	if version := get(ordinary, false).Header().Get(projectACLVersionHeader); version != "" {
		t.Errorf("guest ACL version %q", version)
	}
}
