package database

// AIRequestAccountingDDL is also used by the isolated provider contract tests.
// Request evidence is independent of the cascading diagnostic task_id FK.
const AIRequestAccountingDDL = `
alter table ai_tasks add column quota_channel text not null default 'admin' check(quota_channel in ('admin','user')),
 add column client_key text not null default '',
 add column search_excerpt text generated always as (left(payload->'items'->0->>'text',512)) stored;
create function ai_task_channel() returns trigger language plpgsql as $$
begin
 if tg_op='INSERT' then
  new.quota_channel := case when new.quota_reserved_tokens>0 then 'user' else 'admin' end;
 elsif new.quota_channel<>old.quota_channel then raise exception 'immutable AI task channel'; end if;
 return new;
end $$;
create trigger ai_channel before insert or update of quota_channel on ai_tasks for each row execute function ai_task_channel();
alter table ai_task_logs
 add column request_task_id bigint generated always as (case when event='provider_request_usage' then nullif((payload->>'taskId')::bigint,0) end) stored,
 add column request_type text generated always as (case when event='provider_request_usage' then payload->>'taskType' end) stored,
 add column request_state text generated always as (case when event='provider_request_usage' then payload->>'state' end) stored,
 add column execution_started timestamptz, add column lease_until timestamptz;
create index ai_request_task on ai_task_logs(request_task_id,id) where request_task_id is not null;
create index ai_request_active on ai_task_logs(request_type,lease_until) where request_state='reserved';
create index ai_request_period on ai_task_logs(created_at,id) where event='provider_request_usage';
create index ai_request_archive on ai_task_logs(created_at,id) where request_state='settled';
create table ai_quota_periods (
 scope text not null, subject text not null, period text not null, starts_at timestamptz not null,
 requests bigint not null check(requests>=0), tokens numeric(30,0) not null check(tokens>=0),
 cost_micros numeric(30,0) not null check(cost_micros>=0),
 primary key(scope,subject,period,starts_at)
);
create index ai_period_expiry on ai_quota_periods(starts_at);`

func automationAccountingStatements() []string {
	return []string{AIRequestAccountingDDL,
		`alter table seed_crawler_configs add column revision bigint not null default 1,
 add column target_locales text[] not null default array['de-DE','en-US','es-ES','fr-FR','ja-JP','ru-RU','zh-CN','zh-TW']`,
		`alter table seed_crawler_runs add column request_key text,add column request_digest text,add column retry_types text[],add column preview jsonb not null default '[]',
 add column type_results jsonb not null default '{}',add column request_receipt jsonb`,
		`create unique index seed_manual_request on seed_crawler_runs(requested_by,request_key) where request_key is not null`,
		`alter table seed_crawler_candidates add column submission_retry_at timestamptz not null default now(),
 add column review_state text not null default '',add column review_baseline bigint,add column review_snapshot jsonb`,
		`create index seed_draft_recovery on seed_crawler_candidates(translation_retry_at,id) where drafted_at is not null and translation_source is not null`,
		`create index seed_submission_due on seed_crawler_candidates(submission_retry_at,id) where drafted_at is not null and status in ('failed','submitting','draft_unavailable')`,
		`alter table seed_crawler_translation_tasks add column estimated_tokens bigint not null default 0,add column failure_kind text not null default ''`,
		`create index seed_unsent_expiry on seed_crawler_translation_tasks(retry_at,candidate_id,locale)
 where status='running' and paid_attempt<attempts and attempt_reserved_tokens>0`,
		`create table seed_daily_usage(usage_date date primary key,used bigint not null default 0 check(used>=0),reserved bigint not null default 0 check(reserved>=0))`,
		`create table seed_provider_slots(origin text not null,slot int not null,available_at timestamptz not null,owner text not null default '', primary key(origin,slot))`,
		`create table seed_provider_throttle(origin text primary key,next_at timestamptz not null default now(),cooldown_until timestamptz not null default now())`,
		`create table seed_probe_cache(cache_key text primary key,total integer not null,valid_until timestamptz not null)`,
		seedLegacyBindingsSQL,
		`insert into seed_daily_usage(usage_date,used,reserved) select usage_date,sum(input_tokens+output_tokens),sum(quota_reserved_tokens) from seed_crawler_translation_tasks group by usage_date`,
		`alter table log_shares add column upgrade_after timestamptz not null default now(),add column skipped_entries jsonb not null default '[]'`,
		`alter table log_share_entries add column applied_version integer not null default 0`,
		`create table log_share_chunks(log_share_id bigint not null,entry_index integer not null,part integer not null check(part>=0),body text not null,
 primary key(log_share_id,entry_index,part),foreign key(log_share_id,entry_index) references log_share_entries(log_share_id,entry_index) on delete cascade)`,
		`create index log_share_upgrade_due on log_shares(upgrade_after,id) where status='ready' and greatest(redaction_version,redaction_applied_version)<4`,
		`create index log_share_terminal on log_shares(coalesce(deleted_at,expires_at),id) where status in ('deleted','source_deleted','expired','failed')`,
		`create index ai_active_business_key on ai_tasks(task_type,md5(concurrency_key),created_at desc,id desc)
   where status in ('queued','running','retrying')`,
		`create index ai_task_page on ai_tasks(created_at desc,id desc)`,
	}
}

// Never infer identity at runtime from a replacement draft. Only the operator
// schema transaction can restore a unique original snapshot and author binding.
const seedLegacyBindingsSQL = `with checked as (
 select c.id,min(d.public_id) as draft_id,count(d.id) n from seed_crawler_candidates c
 join seed_crawler_runs r on r.id=c.first_seen_run_id
 left join user_drafts d on d.kind='seed_crawler_import' and d.draft_key='seed-crawler:'||c.external_project_id and d.payload=c.translation_source
 and exists(select from users u where u.id=d.user_id and u.username='autobot' and lower(u.email)='autobot@mcmods.cn' and u.status='system' and u.password_hash='password-login-disabled')
 and (r.actor_id is null or d.user_id=r.actor_id)
 and d.payload->>'externalProjectId'=c.external_project_id and d.payload->>'importOrigin'='seed_crawler_import'
 and ((c.status<>'submitted' and d.submitted_at is null and d.expires_at>now() and d.project_key=c.project_type||':'||c.external_project_id and d.change_request_id is null)
 or (c.status='submitted' and d.submitted_at is not null and exists(
 select from change_requests cr join public_routes route on route.entity_type=cr.entity_type and route.internal_id=cr.entity_id
 join project_external_sources src on src.project_route_id=route.id and src.source_type='modrinth' and src.external_project_id=c.external_project_id
 where cr.id=d.change_request_id and cr.entity_type=c.project_type and cr.submitted_by=d.user_id and cr.aggregate_key=route.public_id and cr.status in ('pending','approved'))))
 where c.drafted_at is not null and c.translation_source is not null and c.bound_draft_id is null group by c.id)
 update seed_crawler_candidates c set bound_draft_id=case when n=1 then draft_id end,
 review_state=case when n=1 then '' else 'binding_required' end,
 translation_retry_at=case when n=1 then now() else 'infinity' end from checked where c.id=checked.id`
