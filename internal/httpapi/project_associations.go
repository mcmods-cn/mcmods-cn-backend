package httpapi

import (
	"context"
	"strings"

	"github.com/jackc/pgx/v5"
)

// Scope deletions separately: MERGE ... WHEN NOT MATCHED BY SOURCE
// requires a full outer join across every project, even with a parent guard.
// Merge each relation as a set. Unchanged tuples keep their IDs, timestamps,
// unresolved history and produce no transition rows for the search triggers.
func syncProjectMetadata(ctx context.Context, tx pgx.Tx, kind string, id int64, links []modLinkPayload, tags []string, compat []modLoaderCompatibilityPayload) error {
	for _, q := range []struct {
		sql  string
		data any
	}{
		{`with desired as materialized (select v->>'type' t,v->>'url' url,v->>'note' note,i-1 pos
 from jsonb_array_elements(nullif($2::jsonb,'null')) with ordinality a(v,i)), removed as (
 delete from @kind_links m where m.@kind_id=$1 and not exists(select from desired r where m.link_type=r.t and m.url=r.url)
 ) merge into @kind_links m using desired r on m.@kind_id=$1 and m.link_type=r.t and m.url=r.url
 when matched and (m.note,m.display_order) is distinct from (r.note,r.pos) then update set note=r.note,display_order=r.pos
 when not matched by target then insert(@kind_id,link_type,url,note,display_order) values($1,r.t,r.url,r.note,r.pos)`, links},
		{`with desired as materialized (select unnest($2::text[]) tag), removed as (
 delete from @kind_tags m where m.@kind_id=$1 and not exists(select from desired r where m.tag=r.tag)
 ) merge into @kind_tags m using desired r on m.@kind_id=$1 and m.tag=r.tag
 when not matched by target then insert(@kind_id,tag) values($1,r.tag)`, tags},
		{`with desired as materialized (select v->>'loader' loader,version from jsonb_array_elements(nullif($2::jsonb,'null')) v cross join lateral jsonb_array_elements_text(v->'versions') x(version)), removed as (
 delete from @kind_loader_compatibilities m where m.@kind_id=$1 and not exists(select from desired r where m.loader=r.loader and m.minecraft_version=r.version)
 ) merge into @kind_loader_compatibilities m using desired r on m.@kind_id=$1 and m.loader=r.loader and m.minecraft_version=r.version
 when not matched by target then insert(@kind_id,loader,minecraft_version) values($1,r.loader,r.version)`, compat},
	} {
		if _, err := tx.Exec(ctx, strings.ReplaceAll(q.sql, "@kind", kind), id, q.data); err != nil {
			return err
		}
	}
	return nil
}

func insertModIdentifiersTx(ctx context.Context, tx pgx.Tx, modID int64, values []modIdentifierPayload) error {
	return replaceModIdentifiersTx(ctx, tx, modID, values)
}
func replaceModIdentifiersTx(ctx context.Context, tx pgx.Tx, modID int64, values []modIdentifierPayload) error {
	names := make([]string, len(values))
	for i, v := range values {
		names[i] = v.Identifier
	}
	if _, err := tx.Exec(ctx, `select pg_advisory_xact_lock(hashtextextended('mod-namespace:'||name,0))
 from (select distinct lower(n) name from unnest($1::text[]) n order by name) ordered`, names); err != nil {
		return err
	}
	primary := ""
	for _, v := range values {
		if v.Primary {
			primary = v.Identifier
		}
	}
	if _, err := tx.Exec(ctx, `update mod_identifiers set is_primary=false where mod_id=$1 and is_primary and lower(identifier)<>lower($2)`, modID, primary); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `with desired as materialized (
 select v->>'identifier' name,(v->>'primary')::boolean p,coalesce(v->>'minecraftVersionMin','') vmin,coalesce(v->>'minecraftVersionMax','') vmax,
 array(select jsonb_array_elements_text(nullif(v->'minecraftVersions','null'))) versions,i-1 pos
 from jsonb_array_elements(nullif($2::jsonb,'null')) with ordinality a(v,i)), removed as (
 delete from mod_identifiers m where m.mod_id=$1 and not exists(select from desired r where lower(m.identifier)=lower(r.name))
 ) merge into mod_identifiers m using desired r on m.mod_id=$1 and lower(m.identifier)=lower(r.name)
 when matched and (m.identifier,m.is_primary,m.minecraft_version_min,m.minecraft_version_max,m.minecraft_versions,m.display_order)
 is distinct from (r.name,r.p,r.vmin,r.vmax,r.versions,r.pos) then update set identifier=r.name,is_primary=r.p,
 minecraft_version_min=r.vmin,minecraft_version_max=r.vmax,minecraft_versions=r.versions,display_order=r.pos,updated_at=now()
 when not matched by target then insert(mod_id,identifier,is_primary,minecraft_version_min,minecraft_version_max,minecraft_versions,display_order)
 values($1,r.name,r.p,r.vmin,r.vmax,r.versions,r.pos)`, modID, values)
	if err != nil {
		return err
	}
	return resolvePendingModReferencesTx(ctx, tx, modID)
}

