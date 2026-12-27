-- All changes share the source fingerprint check and the target metadata commit.
lock table economy_operation_receipts,site_page_translations,ai_tasks,ai_task_logs,ai_quota_periods,
 experience_transactions,user_lifetime_experience,notifications,notification_actors,user_drafts,draft_generations,
 broadcast_email_fanouts,broadcast_mail_status,nats_outbox,project_auto_update_runs in share row exclusive mode;

update economy_operation_receipts set intent_digest=sha256(convert_to(intent::text,'UTF8')),
 operation_type=coalesce(operation_type,intent->>0),
 completed_at=coalesce(completed_at,case when response is not null then now() end)
 where archived_at is null and (intent_digest is null or (completed_at is null and response is not null));
insert into migration_evidence(kind,source_key,original,reason)
 select 'economy_receipt',id,to_jsonb(id),'missing response, key remains reserved'
 from economy_operation_receipts where archived_at is null and response is null;

update site_page_translations set status='published' where status='published' and published_revision=0;
update blueprint_job_artifacts a set retire_at=now()+interval '7 days' from blueprints b
 where b.id=a.blueprint_id and b.status='deleted' and a.status='active' and not a.legal_hold and a.retire_at is null;
insert into skin_texture_locations(blob_hash,file_id)
 select b.hash,f.id from skin_texture_blobs b join oss_files f on b.hash=f.stored_sha256 and b.size_bytes=f.size_bytes
 where f.status='active' and f.scan_status in ('trusted_generated','clean') and f.source='minecraft_texture_derived'
 and f.content_type='image/png' and f.bucket<>'' and coalesce(nullif(f.api_endpoint,''),f.endpoint)<>'' and f.region<>''
 and (b.oss_file_id<>f.id or b.object_key=f.object_key) on conflict do nothing;
insert into migration_evidence(kind,source_key,original,reason)
 select 'texture',b.hash,to_jsonb(b.oss_file_id),'unverified location' from skin_texture_blobs b
 where b.oss_file_id is not null and not exists(select from skin_texture_locations l where l.file_id=b.oss_file_id and l.blob_hash=b.hash);

-- Do not advance read visibility while repairing derived counters.
alter table notifications disable trigger trg_notifications_revision;
with actors as (select notification_id,count(*) n from notification_actors group by 1)
 update notifications n set actor_count=a.n from actors a where n.id=a.notification_id and n.actor_count<>a.n;
update notifications n set actor_count=0 where actor_count<>0 and not exists(select from notification_actors a where a.notification_id=n.id);
alter table notifications enable trigger trg_notifications_revision;

do $$ begin
 if exists(select from broadcast_email_fanouts f left join notifications n on f.notification_id=n.id
 where n.id is null or n.recipient_id is not null or f.last_user_id not between 0 and f.through_user_id or f.source_event_key='')
 or exists(select from broadcast_email_fanouts group by source_event_key having count(*)>1)
 then raise exception 'ambiguous broadcast cursor requires delivery reconciliation';end if;
end $$;
insert into broadcast_mail_status(notification_id) select notification_id from broadcast_email_fanouts on conflict do nothing;
insert into broadcast_mail_operations(operation_id,notification_id)
 select o.operation_id,f.notification_id from broadcast_email_fanouts f join nats_outbox o
 on o.event_id='broadcast-'||f.source_event_key||'-user-'||o.aggregate_id
 where o.event_type='notification.email.requested' and o.aggregate_type='user'
 on conflict do nothing;
update broadcast_mail_status b set enqueued=greatest(enqueued,o.n) from
 (select notification_id,count(*) n from broadcast_mail_operations group by 1) o where o.notification_id=b.notification_id;

-- Reconstruct spend from the immutable request observations, including unknown
-- settlements at their full reservation. Never reduce already archived usage.
alter table ai_tasks disable trigger ai_channel;
update ai_tasks t set quota_channel='user' where quota_channel='admin' and
 (quota_reserved_tokens>0 or (task_type in ('content_translation_completion','notification_translation_completion') and created_by is not null and exists(
 select from ai_task_logs l where l.request_task_id=t.id and l.payload->>'user'=(select public_id from users where id=t.created_by))));
alter table ai_tasks enable trigger ai_channel;
-- Invalid IDs are independent of spend. A state-less observation without
-- amounts is diagnostic only. Never silently price a paid request at zero.
insert into migration_evidence(kind,source_key,original,reason)
 select 'ai_observation',id,payload,'missing request state' from ai_task_logs
 where event='provider_request_usage' and request_state is null;
do $$ declare bad bigint;begin
 select count(*) into bad from ai_task_logs where event='provider_request_usage' and
 case when request_state='settled' then
  coalesce(payload->>'inputTokens','')!~'^[0-9]+$' or coalesce(payload->>'outputTokens','')!~'^[0-9]+$' or
  coalesce(payload->>'costMicros','')!~'^[0-9]+$'
 when request_state in ('reserved','usage_unknown') then
  coalesce(payload->>'reservedTokens','')!~'^[0-9]+$' or coalesce(payload->>'reservedCostMicros','')!~'^[0-9]+$'
 else payload ?| array['inputTokens','outputTokens','reservedTokens','reservedCostMicros','costMicros'] end;
 if bad>0 then raise exception 'reconcile % indeterminate AI request amounts before upgrade',bad;end if;
end $$;
with facts as (
 select created_at,payload,case when request_state='settled' then
 (payload->>'inputTokens')::numeric+(payload->>'outputTokens')::numeric else (payload->>'reservedTokens')::numeric end tokens,
 (payload->>case when request_state='settled' then 'costMicros' else 'reservedCostMicros' end)::numeric cost
 from ai_task_logs where event='provider_request_usage' and request_state in ('reserved','settled','usage_unknown'))
