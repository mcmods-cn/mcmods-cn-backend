package database

func importProjectionsStatements() []string {
	return []string{
		`create or replace function refresh_mod_content_search_from_import_revision() returns trigger language plpgsql as $$
begin
 if tg_op='DELETE' and not(old.is_active and old.status in ('ready','partial')) then return old;end if;
  with targets as materialized (
   select distinct s.resource_id,v.version_id from resource_import_snapshots s
   cross join (values(old.target_version_id),(new.target_version_id)) v(version_id)
   join mod_content_section_resources r on r.resource_id=s.resource_id and r.version_id=v.version_id
   where s.revision_id=coalesce(new.id,old.id)
 ), localized as (
   select t.*,string_agg(l.name,' ' order by l.locale) names from targets t
   join mod_resource_version_details d using(resource_id,version_id)
   join mod_resource_version_detail_localizations l using(resource_id,version_id)
   where d.status='active' group by t.resource_id,t.version_id
 ), imported as (
   select t.*,string_agg(n.value,' ' order by s.id,n.key) names from targets t
   join resource_import_snapshots s using(resource_id)
   join catalog_import_revisions v on v.id=s.revision_id and v.target_version_id=t.version_id
   cross join lateral jsonb_each_text(s.names) n
   where (tg_op<>'DELETE' or v.id<>old.id) and v.is_active and v.status in ('ready','partial') group by t.resource_id,t.version_id
 ), documents as materialized (
   select t.*,to_tsvector('simple',left(lower(concat_ws(' ',g.canonical_id,coalesce(l.names,''),coalesce(i.names,''))),16384)) document
   from targets t join game_resources g on g.entity_id=t.resource_id
   left join localized l using(resource_id,version_id) left join imported i using(resource_id,version_id)
 )
 update mod_content_section_resources r set search_document=d.document from documents d
 where r.resource_id=d.resource_id and r.version_id=d.version_id and r.search_document is distinct from d.document;
 if tg_op='DELETE' then return old;end if;return new;
end $$`,
		`create or replace trigger trg_mod_content_search_import_revision_update
 after update of is_active,status,target_version_id on catalog_import_revisions
 for each row when ((old.is_active is distinct from new.is_active or old.status is distinct from new.status or old.target_version_id is distinct from new.target_version_id)
 and ((old.is_active and old.status in ('ready','partial')) or (new.is_active and new.status in ('ready','partial'))))
 execute function refresh_mod_content_search_from_import_revision()`,
		`create table metric_edit_dirty(object_route_id bigint primary key references public_routes(id) on delete cascade)`,
		`create function enqueue_import_metric_resources(resource_ids bigint[]) returns void language sql as $$
 with resources as materialized (
    select distinct resource_id from unnest(resource_ids) as ids(resource_id)
 ), affected as (
    select r.id from resources s join public_routes r on r.entity_type='resource' and r.internal_id=s.resource_id
    union
    select p.id from resources s join mod_resource_bindings b using(resource_id)
    join public_routes p on p.entity_type='mod' and p.internal_id=b.mod_id
 ), dirty as (
    insert into metric_edit_dirty select id from affected order by id on conflict(object_route_id) do update set object_route_id=excluded.object_route_id
 )
 insert into content_stats_refresh_queue(object_route_id,refresh_metrics,refresh_popularity)
 select id,true,true from affected order by id
 on conflict(object_route_id) do update set refresh_metrics=true,refresh_popularity=true,status='pending',
 attempts=case when content_stats_refresh_queue.status='failed' then 0 else content_stats_refresh_queue.attempts end,
 available_at=least(content_stats_refresh_queue.available_at,now()),locked_at=null,last_error='',updated_at=now();
 $$`,
		`create or replace function enqueue_metrics_from_import_resolution() returns trigger language plpgsql as $$
begin
 if tg_table_name='mods' then
   perform enqueue_import_metric_resources(array(
    select s.resource_id from catalog_import_revisions v join resource_import_snapshots s on s.revision_id=v.id
    where v.mod_id=new.id and v.activated_at is not null));
 elsif tg_table_name='mod_content_versions' then
   perform enqueue_import_metric_resources(array(
    select s.resource_id from catalog_import_revisions v join resource_import_snapshots s on s.revision_id=v.id
    where v.target_version_id=new.id and v.activated_at is not null));
 else
   perform enqueue_import_metric_resources(array(
    select resource_id from resource_import_snapshots where revision_id=new.id));
 end if;
 return new;
end $$`,
		`create trigger import_metrics_project_visibility after update of review_status on mods
 for each row when (old.review_status is distinct from new.review_status)
 execute function enqueue_metrics_from_import_resolution()`,
		`create trigger import_metrics_version_visibility after update of status on mod_content_versions
 for each row when (old.status is distinct from new.status)
 execute function enqueue_metrics_from_import_resolution()`,
		`create or replace trigger trg_catalog_import_revisions_metrics
 after update of status,is_active,activated_at,mod_id,target_version_id on catalog_import_revisions
 for each row when (old.status is distinct from new.status or old.is_active is distinct from new.is_active
 or old.activated_at is distinct from new.activated_at or old.mod_id is distinct from new.mod_id
 or old.target_version_id is distinct from new.target_version_id)
 execute function enqueue_metrics_from_import_resolution()`,
		`create function invalidate_removed_import_metrics() returns trigger language plpgsql as $$
begin
 perform enqueue_import_metric_resources(array(select resource_id from old_snapshots));
 return null;
end $$`,
		`create trigger import_metrics_snapshot_delete after delete on resource_import_snapshots
 referencing old table as old_snapshots for each statement execute function invalidate_removed_import_metrics()`,
		`create or replace function register_content_subject() returns trigger language plpgsql as $$
begin
 insert into content_subjects(subject_type,subject_id,default_locale)
 values(new.entity_type,new.internal_id,coalesce((select default_locale from catalog_entities
 where entity_type=new.entity_type and id=new.internal_id and public_id=new.public_id),'en-US')) on conflict do nothing;
 return new;end $$`,
		`update content_subjects s set default_locale=e.default_locale from catalog_entities e
 where e.id=s.subject_id and e.entity_type=s.subject_type and e.default_locale<>s.default_locale`,
		`create function remove_typed_route() returns trigger language plpgsql as $$
 begin delete from public_routes where entity_type=tg_argv[0] and internal_id=old.id and public_id=old.public_id;return old;end $$`,
		`create trigger remove_comments_route after delete on comments for each row execute function remove_typed_route('comment')`,
		`delete from public_routes r where r.entity_type='comment' and not exists(select from comments t where t.id=r.internal_id)`,
		`create trigger remove_mod_content_versions_route after delete on mod_content_versions for each row execute function remove_typed_route('mod_content_version')`,
		`delete from public_routes r where r.entity_type='mod_content_version' and not exists(select from mod_content_versions t where t.id=r.internal_id)`,
		`create trigger remove_mod_content_templates_route after delete on mod_content_templates for each row execute function remove_typed_route('mod_content_template')`,
		`delete from public_routes r where r.entity_type='mod_content_template' and not exists(select from mod_content_templates t where t.id=r.internal_id)`,
		`create trigger remove_mod_content_sections_route after delete on mod_content_sections for each row execute function remove_typed_route('mod_content_section')`,
		`delete from public_routes r where r.entity_type='mod_content_section' and not exists(select from mod_content_sections t where t.id=r.internal_id)`,
		`create or replace function enqueue_metrics_from_revision() returns trigger as $$
		declare route_id bigint;
		begin
			if new.entity_type is null or new.entity_id is null then return new; end if;
			select id into route_id from public_routes
			where entity_type=new.entity_type and internal_id=new.entity_id;
			insert into metric_edit_dirty select route_id where route_id is not null on conflict(object_route_id) do update set object_route_id=excluded.object_route_id;
 perform enqueue_content_stats_refresh(route_id,true,false);
			perform enqueue_parent_project_metrics(route_id);
			return new;
		end;
		$$ language plpgsql`,
		`create or replace function enqueue_metrics_from_review_resolution() returns trigger as $$
		declare route_id bigint;
		begin
			if new.status=old.status or new.entity_type is null or new.entity_id is null then return new; end if;
			select id into route_id from public_routes
			where entity_type=new.entity_type and internal_id=new.entity_id;
			insert into metric_edit_dirty select route_id where route_id is not null on conflict(object_route_id) do update set object_route_id=excluded.object_route_id;
 perform enqueue_content_stats_refresh(route_id,true,false);
			perform enqueue_parent_project_metrics(route_id);
			return new;
		end;
		$$ language plpgsql`,
		`create or replace function enqueue_metrics_from_import_snapshot() returns trigger as $$
		declare route_id bigint;
		begin
			select id into route_id from public_routes where entity_type='resource' and internal_id=new.resource_id;
			insert into metric_edit_dirty select route_id where route_id is not null on conflict(object_route_id) do update set object_route_id=excluded.object_route_id;
 perform enqueue_content_stats_refresh(route_id,true,false);
			perform enqueue_parent_project_metrics(route_id);
			return new;
		end;
		$$ language plpgsql`,
		`create or replace function refresh_content_route_metrics(target_route_id bigint) returns void as $$
		declare
			target_type text; target_id bigint; route_created_at timestamptz;
			direct_views bigint; child_views bigint; public_edits bigint; last_public_edit timestamptz;
		begin
			select entity_type,internal_id,created_at into target_type,target_id,route_created_at
			from public_routes where id=target_route_id;
			if not found then return; end if;

			select coalesce(sum(views),0) into direct_views
			from content_popularity_view_totals where object_route_id=target_route_id;
			child_views:=0;
			if target_type='mod' then
				select coalesce(sum(daily.views),0) into child_views
				from mod_resource_bindings binding
				join public_routes child on child.entity_type='resource' and child.internal_id=binding.resource_id
				join content_popularity_view_totals daily on daily.object_route_id=child.id
				where binding.mod_id=target_id;
			end if;

			delete from metric_edit_dirty where object_route_id=target_route_id;
            if not found then
              select edit_count,last_edited_at into public_edits,last_public_edit from content_route_metrics
                 where object_route_id=target_route_id;
            end if;
            if public_edits is null then
            select count(*),max(created_at) into public_edits,last_public_edit
			from public_content_metric_edits
			where entity_type=target_type and entity_id=target_id; end if;

			insert into content_route_metrics(
				object_route_id,direct_view_count,child_view_count,total_view_count,edit_count,
				created_at,last_edited_at,updated_at
			) values(
				target_route_id,direct_views,child_views,direct_views+child_views,public_edits,
				route_created_at,last_public_edit,now()
			) on conflict(object_route_id) do update set
				direct_view_count=excluded.direct_view_count,
				child_view_count=excluded.child_view_count,
				total_view_count=excluded.total_view_count,
				edit_count=excluded.edit_count,
				created_at=excluded.created_at,
				last_edited_at=excluded.last_edited_at,
				updated_at=now() where
   (content_route_metrics.direct_view_count,content_route_metrics.child_view_count,content_route_metrics.edit_count,content_route_metrics.last_edited_at)
    is distinct from (excluded.direct_view_count,excluded.child_view_count,excluded.edit_count,excluded.last_edited_at);
		end;
		$$ language plpgsql`,
		`insert into metric_edit_dirty select id from public_routes on conflict do nothing`,
		`update mod_content_templates t set definition=jsonb_set(t.definition,'{entryTypes,1,names,zh-CN}',to_jsonb(label.name))
 from (values ('multiblock','多方块结构'),('command','命令'),('game_setting','游戏设置'),('element','元素'),('advancement','进度'),('key_mapping','按键映射'),('dimension','维度'),('biome','生物群系'),('loot_table','战利品表'),('natural_generation','自然生成'),('world_structure','世界结构')) label(code,name)
 where t.builtin and t.code=label.code and t.definition#>>'{entryTypes,1,names,zh-CN}'=t.i18n_key`,
		`update mod_content_templates t set definition=jsonb_set(t.definition,'{entryTypes,1,names,zh-TW}',to_jsonb(label.name))
 from (values ('multiblock','多方塊結構'),('command','指令'),('game_setting','遊戲設定'),('element','元素'),('advancement','進度'),('key_mapping','按鍵對應'),('dimension','維度'),('biome','生態域'),('loot_table','戰利品表'),('natural_generation','自然生成'),('world_structure','世界結構')) label(code,name)
 where t.builtin and t.code=label.code and t.definition#>>'{entryTypes,1,names,zh-TW}'=t.i18n_key`,
	}
}
