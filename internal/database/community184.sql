-- Already-recorded events still need the durable reward snapshot and site projection.
alter table activity_event_outbox add column history_recorded boolean not null default false;
alter table activity_cleanup_runs add column retry_after timestamptz;

alter table minecraft_servers alter column last_players_online drop not null,
 alter column last_players_max drop not null, alter column last_players_online drop default,
 alter column last_players_max drop default;
-- Trust a legacy count only if the matching sample retained it.
update minecraft_servers s set (last_players_online,last_players_max)=(
 select players_online,players_max from minecraft_server_status_samples h
 where s.last_online and h.online and h.server_id=s.id and h.checked_at=s.last_checked_at
 order by h.id desc limit 1);
update minecraft_servers set published_at=created_at where published_at is null and review_status='approved';
create index server_effective_publication on minecraft_servers(coalesce(published_at,created_at) desc,updated_at desc,id desc)
 where review_status='approved';
create index server_mod_page on minecraft_server_mods(server_id,id);

-- A route has at most one aggregate and eight recent actors. Never cache names,
-- permissions or avatars. The dirty marker covers source and version withdrawals.
create table metric_editor_summaries(
 route_id bigint primary key references public_routes(id) on delete cascade,
 edit_count bigint, last_edit timestamptz, recent jsonb);
create function invalidate_metric_editors() returns trigger language plpgsql as $$
begin
 insert into metric_editor_summaries(route_id) values(new.object_route_id)
 on conflict(route_id) do update set edit_count=null,last_edit=null,recent=null;
 return null;
end $$;
create trigger dirty_metric_editors after insert or update on metric_edit_dirty
 for each row execute function invalidate_metric_editors();

-- Cover removals and changes to authorship even without a review status transition.
create function invalidate_edit_subject() returns trigger language plpgsql as $$
declare prior record; current_row record;
begin
 if tg_table_name='change_requests' then
  for prior in select distinct r.id from content_revisions v join public_routes r
    on (r.entity_type,r.internal_id)=(v.entity_type,v.entity_id)
    where v.id in (old.proposed_revision_id,new.proposed_revision_id) order by r.id loop
   insert into metric_edit_dirty values(prior.id) on conflict(object_route_id) do update set object_route_id=excluded.object_route_id;
  end loop;
 else
  for current_row in select id from public_routes where (entity_type,internal_id) in
   ((old.entity_type,old.entity_id),(new.entity_type,new.entity_id)) order by id loop
   insert into metric_edit_dirty values(current_row.id) on conflict(object_route_id) do update set object_route_id=excluded.object_route_id;
  end loop;
 end if;
 return null;
end $$;
create trigger metric_editor_request after insert or delete or update of proposed_revision_id,status on change_requests
 for each row execute function invalidate_edit_subject();
create trigger metric_editor_revision after delete or update of created_by,created_at,entity_type,entity_id on content_revisions
 for each row execute function invalidate_edit_subject();
create trigger metric_editor_import after update of submitted_by,created_at on catalog_import_revisions
 for each row execute function enqueue_metrics_from_import_resolution();

-- Serialize a cold rebuild against invalidation. Concurrent readers of a
-- populated projection never lock the row or group historical revisions.
create function metric_editor_summary(target bigint) returns metric_editor_summaries language plpgsql as $$
declare result metric_editor_summaries; kind text; subject bigint;
begin
 select * into result from metric_editor_summaries where route_id=target;
 if result.edit_count is not null then return result; end if;
 if not found then
  insert into metric_editor_summaries(route_id) values(target) on conflict do nothing;
 end if;
 select * into result from metric_editor_summaries where route_id=target for update;
 if result.edit_count is not null then return result; end if;
 select entity_type,internal_id into kind,subject from public_routes where id=target;
 with actors as materialized (
  select actor_id,max(created_at) occurred_at,count(*) n from public_content_metric_edits
  where entity_type=kind and entity_id=subject group by actor_id
 ), recent_editors as (
  select * from actors where actor_id is not null order by occurred_at desc,actor_id desc limit 8
 )
 update metric_editor_summaries set edit_count=(select coalesce(sum(n),0) from actors),
 last_edit=(select max(occurred_at) from actors),
 recent=coalesce((select jsonb_agg(a) from recent_editors a),'[]'::jsonb)
 where route_id=target returning * into result;
 return result;
end $$;