insert into ai_quota_periods
 select scope,subject,period,date_trunc(period,created_at,'UTC'),count(*),sum(coalesce(tokens,0)),sum(coalesce(cost,0))
 from facts cross join lateral (values('site','default'),('provider',payload->>'provider'),
 ('model',payload->>'model'),('user',payload->>'user')) subjects(scope,subject)
 cross join (values('hour'),('day'),('month')) periods(period) where subject<>''
 group by 1,2,3,4 order by 1,2,3,4 on conflict(scope,subject,period,starts_at) do update
 set requests=greatest(ai_quota_periods.requests,excluded.requests),tokens=greatest(ai_quota_periods.tokens,excluded.tokens),
 cost_micros=greatest(ai_quota_periods.cost_micros,excluded.cost_micros);
insert into user_lifetime_experience
 select user_id,sum(amount_delta)::bigint from experience_transactions where amount_delta>0 group by 1
 on conflict(user_id) do update set total=excluded.total;

-- Preserve any higher fences already issued and order submitted snapshots
-- before the one open row. Closing a historical snapshot is a no-op.
with numbered as (select d.id,row_number() over(partition by d.user_id,d.draft_key order by d.submitted_at nulls last,d.id) n,
 coalesce(g.generation,1) fence from user_drafts d left join draft_generations g using(user_id,draft_key))
update user_drafts d set generation=greatest(n.n,d.generation,case when submitted_at is null then n.fence else 1 end)
 from numbered n where d.id=n.id and d.generation<greatest(n.n,case when submitted_at is null then n.fence else 1 end);
insert into draft_generations select user_id,draft_key,max(generation+(submitted_at is not null)::int) from user_drafts group by 1,2
 on conflict(user_id,draft_key) do update set generation=greatest(draft_generations.generation,excluded.generation);

update catalog_import_jobs set confirmation_expires_at=now() where status='confirmation_required' and confirmation_expires_at is null;
update catalog_import_revisions set retired_at=now() where not is_active and status in ('superseded','rejected') and retired_at is null;
insert into recipe_import_versions(recipe_id,version_code,revision_id)
 select distinct s.recipe_id,btrim(code),r.id from recipe_import_snapshots s
 join catalog_import_revisions r on r.id=s.revision_id
 join mod_content_versions v on v.id=r.target_version_id and v.mod_id=r.mod_id
 cross join lateral unnest(case when cardinality(v.minecraft_versions)>0 then v.minecraft_versions else array[r.minecraft_version] end) code
 where (r.activated_at is not null or r.is_active) and btrim(code)<>'' and
 not exists(select from recipe_import_versions old where old.revision_id=r.id and old.recipe_id=s.recipe_id)
 on conflict do nothing;
insert into migration_evidence(kind,source_key,original,reason)
 select 'recipe_version',recipe_id||':'||version_code,to_jsonb(b),'unattributed import binding'
 from recipe_version_bindings b where source='import' and not exists(
 select from recipe_import_versions v where v.recipe_id=b.recipe_id and v.version_code=b.version_code);

-- A queued, never claimed job with unchanged source and settings has no
-- effects to replay. Anything else needs explicit reauthorization.
update project_auto_update_runs r set source_type=s.source_type,external_id=b.external_project_id,
 source_id=b.id,binding_generation=b.binding_generation,execution_generation=s.execution_generation
 from project_auto_update_settings s join project_external_sources b using(project_route_id,source_type)
 where r.setting_id=s.id and r.source_id is null and r.status='pending' and r.attempts=0
 and r.started_at is null and b.created_at<=r.created_at and s.updated_at<=r.created_at and b.binding_generation=1;
update project_auto_update_runs set status='dead_letter',finished_at=now(),lease_owner='',lease_expires_at=null,
 last_error_code='legacy_reauthorization_required',last_error='reconcile prior effects and authorize a new run'
 where source_id is null and status in ('pending','running');
update project_files set retain_until=coalesce(retain_until,now()+interval '30 days'),
 check_after=coalesce(check_after,retain_until,now()+interval '30 days')
 where status='deleted' and released_at is null and (retain_until is null or check_after is null);

update comments set heat_due_at=now() where parent_id is null and status='published' and heat_due_at is null
 and greatest(created_at,last_reply_at)>=now()-interval '90 days';

-- A missing acknowledgement is never evidence that an email can be resent.
update nats_outbox set status='published',published_at=coalesce(published_at,consumed_at,now()),locked_at=null,locked_by=''
 where status='publishing' and consumed_at is not null and (locked_at is null or btrim(locked_by)='');
alter table nats_outbox add constraint outbox_valid_claim check(status<>'publishing' or (locked_at is not null and btrim(locked_by)<>'')),
 add constraint outbox_valid_ack check((status='published')=(published_at is not null));

-- The cursor is the idempotency fence. A legacy worker may have acknowledged
-- its last batch without replenishing the queue. Re-arm only missing pages.
insert into nats_outbox(event_id,event_type,subject,aggregate_type,aggregate_id,payload,operation_id,delivery_id)
 select gen_random_uuid()::text,'notification.broadcast_email.batch','notifications','notification',f.notification_id,
 jsonb_build_object('action','broadcast_email_batch','notificationId',f.notification_id,'afterUserId',f.last_user_id),
 'resume-broadcast:'||f.notification_id||':'||f.last_user_id,gen_random_uuid()::text
 from broadcast_email_fanouts f join broadcast_mail_status b using(notification_id)
 where b.cancelled_at is null and not exists(
 select from nats_outbox o where o.subject='notifications' and o.event_type='notification.broadcast_email.batch'
 and o.aggregate_id=f.notification_id::text and o.consumed_at is null and coalesce(o.payload->>'afterUserId','0')=f.last_user_id::text);
