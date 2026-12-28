-- Raw transport metadata is unnecessary for permanent attribution. Keep
-- event IDs and actor snapshots immutable. No PUBLIC access to client data.
create table event_client_details(
 source_table text not null check(source_table in ('review_events','audit_events')),event_id bigint not null,
 ip text not null,user_agent text not null,created_at timestamptz not null,
 legal_hold boolean not null default false,primary key(source_table,event_id));
revoke all on event_client_details from public;
create index client_expiry on event_client_details(created_at,source_table,event_id) where not legal_hold;
insert into event_client_details(source_table,event_id,ip,user_agent,created_at)
 select 'review_events',id,ip,user_agent,created_at from review_events where ip<>'' or user_agent<>''
 union all select 'audit_events',id,ip,user_agent,created_at from audit_events where ip<>'' or user_agent<>'';
alter table review_events disable trigger trg_review_events_immutable;
alter table audit_events disable trigger trg_audit_events_immutable;
update review_events set ip='',user_agent='' where ip<>'' or user_agent<>'';
update audit_events set ip='',user_agent='' where ip<>'' or user_agent<>'';
alter table review_events enable trigger trg_review_events_immutable;
alter table audit_events enable trigger trg_audit_events_immutable;
create function separate_event_client() returns trigger language plpgsql as $$
begin
 if new.ip<>'' or new.user_agent<>'' then
 insert into event_client_details(source_table,event_id,ip,user_agent,created_at)
 values(tg_table_name,new.id,new.ip,new.user_agent,new.created_at);
 new.ip:='';new.user_agent:='';
 end if;
 return new;
end $$;
create trigger private_client before insert on review_events for each row execute function separate_event_client();
create trigger private_client before insert on audit_events for each row execute function separate_event_client();

alter table anti_abuse_review_history add column legal_hold boolean not null default false,alter column actor_id drop not null;
create index review_note_expiry on anti_abuse_review_history(reviewed_at,event_public_id,revision)
 where not legal_hold and note<>'';
create index review_actor_expiry on anti_abuse_review_history(reviewed_at,event_public_id,revision)
 where not legal_hold and actor_id is not null;
create index launcher_expiry on yggdrasil_tokens(expires_at,id);
create index launcher_revocation on yggdrasil_tokens(revoked_at,id) where status='revoked';
create index completed_request_expiry on request_receipts(completed_at) where completed_at is not null and result is not null;
alter table outbox_archive add column payload_digest bytea;
create index archive_payload_expiry on outbox_archive(archived_at,event_id) where payload_digest is null;
alter table broadcast_mail_status add column producer_finished_at timestamptz,
 add column accepted_archived bigint not null default 0;
update broadcast_mail_status s set producer_finished_at=now() where not exists(
 select from broadcast_email_fanouts f where f.notification_id=s.notification_id);
create index completed_broadcasts on broadcast_mail_status(producer_finished_at,notification_id);
create function finish_mail_producer() returns trigger language plpgsql as $$
begin
 update broadcast_mail_status set producer_finished_at=now() where notification_id=old.notification_id;
 return null;
end $$;
create trigger finish_mail_producer after delete on broadcast_email_fanouts for each row execute function finish_mail_producer();

create table notification_replay_keys(
 source_event_id text unique,recipient_id bigint,project_update_event_id bigint,
 unique(recipient_id,project_update_event_id));
create index personal_history_expiry on notifications(updated_at,id) where recipient_id is not null;
create function reject_archived_notification() returns trigger language plpgsql as $$
begin
 -- A concurrent conflict check can wait for a retiring row. Serialize
 -- before checking its archived key, including when the delete is uncommitted.
 if tg_op='DELETE' then
 if old.recipient_id is not null then
 if old.source_event_id is not null then perform pg_advisory_xact_lock(hashtextextended('notification/'||old.source_event_id,0));end if;
 if old.project_update_event_id is not null then perform pg_advisory_xact_lock(hashtextextended('update/'||old.recipient_id||'/'||old.project_update_event_id,0));end if;
 end if;
 return old;
 end if;
 if new.recipient_id is null then return new;end if;
 if new.source_event_id is not null then perform pg_advisory_xact_lock(hashtextextended('notification/'||new.source_event_id,0));end if;
 if new.project_update_event_id is not null then perform pg_advisory_xact_lock(hashtextextended('update/'||new.recipient_id||'/'||new.project_update_event_id,0));end if;
 if exists(select from notification_replay_keys where source_event_id=new.source_event_id
 or (recipient_id,project_update_event_id)=(new.recipient_id,new.project_update_event_id)) then return null;end if;
 return new;
end $$;
create trigger archived_notification before insert or delete on notifications for each row execute function reject_archived_notification();

-- Anonymous historical aggregates have no viewer identifiers. A view after
-- one year of inactivity starts a new distinct-view period.
create table archived_views(object_route_id bigint references public_routes on delete cascade,
 counter_shard smallint not null,views bigint not null default 0,unique_views bigint not null default 0,
 primary key(object_route_id,counter_shard));
create index daily_view_expiry on content_view_daily(view_date,object_route_id,counter_shard);
create index viewer_expiry on content_unique_views(last_seen_at,object_route_id,viewer_hash);
create index review_completion_pending on review_completion_subscriptions(change_request_id,user_id) where notified_at is null;
create index review_revision_order on content_revisions(created_at,public_id);
create index review_import_order on catalog_import_revisions(created_at,id) where status in ('ready','partial') and not is_active;
