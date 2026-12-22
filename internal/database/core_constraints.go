package database

func coreConstraintsStatements() []string {
	return []string{
		`create or replace function maintain_oss_file_quota_usage() returns trigger as $$
		declare old_source bigint; new_source bigint;
		begin
			if tg_op='UPDATE'
			   and old.uploader_id is not distinct from new.uploader_id
			   and old.status=new.status and old.size_bytes=new.size_bytes
			   and old.source_size_bytes=new.source_size_bytes and old.created_at=new.created_at then
				return new;
			end if;
			if tg_op in ('UPDATE','DELETE') and old.uploader_id is not null and old.status='active' then
				old_source := coalesce(nullif(old.source_size_bytes,0),old.size_bytes);
				perform adjust_oss_user_active_quota_usage(old.uploader_id,(old.created_at at time zone 'UTC')::date,-old_source,-old.size_bytes);
			end if;
			if tg_op in ('INSERT','UPDATE') and new.uploader_id is not null and new.status='active' then
				new_source := coalesce(nullif(new.source_size_bytes,0),new.size_bytes);
				perform adjust_oss_user_active_quota_usage(new.uploader_id,(new.created_at at time zone 'UTC')::date,new_source,new.size_bytes);
			end if;
			if tg_op='DELETE' then return old; end if;
			return new;
		end;
		$$ language plpgsql`,
		`create or replace function rebuild_oss_user_daily_quota_usage(p_user_id bigint,p_usage_date date) returns void as $$
		begin
			insert into oss_user_daily_quota_usage(user_id,usage_date,active_source_bytes,active_stored_bytes,calibrated_at,updated_at)
			select p_user_id,p_usage_date,
				coalesce(sum(coalesce(nullif(source_size_bytes,0),size_bytes)),0),
				coalesce(sum(size_bytes),0),now(),now()
			from oss_files where uploader_id=p_user_id and status='active' and created_at>=p_usage_date::timestamp at time zone 'UTC' and created_at<(p_usage_date+1)::timestamp at time zone 'UTC'
			on conflict(user_id,usage_date) do update set
				active_source_bytes=excluded.active_source_bytes,
				active_stored_bytes=excluded.active_stored_bytes,
				calibrated_at=excluded.calibrated_at,updated_at=excluded.updated_at;
		end;
		$$ language plpgsql`,
		`create index expiring_oss_reservations on oss_user_upload_quota_reservations(expires_at,user_id)`,
		`create index multipart_completing_due on oss_multipart_sessions(greatest(expires_at,lease_expires_at),id)
 where status='completing' and attempts<max_attempts and lease_expires_at is not null`,
		`create index multipart_aborting_due on oss_multipart_sessions(lease_expires_at,id) where status='aborting' and attempts<max_attempts`,
		`create index multipart_terminal on oss_multipart_sessions(updated_at,id) where status in ('aborted','completed') and original_name<>''`,
		`create index binding_preparing_due on oss_upload_byte_bindings(lease_expires_at,id) where status='preparing'`,
		`create index binding_discard_due on oss_upload_byte_bindings(lease_expires_at,id) where status in ('cleanup_pending','discarded') and file_id is null`,
		`create index verification_expired on email_verification_codes(expires_at,id)`,
		`create index session_expired on auth_sessions(expires_at,id)`,
		`drop index outbox_unsettled`,
		`create index outbox_unsettled on nats_outbox(check_after,id) where consumed_at is null and status='published' and check_after is not null`,
		`create table outbox_archive(event_id text primary key,trace_id text not null,payload jsonb not null,archived_at timestamptz not null default now())`,
		`create index outbox_archive_due on nats_outbox(consumed_at,id) where status='published' and consumed_at is not null and payload<>'null'::jsonb`,
		`create table popularity_archive(kind text not null,observed date not null,object_route_id bigint not null,record jsonb not null,primary key(kind,observed,object_route_id))`,
		`create index unresolved_operation on nats_outbox(operation_id) where consumed_at is null`,
		`create index dead_letter_operation on dead_letter_events(operation_id)`,
		`create table retention_runs(category text primary key,last_run timestamptz not null default now(),oldest_expired timestamptz,removed bigint not null)`,
		`drop index idx_favorite_items_entity,idx_catalog_import_jobs_running_heartbeat,idx_content_revisions_aggregate,idx_user_statistics_daily_range`,
		`alter table users drop constraint users_username_key,drop constraint users_email_key`,
		`drop table user_registration_attempts`,
		`alter table mod_content_versions add unique(mod_id,id)`,
		`alter table mod_content_sections add constraint section_mod_version foreign key(mod_id,version_id) references mod_content_versions(mod_id,id) on delete cascade,drop constraint mod_content_sections_version_id_fkey`,
		`alter table user_drafts drop constraint user_drafts_check,add constraint user_drafts_check check(
 (submitted_at is null and submitted_status='' and change_request_id is null and review_target_type='' and review_target_id is null and completion_key is null)
 or (submitted_at is not null and submitted_status<>'' and (
  (review_target_type='' and review_target_id is null and (change_request_id is not null or (completion_key ~ '^change:[a-z0-9]{9}(:[a-z0-9]{9})?$') is true))
  or (review_target_type='server' and change_request_id is null and (review_target_id is not null or (completion_key ~ '^server:[a-z0-9]{9}(:[a-z0-9]{9})?$') is true)))))`,
		`create function guard_completion_key() returns trigger language plpgsql as $$
 begin
 if old.completion_key is not null and old.completion_key is distinct from new.completion_key then raise exception 'immutable completion identity';end if;
 return new;
 end $$`,
		`create trigger immutable_completion_key before update of completion_key on user_drafts for each row execute function guard_completion_key()`,
		// An unmarked duplicate may outlive the canonical snapshot. Retain
		// its target before SET NULL, without claiming the canonical unique key.
		`create function preserve_draft_target() returns trigger language plpgsql as $$
 begin
 if tg_table_name='change_requests' then
   update user_drafts set completion_key='change:'||old.public_id||':'||public_id
    where change_request_id=old.id and completion_key is null;
 else
   update user_drafts set completion_key='server:'||old.public_id||':'||public_id
    where review_target_id=old.id and completion_key is null;
 end if;
 return old;
 end $$`,
		`create trigger preserve_draft_change before delete on change_requests for each row execute function preserve_draft_target()`,
		`create trigger preserve_draft_server before delete on minecraft_servers for each row execute function preserve_draft_target()`,
		`drop trigger trg_permission_audit_logs_immutable on permission_audit_logs`,
		`create or replace function guard_permission_history() returns trigger language plpgsql as $$
 declare policy jsonb; days integer; latest timestamptz;
 begin
 if tg_op='DELETE' then
  select max(created_at) into latest from removed_history;
  if latest is null then return null;end if;
  execute format('select value from %I.system_settings where key=$1 for share',tg_table_schema) into policy using 'logs.retention';
  days:=coalesce((policy#>>'{categoryDays,permission_change}')::integer,1095);
  if days<=0 then days:=coalesce((policy->>'defaultDays')::integer,180);end if;
  if days<=0 then days:=180;end if;
  if coalesce((policy->>'enabled')::boolean,true) and latest<now()-make_interval(days=>least(days,3650)) then return null;end if;
 end if;
 raise exception 'permission_audit_logs is append-only during retention';
 end $$`,
		`create trigger trg_permission_audit_logs_immutable before update on permission_audit_logs for each row execute function guard_permission_history()`,
		`create trigger permission_retention after delete on permission_audit_logs referencing old table as removed_history
 for each statement execute function guard_permission_history()`,
		`alter table content_revisions drop constraint content_revisions_created_by_fkey,add constraint content_revisions_created_by_fkey foreign key(created_by) references users(id) on delete restrict`,
		`alter table review_events drop constraint review_events_actor_id_fkey,add constraint review_events_actor_id_fkey foreign key(actor_id) references users(id) on delete restrict`,
		`alter table audit_events drop constraint audit_events_actor_id_fkey,add constraint audit_events_actor_id_fkey foreign key(actor_id) references users(id) on delete restrict`,
		`alter table permission_audit_logs drop constraint permission_audit_logs_operator_id_fkey,add constraint permission_audit_logs_operator_id_fkey foreign key(operator_id) references users(id) on delete restrict`,
		`alter table permission_audit_logs drop constraint permission_audit_logs_target_user_id_fkey,add constraint permission_audit_logs_target_user_id_fkey foreign key(target_user_id) references users(id) on delete restrict`,
	}
}
