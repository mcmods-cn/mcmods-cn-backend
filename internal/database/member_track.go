package database

import (
	"context"
	_ "embed"
	"errors"

	"github.com/jackc/pgx/v5"
)

//go:embed translations/member_tasks.json
var memberTaskTranslations string

func memberRoleCodes() []string {
	codes := make([]string, len(memberRoles))
	for i, r := range memberRoles {
		codes[i] = r.Code
	}
	return codes
}

// Only the explicit, offline db-initialize operation can adopt the roadmap.
// Match the complete legacy policy before adding any grants. In particular,
// an administrator clearing a track increments version and must stay opted out.
func upgradeMemberDefaults(ctx context.Context, tx pgx.Tx) error {
	var eligible bool
	err := tx.QueryRow(ctx, `select exists(
 select from level_system_config c
 join system_settings s on s.key=$1
 join roles r on r.code='registered'
 where c.singleton and c.role_track_code is null and cardinality(c.level_thresholds)=0
   and c.version=1 and c.updated_by is null
   and s.value='{"registeredRole":"registered"}'::jsonb
   and r.status='active' and r.weight=10 and cardinality(r.parents)=0
   and not exists(select from role_permissions where role_id=r.id and (not allow or expires_at is not null))
   and array(select p.code from role_permissions rp join permissions p on p.id=rp.permission_id
             where rp.role_id=r.id order by p.code)=array(select unnest($2::text[]) order by 1)
   and not exists(select from roles where code=any($3::text[]))
   and not exists(select from permission_role_tracks where code=$4)
   and not exists(select from level_recalculation_jobs)
   and not exists(select from user_role_bindings where source='level_track')
 for update of c,r,s)`, defaultRolesSettingKey, previousRegisteredGrants, memberRoleCodes(), memberTrackCode).Scan(&eligible)
	if err != nil || !eligible {
		return err
	}
	if err = insertSeedPermissions(ctx, tx, withMemberQuotas(nil)); err != nil {
		return err
	}
	if err = insertSeedRoleGrants(ctx, tx, []seedRole{{Code: "registered", Permissions: additionalRegisteredGrants}}); err != nil {
		return err
	}
	if err = insertSeedRoles(ctx, tx, memberRoles); err != nil {
		return err
	}
	return installMemberTrack(ctx, tx, true)
}

func installMemberTrack(ctx context.Context, tx pgx.Tx, upgrade bool) error {
	if _, err := tx.Exec(ctx, `insert into permission_role_tracks(code,name,description)
 values($1,'Member levels','Thirty community levels earned through participation and contributions.')`, memberTrackCode); err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, `insert into permission_role_track_roles(track_code,role_id,position)
 select $1,r.id,m.pos-1 from unnest($2::text[]) with ordinality m(code,pos)
 join roles r using(code) where r.status='active' order by m.pos`, memberTrackCode, memberRoleCodes())
	if err != nil {
		return err
	}
	if tag.RowsAffected() != int64(len(memberLevels)) {
		return errors.New("incomplete member level track")
	}
	thresholds := make([]int64, len(memberLevels))
	for i, l := range memberLevels {
		thresholds[i] = l.xp
	}
	tag, err = tx.Exec(ctx, `update level_system_config set role_track_code=$1,level_thresholds=$2,
 version=case when $3 then version+1 else version end,updated_at=now()
 where singleton and role_track_code is null and cardinality(level_thresholds)=0 and version=1`, memberTrackCode, thresholds, upgrade)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return errors.New("missing initial level configuration")
	}

	// Each check-in already pays currency. Use the durable activity projector
	// for XP and keep any operator task catalog (including archived tasks) intact.
	if _, err = tx.Exec(ctx, `insert into task_definitions(code,name,description,translations,refresh_period,condition,rewards)
 select code,t->'en-US'->>'name',t->'en-US'->>'description',t,period,
   jsonb_build_object('action',action,'objectType',object_type,'metric','count','target',target),
   jsonb_build_object('experience',xp)
 from (values ('member_checkin','daily','checkin','economy',1,10),
              ('member_week','weekly','checkin','economy',5,20),
              ('member_post','weekly','create','community_post',1,30)) as tasks(code,period,action,object_type,target,xp)
 cross join lateral (select $1::jsonb->code as t) labels
 where not exists(select from task_definitions)`, memberTaskTranslations); err != nil {
		return err
	}
	if !upgrade {
		return nil
	}

	// Backfill only permanent registrations. Preserve XP, manual bindings,
	// system accounts and ledger history. Numeric track positions start at 0.
	_, err = tx.Exec(ctx, `with aligned as (
 insert into user_experience(user_id,experience,level)
 select b.user_id,0,1 from user_role_bindings b join roles r on r.id=b.role_id
 where b.source='account_status' and b.source_key='registered' and r.code='registered'
   and b.expires_at is null order by b.user_id
 on conflict(user_id) do update set level=(select count(*) from unnest($2::bigint[]) threshold
     where threshold<=user_experience.experience),updated_at=now()
 returning user_id,level)
 insert into user_role_bindings(user_id,role_id,source,source_key)
 select a.user_id,m.role_id,'level_track',m.track_code from aligned a
 join permission_role_track_roles m on m.track_code=$1 and m.position=a.level-1`, memberTrackCode, thresholds)
	return err
}
