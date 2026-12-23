package database

func adminOperationsStatements() []string {
	return []string{
		`alter table system_settings add column revision bigint not null default 1 check(revision>0)`,
		`create function bump_admin_revision() returns trigger language plpgsql as $$
 begin new.revision:=old.revision+1; return new; end $$`,
		`create trigger settings_revision before update on system_settings for each row execute function bump_admin_revision()`,
		`alter table activity_cleanup_runs add column member_offset integer not null default 0 check(member_offset>=0),
 add column policy_version bigint not null default 0, add column action_id smallint`,
		`create index activity_action_schedule on activity_cleanup_runs(policy_version,action_id,started_at desc) where source='automatic'`,
		`create index activity_preview_expiry on activity_cleanup_runs(expires_at,id) where status='preview'`,
		`create index activity_running_repair on activity_cleanup_runs(started_at,id) where status='running'`,
		`alter table anti_abuse_user_states add column revision bigint not null default 1 check(revision>0)`,
		`create trigger trust_revision before update of trust_level,risk_score,manually_trusted on anti_abuse_user_states for each row execute function bump_admin_revision()`,
		`alter table anti_abuse_events add column revision bigint not null default 1 check(revision>0),add column decision_source text`,
		`create trigger disposition_revision before update of disposition,review_note on anti_abuse_events for each row execute function bump_admin_revision()`,
		`create table anti_abuse_review_history(event_public_id text not null,revision bigint not null,actor_id bigint not null,
 disposition text not null,note text not null,reviewed_at timestamptz not null,primary key(event_public_id,revision))`,
		`create index restrictions_time on anti_abuse_restrictions(created_at desc,id desc)`,
		`create index restrictions_user_time on anti_abuse_restrictions(user_id,created_at desc,id desc)`,
		`alter table moderation_actions drop constraint moderation_actions_action_type_target_type_target_public_id_key,
 add unique(report_id,action_type,idempotency_key)`,
		`alter table report_reviews add column intent_digest text not null default ''`,
		`create index report_owner_queue on reports(claimed_by,status,created_at,id)`,
		`create index report_reviews_history on report_reviews(report_id,created_at,id)`,
		`create index report_actions_history on moderation_actions(report_id,created_at,id)`,
		`create index ban_account_history on ban_records(user_id,created_at,id)`,
		`create table expired_ban_publications(user_id bigint primary key references users on delete cascade,
 generation bigint not null default 1,attempts integer not null default 0,available_at timestamptz not null default now())`,
		`create index expired_ban_ready on expired_ban_publications(available_at,user_id)`,
		`create index ban_expiry on ban_records(ends_at,id) where status='active' and ends_at is not null`,
		`alter table skin_texture_blobs add column cleanup_after timestamptz not null default '-infinity',add column cleanup_attempts integer not null default 0`,
		`create index texture_cleanup_ready on skin_texture_blobs(cleanup_after,created_at,hash) where active_reference_count=0`,
		`alter table comments add column heat_due_at timestamptz`,
		`create index comment_heat_due on comments(heat_due_at,id) where heat_due_at is not null and parent_id is null and status='published'`,
		`create table stats_schedules(name text primary key,next_at timestamptz not null)`,
		`create function requeue_failed_stat(kind text,target bigint) returns boolean language plpgsql as $$
 begin
 if kind='comment' then update comment_heat_refresh_queue set status='pending',attempts=0,last_error='',available_at=now(),locked_at=null,updated_at=now() where comment_id=target and status='failed';
 elsif kind='content' then update content_stats_refresh_queue set status='pending',attempts=0,last_error='',available_at=now(),locked_at=null,updated_at=now() where object_route_id=target and status='failed';
 else raise exception 'invalid statistics queue';end if;
 return found;
 end $$`,
		`create function account_triples(s text) returns text[] language sql immutable strict parallel safe as $$
 select array(select distinct substr(lower(s),i,3) from generate_series(1,char_length(lower(s))-2) i order by 1)
 $$`,
		`create index users_substring on users using gin(account_triples(username||' '||email))`,
		`create table dashboard_oss_totals(singleton boolean primary key check(singleton),sampled_at timestamptz not null,
 active_files bigint,stored_bytes bigint,source_bytes bigint,pending_scans bigint,quarantined_files bigint)`,
		`create function dashboard_oss_snapshot() returns dashboard_oss_totals language plpgsql as $$
 declare snapshot dashboard_oss_totals;
 begin
 select * into snapshot from dashboard_oss_totals where singleton;
 if not found or snapshot.sampled_at<now()-interval '1 minute' then
 perform pg_advisory_xact_lock(hashtextextended('dashboard.oss',0));
 select * into snapshot from dashboard_oss_totals where singleton;
 if not found or snapshot.sampled_at<now()-interval '1 minute' then
 insert into dashboard_oss_totals select true,statement_timestamp(),count(*) filter(where status='active'),
 coalesce(sum(size_bytes) filter(where status='active'),0),
 coalesce(sum(coalesce(nullif(source_size_bytes,0),size_bytes)) filter(where status='active'),0),
 count(*) filter(where status='active' and scan_status='pending'),count(*) filter(where status='quarantined') from oss_files
 on conflict(singleton) do update set sampled_at=excluded.sampled_at,active_files=excluded.active_files,stored_bytes=excluded.stored_bytes,
 source_bytes=excluded.source_bytes,pending_scans=excluded.pending_scans,quarantined_files=excluded.quarantined_files returning * into snapshot;
 end if;
 end if;
 return snapshot;
 end $$`,
	}
}
