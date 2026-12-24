package database

func projectEditingStatements() []string {
	return []string{
		`alter table admin_project_catalog add column project_internal_id bigint`,
		`update admin_project_catalog p set project_internal_id=r.internal_id from public_routes r where r.id=p.object_route_id`,
		`create function set_catalog_project_id() returns trigger language plpgsql as $$
begin
 select internal_id into strict new.project_internal_id from public_routes where id=new.object_route_id;
 return new;
end $$`,
		`create trigger set_catalog_project_id before insert or update of object_route_id on admin_project_catalog for each row execute function set_catalog_project_id()`,
		`create index mod_approved_heat on admin_project_catalog(heat_score desc,updated_at desc,project_internal_id desc) where entity_type='mod' and review_status='approved'`,
		`create index mod_personal_drafts on mods(submitted_by,id) where review_status<>'approved'`,
		`alter table mods add column search_excerpt text generated always as (left(summary,2048)||' '||left(body_markdown,8192)) stored`,
		`alter table modpacks add column search_excerpt text generated always as (left(summary,2048)||' '||left(body_markdown,8192)) stored`,
		`alter table content_localizations add column project_search_excerpt text generated always as (case when subject_type in ('mod','modpack') then left(name,512)||' '||left(summary,256)||' '||left(content_markdown,512) end) stored`,
		`alter table content_revisions add column mod_icon text generated always as (case when aggregate_type='mod' then snapshot->>'iconUrl' end) stored`,
		`alter table modpacks add constraint modpack_slug_nonempty check(btrim(slug)<>'')`,
		`create unique index mod_gallery_exclusive on mod_gallery_images(oss_file_id)`,
		`create unique index modpack_gallery_exclusive on modpack_gallery_images(oss_file_id)`,
		`create index approved_modrinth_project on mods(modrinth_project_id,id) where review_status='approved' and modrinth_project_id<>''`,
		`create index approved_curseforge_project on mods(curseforge_project_id,id) where review_status='approved' and curseforge_project_id<>''`,
		`alter table oss_files add column mirror_lease uuid,add column mirror_deadline timestamptz,add column mirror_version text not null default ''`,
		`create index external_image_receipts on oss_files(bucket,category,source,uploader_id,sha256,size_bytes,id desc) where source in ('mod_metadata_import','modpack_metadata_import','creator_metadata_import')`,
		`alter table mod_content_sections add column layout_generation bigint not null default 0`,
		`alter table mod_resource_version_details add column advancement_override jsonb`,
		`drop index idx_mod_content_templates_custom_code`,
		`create unique index idx_mod_content_templates_custom_code on mod_content_templates(owner_mod_id,code) where not builtin and status<>'archived'`,
		`create index deployed_templates on mod_content_sections(template_id,parent_id) where status<>'archived'`,
		`create table modid_confirmed_sources(mod_id bigint not null references mods(id) on delete cascade, actor_id bigint not null references users(id) on delete cascade,analysis_hash text not null,confirmed_at timestamptz not null default now(),primary key(mod_id,actor_id,analysis_hash))`,
		`create function lock_deployed_template() returns trigger language plpgsql as $$
 begin
 if new.status<>'archived' then
 perform 1 from mod_content_templates where id=new.template_id and status='active' and (builtin or owner_mod_id=new.mod_id) for share;
 if not found then raise exception 'inactive or foreign template' using errcode='23514';end if;
 end if;
 return new;
 end $$`,
		`create trigger lock_deployed_template before insert or update of template_id,mod_id,status on mod_content_sections for each row execute function lock_deployed_template()`,
		`create function advance_layout(affected bigint[]) returns void language sql as $$
 with recursive ancestors as (
 select id,parent_id from mod_content_sections where id=any(affected)
 union select s.id,s.parent_id from mod_content_sections s join ancestors a on a.parent_id=s.id
 ) update mod_content_sections set layout_generation=layout_generation+1
 where id in (select id from ancestors where parent_id is null)
 $$`,
		`create function placements_changed() returns trigger language plpgsql as $$
 begin
 if tg_op='INSERT' then perform advance_layout(array(select distinct section_id from added));
 elsif tg_op='DELETE' then perform advance_layout(array(select distinct section_id from removed));
 else perform advance_layout(array(
  select distinct unnest(array[a.section_id,d.section_id]) from added a full join removed d using(version_id,resource_id)
  where (a.section_id,a.ordinal,a.similar_group_id) is distinct from (d.section_id,d.ordinal,d.similar_group_id)
 ));
 end if;return null;
 end $$`,
		`create trigger changed_placement_insert after insert on mod_content_section_resources referencing new table as added for each statement execute function placements_changed()`,
		`create trigger changed_placement_delete after delete on mod_content_section_resources referencing old table as removed for each statement execute function placements_changed()`,
		`create trigger changed_placement_update after update on mod_content_section_resources referencing old table as removed new table as added for each statement execute function placements_changed()`,
		`create function category_changed() returns trigger language plpgsql as $$
 begin
 if new.parent_id is not null or old.parent_id is not null then perform advance_layout(array[new.parent_id,old.parent_id]);end if;
 return null;
 end $$`,
		`create trigger changed_category after insert or update of parent_id,ordinal,status or delete on mod_content_sections for each row execute function category_changed()`,
		`create function apply_advancement_override(def jsonb,patch jsonb) returns jsonb language sql immutable as $$
 select case when patch is null then def else
 (def-'parent'-'parentId') || (patch-'display') || jsonb_build_object('display',coalesce(def->'display','{}') || (patch->'display')) end
 $$`,
		`create index active_member_source on modpack_mods(provider,provider_project_id,id) where mod_id is null`,
		`create function retain_advancement_layout() returns trigger language plpgsql as $$
 begin
 if new.projection_source='import' and new.advancement_override is not null then
  new.definition=apply_advancement_override(new.definition,new.advancement_override);
  if new.published_revision_id is null then new.published_revision_id=old.published_revision_id;end if;
 end if;return new;
 end $$`,
		`create trigger retain_advancement_layout before update of definition on mod_resource_version_details for each row execute function retain_advancement_layout()`,
		`drop trigger trg_content_revisions_metrics on content_revisions`,
		`create or replace function enqueue_metrics_from_revision() returns trigger language plpgsql as $$
declare route_id bigint;
begin
 for route_id in select r.id from public_routes r join
 (select distinct entity_type,entity_id from inserted_revisions where entity_id is not null) i
 on (r.entity_type,r.internal_id)=(i.entity_type,i.entity_id) order by r.id loop
   perform enqueue_content_stats_refresh(route_id,true,false);
   perform enqueue_parent_project_metrics(route_id);
 end loop;
 return null;
end $$`,
		`create trigger trg_content_revisions_metrics after insert on content_revisions referencing new table as inserted_revisions for each statement execute function enqueue_metrics_from_revision()`,
		`create index resource_alias_exact on game_resource_aliases(resource_id,alias_id)`,
		`update mod_content_sections s set default_locale='en-US' where s.status='active'
 and (s.system_key in ('items','blocks') or starts_with(s.system_key,'loot:'))
 and exists(select from mod_content_section_localizations where section_id=s.id and locale='en-US' and name<>'')
 and not exists(select from mod_content_section_localizations where section_id=s.id and locale=s.default_locale and name<>'')`,
		`delete from unresolved_resource_references u using mod_resource_version_details d where d.status='archived'
 and u.source_entity_id=d.resource_id and u.source_revision_id is null and starts_with(u.field_path,'version.'||d.version_id||'.')`,
		`delete from unresolved_references u using mod_resource_version_details d where d.status='archived'
 and u.source_type='mod_content_resource' and u.source_id=d.resource_id and starts_with(u.field_path,'version.'||d.version_id||'.')`,
		`with replacements as (
 select distinct on (p.version_id,p.resource_id) p.version_id,p.resource_id,b.entity_id
 from mod_content_section_resources p join mod_resource_version_details d using(resource_id,version_id)
 join game_resources a on a.entity_id=d.resource_id join game_resources b on a.kind_code<>b.kind_code and b.kind_code in ('minecraft.item','minecraft.block')
 join mod_resource_version_details keep on keep.resource_id=b.entity_id and keep.version_id=p.version_id and keep.status='active'
 where d.status='archived' and a.kind_code in ('minecraft.item','minecraft.block')
 and (a.canonical_id=b.canonical_id or exists(select from game_resource_asset_bindings ab join resource_import_snapshots rs on rs.id=ab.snapshot_id
 join catalog_import_revisions r on r.id=rs.revision_id and r.target_version_id=p.version_id and r.is_active
 where ab.block_resource_id=a.entity_id and ab.item_resource_id=b.entity_id))
 and not exists(select from mod_content_section_resources z where z.version_id=p.version_id and z.resource_id=b.entity_id)
 order by p.version_id,p.resource_id,(a.canonical_id=b.canonical_id) desc,b.entity_id
 ) update mod_content_section_resources p set resource_id=r.entity_id from
 (select distinct on (version_id,entity_id) * from replacements order by version_id,entity_id,resource_id) r
 where p.resource_id=r.resource_id and p.version_id=r.version_id`,
		`delete from mod_content_section_resources p using mod_resource_version_details d
 where p.version_id=d.version_id and p.resource_id=d.resource_id and d.status='archived'`,
		`update mod_content_section_resources p set similar_group_id='' where similar_group_id<>''
 and not exists(select from mod_content_section_resources other where other.section_id=p.section_id and other.similar_group_id=p.similar_group_id and other.resource_id<>p.resource_id)`,
	}
}
