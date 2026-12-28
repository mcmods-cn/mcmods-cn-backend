alter table resource_import_snapshots add constraint import_names_object check(jsonb_typeof(names)='object');
alter table ai_task_logs add constraint provider_task_key check(event<>'provider_request_usage'
 or payload->>'taskId' is null or pg_input_is_valid(payload->>'taskId','bigint'));
alter table economy_operation_receipts alter column intent_digest set not null;
alter table catalog_import_jobs add constraint pending_confirmation_deadline check(status<>'confirmation_required' or confirmation_expires_at is not null),
 add constraint import_job_version foreign key(mod_id,target_version_id) references mod_content_versions(mod_id,id) on delete cascade,
 add unique(id,mod_id,package_id,target_version_id);
alter table catalog_import_revisions add constraint active_publication check(not is_active or status in ('ready','partial')),
 add constraint revision_job_identity foreign key(job_id,mod_id,package_id,target_version_id)
 references catalog_import_jobs(id,mod_id,package_id,target_version_id) on delete cascade,
 add unique(id,target_version_id,source_kind,source_namespace);
create or replace view catalog_import_capabilities as
 select r.id revision_id,c.capability_id,c.status,c.source,c.data from catalog_import_revisions r
 join catalog_package_capabilities c using(package_id)
 where not exists(select from legacy_capability_sets l where l.revision_id=r.id)
 union all
 select l.revision_id,c.* from legacy_capability_sets l
 cross join lateral jsonb_to_recordset(l.capabilities) c(capability_id text,status text,source text,data jsonb);

alter table project_files add constraint deleted_file_retention check(status<>'deleted' or released_at is not null
 or (retain_until is not null and check_after is not null));
alter table oss_files add constraint oss_nonnegative_sizes check(size_bytes>=0 and source_size_bytes>=0);
alter table direct_conversations add unique(id,user_low_id,user_high_id);
alter table direct_messages add column low_user bigint generated always as (least(sender_id,recipient_id)) stored,
 add column high_user bigint generated always as (greatest(sender_id,recipient_id)) stored,
 add check(sender_id<>recipient_id),add unique(conversation_id,id),
 add constraint message_participants foreign key(conversation_id,low_user,high_user)
 references direct_conversations(id,user_low_id,user_high_id) on delete cascade;
alter table direct_conversations drop constraint direct_conversations_last_message_id_fkey,
 add constraint conversation_preview foreign key(id,last_message_id) references direct_messages(conversation_id,id) on delete set null(last_message_id);
alter table auth_sessions add unique(session_hash,user_id);
delete from user_presence_sessions p where not exists(select from auth_sessions s where s.session_hash=p.session_hash and s.user_id=p.user_id);
alter table user_presence_sessions add constraint presence_owner foreign key(session_hash,user_id)
 references auth_sessions(session_hash,user_id) on delete cascade;
alter table project_changelog_categories add unique(object_route_id,id);
alter table project_changelogs drop constraint project_changelogs_category_id_fkey,
 add constraint changelog_category_owner foreign key(object_route_id,category_id)
 references project_changelog_categories(object_route_id,id) on delete set null(category_id);
alter table comments add unique(id,target_type,target_id);
-- The composite key also protects a root against a concurrent first reply.
alter table comments add constraint comment_parent_target foreign key(parent_id,target_type,target_id)
 references comments(id,target_type,target_id) on delete restrict;
alter table community_posts add column answer_target text generated always as ('community_post'::text) stored,
 add constraint answer_required check((resolution_status='answered')=(accepted_comment_id is not null)),
 add constraint answer_thread foreign key(accepted_comment_id,answer_target,id) references comments(id,target_type,target_id);

do $$ begin
 if exists(select from comments c join comments p on p.id=c.parent_id where
 (c.target_type,c.target_id,c.target_version_id,c.root_id,c.depth) is distinct from
 (p.target_type,p.target_id,p.target_version_id,coalesce(p.root_id,p.id),p.depth+1))
 then raise exception 'reconcile comment topology and closure before upgrade';end if;
end $$;
create function enforce_comment_tree() returns trigger language plpgsql as $$
begin
 if tg_op='UPDATE' then
 -- Unnumbered standalone comments may transfer their popularity facts.
 -- A thread, a reply or an allocated floor cannot change targets.
 if (new.id,new.target_version_id,new.parent_id,new.root_id,new.depth)
 is distinct from (old.id,old.target_version_id,old.parent_id,old.root_id,old.depth)
 or ((new.target_type,new.target_id) is distinct from (old.target_type,old.target_id)
 and (old.parent_id is not null or old.floor_number is not null))
 then raise exception 'immutable comment topology' using errcode='23514';end if;
 elsif new.parent_id is not null then
 perform from comments p where p.id=new.parent_id and
 (new.target_type,new.target_id,new.target_version_id,new.root_id,new.depth) is not distinct from
 (p.target_type,p.target_id,p.target_version_id,coalesce(p.root_id,p.id),p.depth+1) for key share;
 if not found then raise exception 'comment parent mismatch' using errcode='23514';end if;
 end if;
 return new;
