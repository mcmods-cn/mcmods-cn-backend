-- All increments are atomic. Keep zero shard rows so an increment cannot
-- slip between an existence check and deletion of the final contribution.
create or replace function adjust_content_popularity_view_total(target_route_id bigint,target_shard smallint,view_delta bigint)
 returns void language plpgsql as $$
begin
 if target_route_id is null or view_delta=0 then return;end if;
 if view_delta>0 then
 insert into content_popularity_view_totals(object_route_id,counter_shard,views) values(target_route_id,target_shard,view_delta)
 on conflict(object_route_id,counter_shard) do update set views=content_popularity_view_totals.views+excluded.views,updated_at=now();
 else
 update content_popularity_view_totals set views=views+view_delta,updated_at=now()
 where object_route_id=target_route_id and counter_shard=target_shard and views+view_delta>=0;
 if not found then raise exception 'missing view shard or negative total';end if;
 end if;
end $$;
alter table content_popularity_stats alter column page_count type bigint;

create or replace function bump_direct_user_permission_version() returns trigger language plpgsql as $$
begin
 perform from users where id in(old.user_id,new.user_id) order by id for no key update;
 update users set permission_version=permission_version+1,updated_at=now() where id in(old.user_id,new.user_id);
 return null;
end $$;

-- Delta groups are serialized even when the aggregate row does not exist.
create or replace function sync_user_daily_contribution() returns trigger language plpgsql as $$
declare d record;
begin
 for d in select uid,day,sum(n) delta from (values
 (old.submitted_by,(coalesce(old.resolved_at,old.submitted_at) at time zone 'UTC')::date,
 case when old.status='approved' and old.entity_type is not null then -1 else 0 end),
 (new.submitted_by,(coalesce(new.resolved_at,new.submitted_at) at time zone 'UTC')::date,
 case when new.status='approved' and new.entity_type is not null then 1 else 0 end)
 ) changes(uid,day,n) where uid is not null group by uid,day having sum(n)<>0 order by uid,day loop
 perform pg_advisory_xact_lock(hashtextextended('contribution/'||d.uid||'/'||(d.day-date '2000-01-01'),0));
 if d.delta>0 then
 insert into user_daily_contributions values(d.uid,d.day,1) on conflict(user_id,contribution_date)
 do update set contribution_count=user_daily_contributions.contribution_count+1;
 else
 delete from user_daily_contributions where user_id=d.uid and contribution_date=d.day and contribution_count=1;
 if not found then update user_daily_contributions set contribution_count=contribution_count-1 where user_id=d.uid and contribution_date=d.day;end if;
 end if;
 end loop;
 return null;
end $$;
create or replace trigger trg_change_requests_daily_contribution after insert or update or delete on change_requests
 for each row execute function sync_user_daily_contribution();
delete from user_daily_contributions;
insert into user_daily_contributions select submitted_by,(coalesce(resolved_at,submitted_at) at time zone 'UTC')::date,count(*)
 from change_requests where status='approved' and entity_type is not null and submitted_by is not null group by 1,2;

create or replace function enqueue_metrics_from_revision() returns trigger language plpgsql as $$
declare route_id bigint;
begin
 for route_id in select distinct r.id from public_routes r join inserted_revisions i
 on (r.entity_type,r.internal_id)=(i.entity_type,i.entity_id) order by r.id loop
 insert into metric_edit_dirty values(route_id) on conflict(object_route_id) do update set object_route_id=excluded.object_route_id;
 perform enqueue_content_stats_refresh(route_id,true,false);
 perform enqueue_parent_project_metrics(route_id);
 end loop;
 return null;
end $$;
with dirty as (insert into metric_edit_dirty select distinct r.id from public_routes r join content_revisions i
 on (r.entity_type,r.internal_id)=(i.entity_type,i.entity_id) on conflict(object_route_id) do update set object_route_id=excluded.object_route_id returning object_route_id)
 insert into content_stats_refresh_queue(object_route_id,refresh_metrics,refresh_popularity)
 select object_route_id,true,false from dirty on conflict(object_route_id) do update set refresh_metrics=true,status='pending',available_at=now(),locked_at=null;

