package database

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"mcmods-cn-backend/internal/domain"
)

func TestMemberLevelPolicy(t *testing.T) {
	// A positive list also catches new, unclassified administrative nodes.
	allowed := strings.Fields(`project.create modpack.create project.create.plugin project.create.map
 project.create.resource_pack project.create.shader_pack project.create.datapack project.create.addon
 user.avatar.update user.follow.create user.follow.receive user.message.send user.message.receive economy.checkin
 comment.create comment.edit.own comment.delete.own comment.react comment.watch rating.create rating.read
 report.create report.view_own community.tutorial.create community.issue.create community.discussion.create
 content.translate sticker.view project.follow project.follow.view_own favorite.modpack_export
 favorite.modpack_export.view_own creator.claim project.editor.apply shop.read shop.purchase shop.use
 shop.project_heat_boost.purchase shop.project_heat_boost.use shop.server_heat_boost.purchase shop.server_heat_boost.use
 skin.library.upload skin.profile.create skin.profile.write skin.launcher.login`)
	milestones := map[int][]string{
		2: {"notification.translate"}, 3: {"creator.create"}, 5: {"economy.transfer"}, 6: {"server.create"},
		8: {"shop.profile_background.purchase", "shop.profile_background.use"}, 12: {"user.avatar.animated"}, 16: {"community.news.create"},
	}
	catalog := map[string]bool{}
	for _, p := range seedPermissions {
		catalog[p.Code] = true
	}
	check := func(role seedRole, want []string) {
		t.Helper()
		got := slices.Clone(role.Permissions)
		slices.Sort(got)
		want = slices.Sorted(slices.Values(want))
		if len(role.Denials) != 0 || !slices.Equal(got, want) {
			t.Fatalf("%s: permissions %v, want %v", role.Code, got, want)
		}
		for _, node := range got {
			if !catalog[node] {
				t.Errorf("%s missing %s", role.Code, node)
			}
		}
	}
	if len(memberLevels) != 30 || len(memberRoles) != 30 || memberLevels[0].xp != 0 {
		t.Fatal("expected 30 levels starting at zero")
	}
	starter := memberLevels[0].quotas.permissions()
	for _, node := range starter {
		allowed = append(allowed, node.Code)
	}
	if seedRoles[0].Code != "registered" || seedRoles[0].Parent != "" {
		t.Fatal("missing independent registered role")
	}
	check(seedRoles[0], allowed)
	var bonus []string
	for i, l := range memberLevels {
		role := memberRoles[i]
		if role.Code != fmt.Sprintf("level_%d", i+1) || role.Parent != "registered" || role.Weight != 11+i || role.Weight >= 50 {
			t.Fatal(role)
		}
		q := l.quotas
		if q.singleMiB <= 0 || q.dailyMiB < q.singleMiB || q.totalMiB < q.dailyMiB || q.ratePercent < 100 || q.ratePercent > 250 ||
			q.tokens <= 0 || q.draftDays <= 0 || q.draftDays > 365 || q.assets <= 0 || q.assets > 5000 || q.profiles <= 0 || q.profiles > 100 {
			t.Fatal(q)
		}
		if i > 0 {
			prev := memberLevels[i-1]
			p := prev.quotas
			if l.xp <= prev.xp || q.singleMiB < p.singleMiB || q.dailyMiB < p.dailyMiB || q.totalMiB <= p.totalMiB ||
				q.tokens < p.tokens || q.draftDays < p.draftDays || q.assets < p.assets || q.profiles < p.profiles || q.ratePercent < p.ratePercent {
				t.Fatalf("non-monotonic level %d: %+v", i+1, l)
			}
		}
		bonus = append(bonus, milestones[i+1]...)
		want := slices.Clone(bonus)
		for j, node := range q.permissions() {
			if node.Code != starter[j].Code {
				want = append(want, node.Code)
			}
		}
		check(role, want)
	}
	var tasks map[string]domain.LocalizedTexts
	if err := json.Unmarshal([]byte(memberTaskTranslations), &tasks); err != nil || len(tasks) != 3 {
		t.Fatalf("task translations: %v", err)
	}
	for code, labels := range tasks {
		for _, loc := range seedLocales {
			if labels[loc].Name == "" || labels[loc].Description == "" {
				t.Errorf("%s missing %s", code, loc)
			}
		}
	}
}