end $$;
create trigger comment_tree before insert or update of id,target_type,target_id,target_version_id,parent_id,root_id,depth
 on comments for each row execute function enforce_comment_tree();

-- Keep the winning resolution and archive all duplicate observations.
with ranked as (select id,row_number() over(partition by source_entity_id,field_path,kind_code,raw_resource_id
 order by (status='resolved') desc,resolved_at desc nulls last,id) n
 from unresolved_resource_references where source_revision_id is null),
 removed as (delete from unresolved_resource_references r using ranked d where d.id=r.id and d.n>1 returning r.*)
 insert into migration_evidence(kind,source_key,original,reason) select 'reference',id,to_jsonb(removed),'duplicate reference' from removed;
create unique index unversioned_resource_reference on unresolved_resource_references(source_entity_id,field_path,kind_code,raw_resource_id)
 where source_revision_id is null;

-- Maintain compatibility with the editor's empty revision sentinel, but
-- enforce the normalized provenance key including version and namespace.
alter table mod_resource_bindings add unique(resource_id,mod_id);
alter table mod_resource_version_details add column owner_mod_id bigint,
 add column source_revision text generated always as (nullif(import_revision_id,'')) stored;
-- Backfilling ownership must not advance a user's optimistic token.
alter table mod_resource_version_details disable trigger advance_import_generation;
update mod_resource_version_details d set owner_mod_id=b.mod_id from mod_resource_bindings b where b.resource_id=d.resource_id;
alter table mod_resource_version_details enable trigger advance_import_generation;
alter table mod_resource_version_details alter column owner_mod_id set not null,
 add constraint detail_binding_owner foreign key(resource_id,owner_mod_id) references mod_resource_bindings(resource_id,mod_id) on delete cascade,
 add constraint detail_version_owner foreign key(owner_mod_id,version_id) references mod_content_versions(mod_id,id) on delete cascade,
 add constraint detail_lineage foreign key(source_revision,version_id,import_source_kind,import_source_namespace)
 references catalog_import_revisions(id,target_version_id,source_kind,source_namespace) deferrable initially deferred;
create or replace function advance_import_generation() returns trigger language plpgsql as $$
begin
 select mod_id into strict new.owner_mod_id from mod_resource_bindings where resource_id=new.resource_id;
 if new.projection_source='import' then new.import_generation:=gen_random_uuid()::text;
 else new.import_generation:='';end if;
 return new;
end $$;

update favorite_modpack_export_tasks set lease_token=gen_random_uuid()::text,lease_expires_at=now()
 where status='processing' and (lease_expires_at is null or btrim(lease_token)='');
update favorite_modpack_export_tasks set status='failed',error_code='RESULT_UNAVAILABLE',finished_at=now()
 where status='ready' and (result_file_id is null or result_sha256!~'^[0-9a-f]{64}$');
alter table favorite_modpack_export_tasks add constraint export_lease check(status<>'processing' or (lease_expires_at is not null and btrim(lease_token)<>'')),
 add constraint export_ready check(status<>'ready' or (result_file_id is not null and result_sha256 is not null and result_sha256~'^[0-9a-f]{64}$'));

create or replace function close_draft_generation() returns trigger language plpgsql as $$
declare d user_drafts;
begin
 if tg_op='DELETE' then
 if old.submitted_at is not null then return null;end if; d:=old;
 else
 if new.submitted_at is null or (tg_op='UPDATE' and old.submitted_at is not null) then return null;end if; d:=new;
 end if;
 insert into draft_generations(user_id,draft_key,generation)
 select d.user_id,d.draft_key,d.generation+1 where exists(select from users where id=d.user_id)
 on conflict(user_id,draft_key) do update set generation=greatest(draft_generations.generation,excluded.generation);
 return null;
end $$;
create function decrement_notification_actor() returns trigger language plpgsql as $$
begin
 update notifications set actor_count=greatest(0,actor_count-1) where id=old.notification_id;
 return null;
end $$;
create trigger remove_notification_actor after delete on notification_actors for each row execute function decrement_notification_actor();

create index outbox_publishing_expiry on nats_outbox(locked_at,id) where status='publishing';
create index presence_expiry on user_presence_sessions(last_active_at,session_hash);
drop index pending_email_reconciliation;
create index user_quota_history on ai_tasks(created_by,created_at) where quota_channel='user';
create index busy_upload_key on oss_upload_capabilities(object_key,max_expires_at);
create index busy_multipart_key on oss_multipart_sessions(object_key) where status not in ('aborted','completed');
create index busy_reservation_key on oss_user_upload_quota_reservations(object_key,expires_at);
create index busy_preparation_key on oss_upload_byte_bindings(upload_object_key) where status='preparing';