drop trigger trg_resource_import_snapshots_metrics on resource_import_snapshots;
create or replace function enqueue_metrics_from_import_snapshot() returns trigger language plpgsql as $$
begin
 if tg_op='INSERT' then
 perform enqueue_import_metric_resources(array(select distinct resource_id from new_rows));
 else
 perform enqueue_import_metric_resources(array(select resource_id from (
 (select resource_id,revision_id from new_rows except select resource_id,revision_id from old_rows)
 union (select resource_id,revision_id from old_rows except select resource_id,revision_id from new_rows)) d));
 end if;
 return null;
end $$;
create trigger snapshot_metrics_insert after insert on resource_import_snapshots referencing new table as new_rows
 for each statement execute function enqueue_metrics_from_import_snapshot();
create trigger snapshot_metrics_update after update on resource_import_snapshots referencing new table as new_rows old table as old_rows
 for each statement execute function enqueue_metrics_from_import_snapshot();

drop trigger trg_catalog_tags_resolve_unresolved on catalog_tags;
create or replace function resolve_catalog_tag_unresolved_references() returns trigger language plpgsql as $$
begin
 with candidates as (select key,min(entity_id) entity_id from new_tags
 cross join lateral (values(lower(canonical_id)),('#'||lower(canonical_id)),
 (lower(registry||':'||canonical_id)),('#'||lower(registry||':'||canonical_id))) k(key) group by key having count(distinct entity_id)=1)
 update unresolved_references u set status='resolved',resolved_type='tag',resolved_id=c.entity_id,resolved_at=now(),updated_at=now()
 from candidates c where u.status='pending' and u.reference_type='tag' and u.normalized_identifier=c.key;
 return null;
end $$;
create trigger tag_resolve_insert after insert on catalog_tags referencing new table as new_tags for each statement execute function resolve_catalog_tag_unresolved_references();
create trigger tag_resolve_update after update on catalog_tags referencing new table as new_tags for each statement execute function resolve_catalog_tag_unresolved_references();

create or replace function refresh_mod_content_resource_search_document(input_resource_id bigint,input_version_id bigint)
 returns void language plpgsql as $$
declare doc tsvector;
begin
 doc:=build_mod_content_resource_search_document(input_resource_id,input_version_id);
 update mod_content_section_resources set search_document=doc
 where resource_id=input_resource_id and version_id=input_version_id and search_document is distinct from doc;
end $$;

-- Public review counts include published but ineligible voters.
create table published_review_totals(object_route_id bigint primary key references public_routes on delete cascade,
 total bigint not null check(total>=0));
insert into published_review_totals select object_route_id,count(*) from content_ratings where status='published' group by 1;
create function sync_review_total() returns trigger language plpgsql as $$
declare delta int:=coalesce((new.status='published')::int,0)-coalesce((old.status='published')::int,0);
begin
 if delta=1 then insert into published_review_totals values(new.object_route_id,1)
 on conflict(object_route_id) do update set total=published_review_totals.total+1;
 elsif delta=-1 then update published_review_totals set total=total-1 where object_route_id=old.object_route_id;
 end if;
 return null;
end $$;
create trigger update_review_total after insert or update of status or delete on content_ratings for each row execute function sync_review_total();

alter table minecraft_servers add column catalog_heat bigint not null default 0;
update minecraft_servers s set catalog_heat=(p.heat_score*1000000)::bigint from content_popularity_stats p
 join public_routes r on r.id=p.object_route_id where r.entity_type='minecraft_server' and r.internal_id=s.id;
create function project_server_heat() returns trigger language plpgsql as $$
declare score bigint:=coalesce((new.heat_score*1000000)::bigint,0);
begin
 update minecraft_servers s set catalog_heat=score from public_routes r
 where r.id=coalesce(new.object_route_id,old.object_route_id) and r.entity_type='minecraft_server'
 and s.id=r.internal_id and s.catalog_heat<>score;
 return null;
end $$;
create trigger server_heat after insert or update of heat_score or delete on content_popularity_stats for each row execute function project_server_heat();
create index server_heat_desc on minecraft_servers((catalog_heat*2+case when last_online then 1 else 0 end) desc,updated_at desc,id desc) where review_status='approved';
create index server_heat_asc on minecraft_servers((catalog_heat*2+case when last_online then 0 else 1 end),updated_at,id) where review_status='approved';
