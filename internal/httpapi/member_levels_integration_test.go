package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"mcmods-cn-backend/internal/activity"
	"mcmods-cn-backend/internal/config"
	"mcmods-cn-backend/internal/progression"
	"mcmods-cn-backend/internal/security"
)

// Use a clone of Initialize's full seed, not a schema-only HTTP fixture.
func newMemberServer(t *testing.T, db *pgxpool.Pool, protect bool) *Server {
	t.Helper()
	cfg := config.Load()
	cfg.AntiAbuse.Enabled = protect
	cfg.Redis.Namespace += "-member-" + randomCatalogPublicID()
	s := NewServer(t.Context(), cfg, db, nil, nil, nil, nil)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := s.Shutdown(ctx); err != nil {
			t.Error(err)
		}
		s.cache.Close()
	})
	return s
}

func memberRequest(t *testing.T, s *Server, token, method, path string, body any, want int) *httptest.ResponseRecorder {
	t.Helper()
	b, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequestWithContext(t.Context(), method, path, bytes.NewReader(b))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("User-Agent", "Mozilla/5.0")
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != want {
		t.Fatalf("%s %s returned %d, want %d: %.450s", method, path, w.Code, want, w.Body.String())
	}
	return w
}

func checkMemberBindings(t *testing.T, db *pgxpool.Pool, uid, xp int64, level int) {
	t.Helper()
	var actual bool
	err := db.QueryRow(t.Context(), `select e.level=$2 and e.experience=$3
  and (select count(*) from user_role_bindings where user_id=e.user_id)=2
  and exists(select from user_role_bindings b join roles r on r.id=b.role_id where b.user_id=e.user_id
   and b.source='account_status' and b.source_key='registered' and r.code='registered' and b.expires_at is null)
  and exists(select from user_role_bindings b join roles r on r.id=b.role_id where b.user_id=e.user_id
   and b.source='level_track' and b.source_key='member_levels' and r.code=$4 and b.expires_at is null)
 from user_experience e where e.user_id=$1`, uid, level, xp, fmt.Sprintf("level_%d", level)).Scan(&actual)
	if err != nil || !actual {
		t.Fatalf("wrong bindings at Lv.%d and %d XP for %d: %v", level, xp, uid, err)
	}
}

func memberQuotasForTest(t *testing.T, rules []security.PermissionRule) [8]int64 {
	t.Helper()
	actor := security.Claims{PermissionRules: rules}
	r := httptest.NewRequest(http.MethodPost, "/", nil)
	limits, err := ossUserQuotaLimitsForRequest(r.WithContext(context.WithValue(t.Context(), claimsContextKey, actor)))
	if err != nil || limits.validateSingle(limits.single) != nil || limits.validateSingle(limits.single+1) == nil {
		t.Fatalf("upload limits %+v: %v", limits, err)
	}
	return [8]int64{limits.single >> 20, limits.daily >> 20, limits.total >> 20,
		int64(claimsNumericPermissionValue(actor, "user.ai.daily_token_limit")), int64(draftRetentionSeconds(actor)),
		int64(skinAssetLimit(rules)), int64(playerProfileLimit(rules)), int64(antiAbuseRateLimitPercent(actor, "review.submit"))}
}

func checkMemberRules(t *testing.T, rules []security.PermissionRule, level int) {
	t.Helper()
	for _, kind := range []string{"mod", "modpack", "plugin", "map", "resource_pack", "shader_pack", "datapack", "addon"} {
		if !permissionRulesAllow(rules, projectCreatePermission(kind)) {
			t.Errorf("Lv.%d cannot submit %s", level, kind)
		}
	}
	for permission, minimum := range map[string]int{"notification.translate": 2, "creator.create": 3, "economy.transfer": 5, "server.create": 6,
		"shop.profile_background.purchase": 8, "shop.profile_background.use": 8, "user.avatar.animated": 12, "community.news.create": 16} {
		if permissionRulesAllow(rules, permission) != (level >= minimum) {
			t.Errorf("Lv.%d wrong milestone %s", level, permission)
		}
	}
	for _, node := range []string{"*", "admin.*", "admin.access", "admin.config.write", "permission.read", "permission.write", "user.read", "user.write", "user.diagnostics.read",
		"level.write", "task.write", "economy.write", "economy.balance.write", "shop.write", "account.banned", "report.review", "ban.create",
		"project.edit", "project.edit.other", "project.review", "project.no-review", "content.review", "content.no-review", "content.write", "community.edit", "community.no-review",
		"creator.edit", "creator.role.write", "server.create.no-review", "server.review", "comment.pin", "comment.moderate", "skin.admin", "sticker.manage",
		"reference.unresolved.read", "project.auto_update.view_logs", "project.auto_update.configure", "project.external_source.bind", "project.auto_update.redistribution_override"} {
		if permissionRulesAllow(rules, node) {
			t.Fatalf("Lv.%d unexpectedly grants %s", level, node)
		}
	}
}

