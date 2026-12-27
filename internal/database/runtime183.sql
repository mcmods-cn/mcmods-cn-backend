create table queue_recovery_exceptions(
    stream text not null, seq bigint not null, reason text not null,
    payload_sha256 bytea not null, attempts bigint not null, observed_at timestamptz not null default now(),
    resolved_at timestamptz, primary key(stream,seq));
create index queue_class_unconsumed_age on nats_outbox(subject,published_at) where status='published' and consumed_at is null;
create index queue_unconsumed_age on nats_outbox(published_at) where status='published' and consumed_at is null;

-- A zero recipient denotes the shared broadcast generation.
create table unread_epochs(user_id bigint primary key, revision bigint not null);
create function advance_unread_epoch() returns trigger language plpgsql as $$
declare prior bigint; current_id bigint;
begin
 if tg_table_name in ('notifications','direct_messages') then
   if tg_op<>'INSERT' then prior:=coalesce(old.recipient_id,0); end if;
   if tg_op<>'DELETE' then current_id:=coalesce(new.recipient_id,0); end if;
 else
   if tg_op<>'INSERT' then prior:=old.user_id; end if;
   if tg_op<>'DELETE' then current_id:=new.user_id; end if;
 end if;
 insert into unread_epochs select distinct uid,1 from unnest(array[prior,current_id]) uid where uid is not null order by uid
 on conflict(user_id) do update set revision=unread_epochs.revision+1;
 return null;
end $$;
create trigger unread_epoch after insert or update or delete on notifications for each row execute function advance_unread_epoch();
create trigger unread_epoch after insert or update or delete on direct_messages for each row execute function advance_unread_epoch();
create trigger unread_epoch after insert or update or delete on notification_receipts for each row execute function advance_unread_epoch();
create trigger unread_epoch after insert or update or delete on notification_read_watermarks for each row execute function advance_unread_epoch();

create table search_checkpoints(
 collection_name text primary key, marker bigint not null, written_at timestamptz not null default now());
create table search_create_intents(
 kind text primary key, collection_name text unique not null, started_at timestamptz not null default now());
create index search_actionable_age on search_index_queue(created_at) where isfinite(available_at);
create function requeue_version_resources() returns trigger language plpgsql as $$
begin
 insert into search_index_queue(document_type,document_id,operation)
 select 'resource',id,'upsert' from (
 select snapshot.resource_id id from resource_import_snapshots snapshot
 join catalog_import_revisions r on r.id=snapshot.revision_id where r.target_version_id=new.id
 union select resource_id from mod_resource_version_details where version_id=new.id
 ) impacted order by id
 on conflict(document_type,document_id) do update set operation='upsert',attempts=0,available_at=now(),last_error='',updated_at=clock_timestamp();
 return null;
end $$;
create trigger version_search after update of status,mod_id on mod_content_versions
 for each row when (old.status is distinct from new.status or old.mod_id is distinct from new.mod_id)
 execute function requeue_version_resources();

-- The application versions a task by archiving it and inserting a successor.
-- Capture membership and the local-day basis in the enqueue statement.
alter table activity_event_outbox add column reward_tasks bigint[], add column reward_timezone text;
create function capture_reward_policy() returns trigger language plpgsql as $$
begin
 new.reward_tasks:=array(select id from task_definitions where status='active' and archived_at is null order by id);
 new.reward_timezone:=coalesce((select timezone from users where id=new.user_id),'UTC');
 return new;
end $$;
create trigger capture_reward_policy before insert on activity_event_outbox for each row execute function capture_reward_policy();
create table activity_reward_exceptions(
 intent_id bigint not null, task_id bigint not null, reason text not null, event jsonb not null,
 first_seen timestamptz not null default now(), applied_at timestamptz, primary key(intent_id,task_id));
create index activity_unapplied_age on activity_reward_exceptions(first_seen) where applied_at is null;
