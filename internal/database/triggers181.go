package database

import (
	"fmt"
	"strings"
)

// Derive the new bodies from frozen release definitions. Refuse to silently
// install an unpatched function if a historical input ever changes.
func replaceFunction181(source []string, name, old, replacement string) string {
	for _, stmt := range source {
		if strings.HasPrefix(stmt, "create or replace function "+name+"(") || strings.HasPrefix(stmt, "create function "+name+"(") {
			if strings.Count(stmt, old) != 1 {
				panic("unexpected definition of " + name)
			}
			return strings.Replace(strings.Replace(stmt, old, replacement, 1), "create function ", "create or replace function ", 1)
		}
	}
	panic("missing source definition for " + name)
}

func triggerStatements181() []string {
	projections := catalogProjectionsStatements()
	lifetime := `insert into oss_user_quota_usage(user_id) values(p_user_id) on conflict do nothing;
 perform from oss_user_quota_usage where user_id=p_user_id for update;
 `
	daily := `insert into oss_user_daily_quota_usage(user_id,usage_date) values(p_user_id,p_usage_date) on conflict do nothing;
 perform from oss_user_daily_quota_usage where user_id=p_user_id and usage_date=p_usage_date for update;
 `
	rebuild := replaceFunction181([]string{popularityLifetimeRebuildFunctionStatement()}, "rebuild_content_popularity_lifetime_facts",
		"from content_view_daily\n\t\twhere object_route_id=target_route_id group by counter_shard;",
		`from (select counter_shard,views from content_view_daily where object_route_id=target_route_id
 union all select counter_shard,views from archived_views where object_route_id=target_route_id) historical group by counter_shard;`)
	rebuild = strings.Replace(rebuild, "select count(*) into unique_views", "select count(*)+coalesce((select sum(archived_views.unique_views) from archived_views where object_route_id=target_route_id),0) into unique_views", 1)
	wallet := replaceFunction181(communitySettlementStatements(), "settle_deleted_bounty_refunds", "order by c.post_id for update", "order by c.post_id limit 64 for update")
	wallet = strings.Replace(wallet, "if wallet_balance<100000000000000 then", "if wallet_balance<100000000000000 and not exists(select from community_bounty_refund_claims where user_id=p_user and currency_id=p_currency) then", 1)
	wallet = strings.Replace(wallet, "order by id for update", "order by id limit 64 for update", 1)
	statements := []string{
		rebuild, wallet,
		replaceFunction181(adminOperationsStatements(), "dashboard_oss_snapshot", "perform pg_advisory_xact_lock(hashtextextended('dashboard.oss',0));", "if not pg_try_advisory_xact_lock(hashtextextended('dashboard.oss',0)) then return snapshot;end if;"),
		`select dashboard_oss_snapshot()`,
		replaceFunction181(projections, "refresh_content_popularity", "total_pages integer", "total_pages bigint"),
		replaceFunction181(projections, "refresh_admin_project_catalog", "insert into admin_project_catalog(", `perform pg_advisory_xact_lock(hashtextextended('admin.project.'||target_route_id,0));
 insert into admin_project_catalog(`),
		replaceFunction181(projections, "refresh_skin_public_catalog", "insert into skin_public_catalog(", `perform pg_advisory_xact_lock(hashtextextended('skin.catalog.'||target_asset_id,0));
 insert into skin_public_catalog(`),
		replaceFunction181(baselineSchemaStatements(), "rebuild_oss_user_quota_usage", "insert into oss_user_quota_usage(", lifetime+"insert into oss_user_quota_usage("),
		replaceFunction181(coreConstraintsStatements(), "rebuild_oss_user_daily_quota_usage", "insert into oss_user_daily_quota_usage(", lifetime+daily+"insert into oss_user_daily_quota_usage("),
		// A vote and a multi-route correction must both lock the type aggregate
		// before the first lifetime fact. The old order could deadlock on route B.
		replaceFunction181(ratingSchemaStatements(), "refresh_popularity_from_rating",
			"perform adjust_content_popularity_lifetime_facts(route_id,0,0,0,0,0,0,count_delta,score_delta);",
			`insert into content_rating_global_stats(entity_type) values(route_kind) on conflict do nothing;
 perform from content_rating_global_stats where entity_type=route_kind for update;
 perform adjust_content_popularity_lifetime_facts(route_id,0,0,0,0,0,0,count_delta,score_delta);`),
		`drop trigger trg_creator_bindings_rating_eligibility on content_creator_bindings`,
		`drop trigger trg_mod_content_search_detail on mod_resource_version_details`,
		`drop trigger trg_mod_content_search_localization on mod_resource_version_detail_localizations`,
	}
	for _, op := range []string{"insert", "update", "delete"} {
		refs := ""
		if op != "insert" {
			refs += " old table as prev"
		}
		if op != "delete" {
			refs += " new table as curr"
		}
		for _, spec := range [][3]string{
			{"content_creator_bindings", "binding", "subject_type,subject_id,creator_id from %s where status='approved' and permission_granting"},
			{"mod_resource_version_details", "detail", "resource_id,version_id,status from %s"},
			{"mod_resource_version_detail_localizations", "localization", "resource_id,version_id,locale,name from %s"},
		} {
			sel := func(t string) string { return "select " + fmt.Sprintf(spec[2], t) }
			diff := sel("curr")
			if op == "delete" {
				diff = sel("prev")
			} else if op == "update" {
				diff = "(" + sel("prev") + " except " + sel("curr") + ") union (" + sel("curr") + " except " + sel("prev") + ")"
			}
			loop := "select distinct resource_id,version_id from (" + diff + ") d order by 1,2 loop perform refresh_mod_content_resource_search_document(k.resource_id,k.version_id);"
			if spec[1] == "binding" {
				loop = "select distinct subject_type,subject_id from (" + diff + ") d order by 1,2 loop perform reclassify_project_popularity(k.subject_type,k.subject_id);"
			}
			name := "sync_" + spec[1] + "_" + op
			statements = append(statements, "create function "+name+"() returns trigger language plpgsql as $$ declare k record; begin for k in "+loop+" end loop;return null;end $$",
				"create trigger "+name+" after "+op+" on "+spec[0]+" referencing"+refs+" for each statement execute function "+name+"()")
		}
	}
	return append(statements, stickerBindings181,
		`select rebuild_skin_public_catalog()`,
		`select refresh_admin_project_catalog(object_route_id) from top_level_project_catalog order by object_route_id`)
}