func checkMemberAdminIsolation(t *testing.T, s *Server, token string) {
	t.Helper()
	memberRequest(t, s, token, "GET", "/api/v1/shop/items", nil, 200)
	for _, path := range []string{
		"shop/items", "dashboard", "users", "permissions", "role-tracks", "levels/config",
		"reports", "mod-content-reviews", "comments/pending", "server-reviews", "config/reviews",
	} {
		memberRequest(t, s, token, "GET", "/api/v1/admin/"+path, nil, 403)
	}
	memberRequest(t, s, token, "PUT", "/api/v1/admin/levels/config", levelConfigPayload{}, 403)
}

func TestMemberRegistrationReviewAndComparisonIntegration(t *testing.T) {
	ctx := t.Context()
	db := newTEST018IsolatedDatabase(t, ctx)
	s := newMemberServer(t, db, true)
	const bootstrap = "/api/v1/auth/me?optional=1"
	memberRequest(t, s, "", "GET", "/api/v1/auth/me", nil, 401)
	guest := memberRequest(t, s, "", "GET", bootstrap, nil, 204)
	if guest.Body.Len() != 0 || guest.Header().Get("Cache-Control") != "private, no-store" {
		t.Fatal("guest bootstrap must be empty and uncacheable")
	}
	memberRequest(t, s, "invalid-token", "GET", bootstrap, nil, 401)
	const email = "oak@example.invalid"
	const code = "127493"
	hash, err := security.HashCode(code)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(ctx, `insert into email_verification_codes(email,purpose,code_hash,expires_at) values($1,'register',$2,now()+interval '10 minutes')`, email, hash); err != nil {
		t.Fatal(err)
	}
	res := memberRequest(t, s, "", "POST", "/api/v1/auth/register", map[string]string{"email": email, "code": code, "username": "oakmember", "password": "test-member-password"}, 201)
	user := decodeTEST022Data[struct{ User authenticatedUserResponse }](t, res.Body.Bytes()).User
	if !slices.Equal(user.RoleCodes, []string{"level_1", "registered"}) {
		t.Fatalf("registration roles %v", user.RoleCodes)
	}
	checkMemberRules(t, user.PermissionRules, 1)
	if got := memberQuotasForTest(t, user.PermissionRules); got != [8]int64{16, 64, 256, 20000, 2592000, 50, 2, 100} {
		t.Fatal(got)
	}
	var uid int64
	if err = db.QueryRow(ctx, "select id from users where email=$1 and permission_version=$2", email, user.PermissionVersion).Scan(&uid); err != nil {
		t.Fatal(err)
	}
	checkMemberBindings(t, db, uid, 0, 1)
	var token string
	for _, cookie := range res.Result().Cookies() {
		if cookie.Name == authSessionCookieName {
			token = cookie.Value
		}
	}
	if token == "" {
		t.Fatal("missing registration session")
	}
	submit := func(server *Server, path string, body any) {
		t.Helper()
		w := memberRequest(t, server, token, "POST", path, body, 201)
		item := decodeTEST022Data[struct {
			ReviewStatus, ChangeRequestID string
			CanEdit                       bool
		}](t, w.Body.Bytes())
		var pending bool
		if err := db.QueryRow(ctx, `select exists(select from change_requests c join content_revisions r on r.id=c.proposed_revision_id
   where c.public_id=$1 and c.status='pending' and r.created_by=$2)`, item.ChangeRequestID, uid).Scan(&pending); err != nil || !pending || item.ReviewStatus != "pending" || item.CanEdit {
			t.Fatalf("%s: %#v pending=%t err=%v", path, item, pending, err)
		}
	}
	submit(s, "/api/v1/mods", createModRequest{SiteID: "firstoak", PrimaryName: "Oak Workshop", Environment: "bothRequired", PrimaryCategory: "technology", OfficialStatus: "active", SourceStatus: "open", License: "MIT", SubmissionMethod: "manual"})
	var unpublished bool
	if err = db.QueryRow(ctx, `select review_status='pending' and published_at is null and published_revision_id is null from mods
 where slug='firstoak' and submitted_by=$1`, uid).Scan(&unpublished); err != nil || !unpublished {
		t.Fatalf("mod published or missing: %v", err)
	}
	// Exercise the rest of the creation matrix without spending eight new-account
	// review submissions in one rate-limit window. The Mod above uses full protection.
	bulk := newMemberServer(t, db, false)
	me := decodeTEST022Data[authenticatedUserResponse](t, memberRequest(t, bulk, token, "GET", bootstrap, nil, 200).Body.Bytes())
	if me.PublicID != user.PublicID || !slices.Equal(me.RoleCodes, user.RoleCodes) {
		t.Fatal("session check did not return the registered member")
	}
	checkMemberAdminIsolation(t, bulk, token)
	submit(bulk, "/api/v1/modpacks", bug029ValidModpackRequest())
	for _, kind := range simpleProjectTypeValues() {
		submit(bulk, "/api/v1/content-projects/"+kind, projectCreationTestSnapshot(kind, "oak"+stringsForSiteID(kind), "manual"))
	}
	checkMemberBindings(t, db, uid, 0, 1)
	const options = "/api/v1/permissions/compare/options"
	memberRequest(t, s, "", "GET", options, nil, 401)
	items := decodeTEST022Data[[]permissionComparisonOption](t, memberRequest(t, s, token, "GET", options, nil, 200).Body.Bytes())
	levels := map[int]int64{}
	for _, option := range items {
		if option.Level == nil {
			continue
		}
		if option.ExperienceThreshold == nil || option.Code != fmt.Sprintf("level_%d", *option.Level) || len(option.Translations) != 8 {
			t.Fatal(option)
		}
		levels[*option.Level] = *option.ExperienceThreshold
	}
	if len(levels) != 30 || levels[1] != 0 || levels[30] != 8500 {
		t.Fatal(levels)
	}
	// Re-declaring the roadmap must not synthesize missing runtime nodes
	// or invalidate the user's warm RBAC generation.
	var grants []string
	err = db.QueryRow(ctx, `select array(select distinct p.code from permissions p
		join role_permissions b on b.permission_id=p.id join roles r on r.id=b.role_id
		left join permission_role_track_roles m on m.role_id=r.id
		where m.track_code='member_levels' or r.code='registered')`).Scan(&grants)
	if err != nil || len(grants) == 0 || !roleTrackCodePattern.MatchString("member_levels") {
		t.Fatalf("read member grants: %v", err)
	}
	for _, code := range grants {
		if !permissionCodePattern.MatchString(code) {
			t.Fatalf("invalid permission %q", code)
		}
	}
	if err = ensurePermissionNodes(ctx, db, assignedPermissionDescription, grants); err != nil {
		t.Fatal(err)
	}
	var rbac int64
	if err = db.QueryRow(ctx, "select version from runtime_versions where name='rbac'").Scan(&rbac); err != nil || rbac != user.RBACVersion {
		t.Fatalf("member permissions changed RBAC: %d -> %d, %v", user.RBACVersion, rbac, err)
	}
	comparison := permissionComparisonRequest{Left: permissionComparisonSelection{"role", "level_1"}, Right: permissionComparisonSelection{"role", "level_30"}}
	rows := decodeTEST022Data[struct{ Rows []permissionComparisonRow }](t, memberRequest(t, s, token, "POST", "/api/v1/permissions/compare", comparison, 200).Body.Bytes()).Rows
	byCode := map[string]permissionComparisonRow{}
	for _, row := range rows {
		byCode[row.Code] = row
	}
	total := byCode["user.file.total_limit.256"]
	if !byCode["project.create"].LeftAllowed || !byCode["project.create"].RightAllowed || byCode["server.create"].LeftAllowed ||
		!byCode["server.create"].RightAllowed || byCode["project.review"].RightAllowed || total.LeftValue == nil || total.RightValue == nil ||
		*total.LeftValue != 256 || *total.RightValue != 16384 {
		t.Fatalf("bad comparison, storage: %+v", total)
	}
}