func insertModRelationshipGroups(ctx context.Context, tx pgx.Tx, modID int64, groups []modRelationshipGroupPayload) error {
	const groupRows = `select g,i-1 pos from jsonb_array_elements(nullif($2::jsonb,'null')) with ordinality a(g,i)
 where coalesce(g->>'direction','')<>'incoming' and jsonb_array_length(nullif(g->'relationships','null'))>0`
	_, err := tx.Exec(ctx, `with desired as materialized (
 select pos,g->>'label' label,g->>'loader' loader,g->>'modVersion' version,
 array(select jsonb_array_elements_text(nullif(g->'minecraftVersions','null'))) versions from (`+groupRows+`) input), removed as (
 delete from mod_relationship_groups m where m.mod_id=$1 and not exists(select from desired r where m.display_order=r.pos)
 ) merge into mod_relationship_groups m using desired r on m.mod_id=$1 and m.display_order=r.pos
 when matched and (m.label,m.loader,m.mod_version,m.minecraft_versions) is distinct from (r.label,r.loader,r.version,r.versions)
 then update set label=r.label,loader=r.loader,mod_version=r.version,minecraft_versions=r.versions
 when not matched by target then insert(mod_id,label,loader,mod_version,minecraft_versions,display_order)
 values($1,r.label,r.loader,r.version,r.versions,r.pos)`, modID, groups)
	if err != nil {
		return err
	}
	var invalid bool
	err = tx.QueryRow(ctx, `with input as (`+groupRows+`), desired as materialized (
 select g.id gid,rel.ord-1 pos,v->>'type' kind,target.id target,coalesce(target.primary_name,v->>'relatedModName','') name,
 coalesce(v->>'relatedModIdentifier','') identifier,coalesce(v->>'relatedModId','') code
 from input i join mod_relationship_groups g on g.mod_id=$1 and g.display_order=i.pos
 cross join lateral jsonb_array_elements(i.g->'relationships') with ordinality rel(v,ord)
 left join mod_identifiers mi on lower(mi.identifier)=lower(v->>'relatedModIdentifier')
 left join mods target on target.id<>$1 and target.review_status='approved' and
 case when coalesce(v->>'relatedModId','')<>'' then target.project_code=v->>'relatedModId' else target.id=mi.mod_id end
 ), removed as (
 delete from mod_relationships m where m.mod_id=$1 and not exists(
 select from desired r where m.group_id=r.gid and m.display_order=r.pos
 and m.related_mod_id is not distinct from r.target and m.related_mod_identifier=r.identifier)
 ), changes as (
 merge into mod_relationships m using desired r on m.mod_id=$1 and m.group_id=r.gid and m.display_order=r.pos
 and m.related_mod_id is not distinct from r.target and m.related_mod_identifier=r.identifier
 when matched and (m.relation_type,m.related_mod_name) is distinct from (r.kind,r.name) then update set relation_type=r.kind,related_mod_name=r.name
 when not matched by target and (r.target is not null or (r.code='' and r.identifier<>'')) then
 insert(mod_id,group_id,relation_type,related_mod_id,related_mod_name,related_mod_identifier,display_order)
 values($1,r.gid,r.kind,r.target,r.name,r.identifier,r.pos)
 returning m.id
 ) select exists(select from desired where target is null and (code<>'' or identifier=''))`, modID, groups).Scan(&invalid)
	if err != nil {
		return err
	}
	if invalid {
		return errProjectBindingChanged
	}
	_, err = tx.Exec(ctx, `insert into unresolved_references(source_type,source_id,field_path,reference_type,raw_identifier,normalized_identifier,metadata)
 select 'mod_relationship',id,'relatedMod','mod',related_mod_identifier,lower(related_mod_identifier),
 jsonb_build_object('sourceModId',$1::bigint) from mod_relationships m
 where mod_id=$1 and related_mod_id is null and related_mod_identifier<>'' and not exists(
 select from unresolved_references u where u.source_type='mod_relationship' and u.source_id=m.id and u.field_path='relatedMod' and u.reference_type='mod' and u.normalized_identifier=lower(m.related_mod_identifier))
 on conflict do nothing`, modID)
	return err
}