func checkMemberTrack(t *testing.T, ctx context.Context, db *pgxpool.Pool, version int) {
	t.Helper()
	var thresholds []int64
	var codes, grants []string
	var taskCount int
	err := db.QueryRow(ctx, `select c.level_thresholds,
  array(select r.code from permission_role_track_roles m join roles r on r.id=m.role_id
    where m.track_code=c.role_track_code and r.status='active' and r.weight=11+m.position
      and r.parents=array['registered'] and m.position between 0 and 29 order by m.position),
  array(select p.code from roles r join role_permissions b on b.role_id=r.id join permissions p on p.id=b.permission_id
     where r.code='registered' and b.allow and b.expires_at is null order by p.code),
  (select count(*) from task_definitions where status='active' and rewards->>'experience' is not null)
 from level_system_config c where c.singleton and c.version=$1 and c.role_track_code='member_levels'`, version).
		Scan(&thresholds, &codes, &grants, &taskCount)
	wantGrants := slices.Clone(seedRoles[0].Permissions)
	slices.Sort(wantGrants)
	if err != nil || len(thresholds) != 30 || !slices.Equal(codes, memberRoleCodes()) || !slices.Equal(grants, wantGrants) || taskCount != 3 {
		t.Fatalf("track error=%v thresholds=%v codes=%v grants=%v tasks=%d", err, thresholds, codes, grants, taskCount)
	}
	for i, l := range memberLevels {
		if thresholds[i] != l.xp {
			t.Errorf("threshold %d = %d", i+1, thresholds[i])
		}
	}
	if err = VerifySchema(ctx, db); err != nil {
		t.Fatal(err)
	}
}

func TestMemberTrackInstallAndUpgradeIntegration(t *testing.T) {
	ctx := t.Context()
	db := newBaselineTestDatabase(t, ctx)
	if err := Initialize(ctx, db); err != nil {
		t.Fatal(err)
	}
	checkMemberTrack(t, ctx, db, 1)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.Exec(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	// Recreate the old data state without modifying a single DDL statement.
	exec(`update level_system_config set role_track_code=null,level_thresholds='{}';
 delete from permission_role_tracks;
 delete from task_definitions;`)
	exec("delete from roles where code=any($1)", memberRoleCodes())
	exec(`delete from role_permissions b using roles r,permissions p where b.role_id=r.id and b.permission_id=p.id
 and r.code='registered' and p.code=any($1)`, additionalRegisteredGrants)
	exec("delete from permissions where code='user.file.single_limit.16'")
	exec(`insert into users(username,email,password_hash) values ('memberzero','zero@example.invalid','test'),('memberxp','xp@example.invalid','test');
 insert into user_role_bindings(user_id,role_id,source,source_key)
 select u.id,r.id,'account_status','registered' from users u cross join roles r where u.username in ('memberzero','memberxp') and r.code='registered';
 insert into user_experience(user_id,experience) select id,100 from users where username='memberxp';
 insert into user_role_bindings(user_id,role_id) select u.id,r.id from users u cross join roles r where u.username='memberxp' and r.code='registered'`)
	if err := Initialize(ctx, db); err != nil {
		t.Fatal(err)
	}
	checkUnchanged := func() {
		t.Helper()
		var untouched bool
		if err := db.QueryRow(ctx, `select not exists(select from permission_role_tracks where code='member_levels')
    and not exists(select from user_role_bindings where source='level_track')
    and not exists(select from permissions where code='user.file.single_limit.16')`).Scan(&untouched); err != nil || !untouched {
			t.Fatalf("unexpected installation: %v", err)
		}
	}
	checkUnchanged()
	for _, custom := range []string{
		"update level_system_config set level_thresholds='{100}'",
		"insert into permission_role_tracks(code,name) values('custom','Custom');update level_system_config set role_track_code='custom'",
		"update level_system_config set version=2",
		"update system_settings set value='{}' where key='permission.default_roles'",
		"update role_permissions set allow=false where role_id=(select id from roles where code='registered')",
		"insert into roles(code,name) values('level_4','Custom')",
	} {
		tx, err := db.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = tx.Exec(ctx, custom); err != nil {
			t.Fatal(err)
		}
		if err = upgradeMemberDefaults(ctx, tx); err != nil {
			t.Fatal(err)
		}
		var changed bool
		if err = tx.QueryRow(ctx, "select exists(select from roles where code='level_1') or exists(select from permissions where code='user.file.single_limit.16')").Scan(&changed); err != nil || changed {
			t.Fatalf("overwrote customization %s: %v", custom, err)
		}
		if err = tx.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if err := InitializeOrUpgrade(ctx, db); err != nil {
		t.Fatal(err)
	}
	checkMemberTrack(t, ctx, db, 2)
	var before, after int64
	readVersion := func(v *int64) {
		t.Helper()
		if err := db.QueryRow(ctx, "select version from runtime_versions where name='rbac'").Scan(v); err != nil {
			t.Fatal(err)
		}
	}
	readVersion(&before)
	if err := InitializeOrUpgrade(ctx, db); err != nil {
		t.Fatal(err)
	}
	readVersion(&after)
	var correct bool
	err := db.QueryRow(ctx, `select (select count(*) from user_role_bindings where source='level_track')=2 and
    (select count(*) from user_role_bindings where source='manual')=1 and
    not exists(select from experience_transactions) and
    (select count(*) from users u join user_experience e on e.user_id=u.id
      join user_role_bindings b on b.user_id=u.id join roles r on r.id=b.role_id
      where b.source='level_track' and b.source_key='member_levels' and
       (u.username,e.experience,e.level,r.code) in (('memberzero',0,1,'level_1'),('memberxp',100,5,'level_5')))=2`).Scan(&correct)
	if err != nil || !correct || before != after {
		t.Fatalf("backfill or idempotence: %t %d/%d %v", correct, before, after, err)
	}
}