func TestMemberOAuthProgressionAndRecalculationIntegration(t *testing.T) {
	ctx := t.Context()
	db := newTEST018IsolatedDatabase(t, ctx)
	s := newMemberServer(t, db, true)
	profile := oauthProviderProfile{Provider: "github", ProviderUserID: "41002", Email: "birch@example.invalid", EmailVerified: true}
	member, err := s.bindOAuth(ctx, profile, clientLocation{}, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	var thresholds []int64
	var dailyTask int64
	if err = db.QueryRow(ctx, `select level_thresholds,(select id from task_definitions where code='member_checkin' and status='active')
 from level_system_config where singleton`).Scan(&thresholds, &dailyTask); err != nil || len(thresholds) != 30 {
		t.Fatalf("missing progression: %v", err)
	}
	service := progression.NewService(db, s.cache)
	memberSession, err := s.issueToken(ctx, db, member)
	if err != nil {
		t.Fatal(err)
	}
	// Reuse a separate reader so the profile-revision cache stays warm across promotions.
	reader := newMemberServer(t, db, false)
	cardPath := "/api/v1/users/" + member.PublicID + "/card"
	var previous [8]int64
	var xp int64
	for i, threshold := range thresholds {
		// Replay a captured daily-task policy. Isolate it from the weekly bonus
		// to land exactly on each threshold using the shipped reward amount.
		var batch []activity.Event
		for ; xp < threshold; xp += 10 {
			batch = append(batch, activity.Event{UserID: member.ID, ActionID: activity.ActionCheckIn, ObjectTypeID: activity.ObjectEconomy,
				OccurredAt: time.Unix(xp/10*86400, 0).UTC(), Reward: &activity.RewardPolicy{Timezone: "UTC", Tasks: []int64{dailyTask}}})
		}
		if err = service.ProcessActivityBatch(ctx, batch); err != nil {
			t.Fatal(err)
		}
		checkMemberBindings(t, db, member.ID, threshold, i+1)
		card := decodeTEST022Data[publicUserCard](t, memberRequest(t, reader, "", "GET", cardPath, nil, 200).Body.Bytes())
		var remaining int64
		if i+1 < len(thresholds) {
			remaining = thresholds[i+1] - threshold
		}
		if card.Level.Level != i+1 || card.Level.Experience != threshold ||
			card.Level.LifetimeExperience != threshold || card.Level.ExperienceToNextLevel != remaining {
			t.Fatalf("public card at %d XP: %+v", threshold, card.Level)
		}
		_, rules, err := s.resolveUserRootPermissions(ctx, member.ID)
		if err != nil {
			t.Fatal(err)
		}
		checkMemberRules(t, rules, i+1)
		quotas := memberQuotasForTest(t, rules)
		for j, q := range quotas {
			if q <= 0 || q < previous[j] || j == 2 && q == previous[j] {
				t.Fatalf("Lv.%d quota regression %v -> %v", i+1, previous, quotas)
			}
		}
		previous = quotas
		if i > 0 && progression.LevelForExperience(threshold-1, thresholds) != i {
			t.Fatal("premature promotion")
		}
	}
	if previous != [8]int64{256, 1280, 16384, 150000, 365 * 86400, 1000, 20, 250} {
		t.Fatal(previous)
	}
	checkMemberAdminIsolation(t, reader, memberSession.token)
	again, err := s.bindOAuth(ctx, profile, clientLocation{}, nil, false)
	if err != nil || again.ID != member.ID {
		t.Fatalf("OAuth repeat: %v", err)
	}
	checkMemberBindings(t, db, member.ID, 8500, 30)
	profile.ProviderUserID = "41003"
	profile.Email = "operator@example.invalid"
	operator, err := s.bindOAuth(ctx, profile, clientLocation{}, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	grantTEST044Permissions(t, ctx, db, operator.ID, "level.write")
	session, err := s.issueToken(ctx, db, operator)
	if err != nil {
		t.Fatal(err)
	}
	const path = "/api/v1/admin/levels/config"
	for _, invalid := range [][]int64{{-1, 10}, {0, 0}, {0, 20, 10}, {0, 1}} {
		memberRequest(t, s, session.token, "PUT", path, levelConfigPayload{Version: 1, RoleTrackCode: "member_levels", LevelThresholds: invalid}, 400)
	}
	memberRequest(t, s, session.token, "PUT", path, levelConfigPayload{Version: 1, RoleTrackCode: "member_levels", LevelThresholds: thresholds}, 200)
	// Force the worker to rebuild both ends instead of retaining correct rows.
	if _, err = db.Exec(ctx, `delete from user_role_bindings where source='level_track'; update user_experience set level=0`); err != nil {
		t.Fatal(err)
	}
	runTEST044LevelRecalculation(t, ctx, db)
	checkMemberBindings(t, db, operator.ID, 0, 1)
	checkMemberBindings(t, db, member.ID, 8500, 30)
}

func TestMemberTaskCalendarIntegration(t *testing.T) {
	ctx := t.Context()
	db := newTEST018IsolatedDatabase(t, ctx)
	s := newMemberServer(t, db, true)
	user, err := s.bindOAuth(ctx, oauthProviderProfile{Provider: "github", ProviderUserID: "41004", Email: "weekly@example.invalid", EmailVerified: true}, clientLocation{}, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	session, err := s.issueToken(ctx, db, user)
	if err != nil {
		t.Fatal(err)
	}
	memberRequest(t, s, session.token, "POST", "/api/v1/users/me/economy/checkin", nil, 200)
	var first activity.Event
	first.UserID = user.ID
	first.Reward = &activity.RewardPolicy{}
	if err = db.QueryRow(ctx, `select action_id,object_type_id,reward_tasks,reward_timezone from activity_event_outbox
 where user_id=$1 and action_id=$2`, user.ID, activity.ActionCheckIn).Scan(&first.ActionID, &first.ObjectTypeID, &first.Reward.Tasks, &first.Reward.Timezone); err != nil || first.ObjectTypeID != activity.ObjectEconomy || len(first.Reward.Tasks) != 3 {
		t.Fatalf("check-in policy: %v", err)
	}
	var events []activity.Event
	for day := 1; day <= 5; day++ {
		first.OccurredAt = time.Date(2026, 6, day, 12, 0, 0, 0, time.UTC)
		events = append(events, first)
	}
	memberRequest(t, s, session.token, "POST", "/api/v1/community/posts", communityPostMutationRequest{
		communityPostSnapshot: communityPostSnapshot{Kind: "discussion", Title: "Lighting an oak cabin",
			SourceLocale: "en-US", BodyMarkdown: "Which lights would you put above an oak staircase?"},
		IdempotencyKey: newExportID(),
	}, 201)
	post := activity.Event{UserID: user.ID, OccurredAt: first.OccurredAt, Reward: &activity.RewardPolicy{}}
	if err = db.QueryRow(ctx, `select action_id,object_type_id,reward_tasks,reward_timezone from activity_event_outbox
		where user_id=$1 and object_type_id=$2`, user.ID, activity.ObjectCommunityPost).Scan(&post.ActionID, &post.ObjectTypeID,
		&post.Reward.Tasks, &post.Reward.Timezone); err != nil || post.ActionID != activity.ActionCreate {
		t.Fatalf("community contribution policy: %v", err)
	}
	events = append(events, post)
	service := progression.NewService(db, s.cache)
	if err = service.ProcessActivityBatch(ctx, events); err != nil {
		t.Fatal(err)
	}
	// The daily award cannot be paid a second time in the same period.
	if err = service.ProcessActivityBatch(ctx, events[:1]); err != nil {
		t.Fatal(err)
	}
	checkMemberBindings(t, db, user.ID, 100, 5)
}