// Rebind only affected fields. An unconditional UPDATE trigger also observes
// snapshot changes performed by a BEFORE trigger without an explicit SET.
const stickerBindings181 = `do $$
declare r record; suffix text; action text; old_token record;
begin
 for old_token in select distinct pack_code,sticker_code from sticker_content_references
 where source_type in ('community_post_translations','site_page_translations','site_changelog_translations') order by 1,2 loop
 perform pg_advisory_xact_lock(hashtext('sticker-reference'),hashtext(old_token.pack_code||':'||old_token.sticker_code));
 end loop;
 for r in select * from (values
 ('community_post_translations','body_markdown','post_id,locale,source_revision_id,glossary_hash'),
 ('site_page_translations','published_body','page_id,locale'),
 ('site_changelog_translations','published_body','changelog_id,locale')) x(tbl,col,keys) loop
 suffix:=substr(md5(r.tbl||':'||r.col),1,16);
 delete from sticker_content_references where source_type=r.tbl and source_field=r.col;
 foreach action in array array['insert','update','delete'] loop
 execute format('create or replace trigger %I after %s on %I for each row execute function sync_sticker_content_references(%L,%L)',
 'trg_sticker_ref_'||left(action,1)||'_'||suffix,action,r.tbl,r.col,r.keys);
 end loop;
 execute format($sql$
 insert into sticker_content_references(source_type,source_key,source_field,pack_code,sticker_code)
 select distinct %L,sticker_reference_source_key(to_jsonb(s),%L),%L,token[1],token[2]
 from %I s cross join lateral regexp_matches(s.%I,$pattern$\[sticker:([a-z0-9][a-z0-9_-]{0,47}):([a-z0-9][a-z0-9_-]{0,47})\]$pattern$,'g') token
 on conflict do nothing$sql$,r.tbl,r.keys,r.col,r.tbl,r.col);
 end loop;
end $$`
