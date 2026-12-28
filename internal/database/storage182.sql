-- Offline cutover, after all old workers have stopped.
alter table oss_files add column raster_digest text not null default '',
 add column candidate_after timestamptz, add column candidate_hold text not null default '',
 add column quota_owner bigint, add column admitted_at timestamptz;
alter table oss_upload_intents add column draft_public_id text not null default '',
 add column transform_version int not null default 1, add column retirement_hold text not null default '';
alter table oss_object_deletion_outbox add column restored_at timestamptz,
 add column restoration_generation bigint not null default 0,
 add column planned_bytes bigint not null default 0 check(planned_bytes>=0), add column put_token text,add column put_until timestamptz;
create index oss_candidate_due on oss_files(candidate_after,id) where candidate_after is not null and status='active';
create index oss_claim_raw on oss_object_deletion_outbox((coalesce(raw_upload_binding_id,legacy_source_binding_id) is not null),next_attempt_at,id) where status in ('pending','processing');
create index oss_active_preparation on oss_upload_byte_bindings(bucket,endpoint,upload_object_key,lease_expires_at) where status='preparing';
create index oss_held_receipts on oss_upload_byte_bindings(lease_expires_at,id) where reconcile_hold<>'';
create index oss_binding_source on oss_upload_byte_bindings(sealed_source_key) where status='committed';
create index oss_binding_destination on oss_upload_byte_bindings(stored_object_key) where status='committed';
create index oss_late_source on oss_upload_byte_bindings(sealed_source_key) where status='discarded' and file_id is null;
create index oss_late_destination on oss_upload_byte_bindings(stored_object_key) where status='discarded' and file_id is null;
create index oss_binding_input on oss_upload_byte_bindings(upload_object_key);
create index oss_pending_retirements on oss_upload_intents(cleanup_after) where retirement_hold<>'';

-- Canonicalize tuple spellings together. Uniqueness conflicts abort the migration.
do $canonical$
declare t text;
begin
 foreach t in array array['oss_files','oss_upload_intents','oss_upload_byte_bindings','oss_upload_capabilities','oss_multipart_sessions','oss_object_deletion_outbox','oss_upload_maintenance_actions'] loop
 execute format('update %I set endpoint=rtrim(lower(endpoint),''/'') where endpoint<>rtrim(lower(endpoint),''/'')',t);
 end loop;
end $canonical$;
update oss_files set api_endpoint=rtrim(lower(api_endpoint),'/') where api_endpoint<>rtrim(lower(api_endpoint),'/');
update oss_upload_byte_bindings set file_endpoint=rtrim(lower(file_endpoint),'/') where file_endpoint<>rtrim(lower(file_endpoint),'/');
update oss_upload_intents i set draft_public_id=b.public_id from blueprints b where i.state='issued' and b.original_object_key=i.object_key and b.owner_id=i.owner_id;
update oss_files f set quota_owner=f.uploader_id,admitted_at=f.created_at
 where exists(select from oss_upload_byte_bindings b join oss_upload_intents i on i.object_key=b.upload_object_key
 where b.file_id=f.id and b.status='committed' and (i.scope='user' or i.source='project_download'))
 or f.category like 'user/%' or f.source='project_download';
create index oss_charge_owner on oss_files(quota_owner,admitted_at) include(size_bytes,source_size_bytes,status);
-- Daily ingress is immutable even after quarantine or deletion. A quarantine
-- reserves its storage until retirement so reactivation cannot bypass admission.
create table oss_daily_ingress(owner_id bigint,day date,source_bytes bigint not null,stored_bytes bigint not null,primary key(owner_id,day));
insert into oss_daily_ingress select quota_owner,(admitted_at at time zone 'UTC')::date,sum(coalesce(nullif(source_size_bytes,0),size_bytes)),sum(size_bytes)
 from oss_files where quota_owner is not null group by 1,2;
create function oss_admission_charge() returns trigger language plpgsql as $$
begin
 if new.quota_owner is not null then
 insert into oss_daily_ingress values(new.quota_owner,(new.admitted_at at time zone 'UTC')::date,coalesce(nullif(new.source_size_bytes,0),new.size_bytes),new.size_bytes)
 on conflict(owner_id,day) do update set source_bytes=oss_daily_ingress.source_bytes+excluded.source_bytes,stored_bytes=oss_daily_ingress.stored_bytes+excluded.stored_bytes;
 end if;
 return null;
end $$;
create trigger oss_ingress after insert on oss_files for each row execute function oss_admission_charge();

-- Backfill from cutover, never assume an undated revision is already expired.
update catalog_import_revisions set retired_at=now() where not is_active and status in ('rejected','superseded') and retired_at is null;
create function date_catalog_retirement() returns trigger language plpgsql as $$
begin
 if not new.is_active and new.status in ('rejected','superseded') then
 new.retired_at=coalesce(old.retired_at,new.retired_at,clock_timestamp());
 end if;
 return new;
end $$;
create trigger date_catalog_retirement before insert or update on catalog_import_revisions for each row execute function date_catalog_retirement();
alter table catalog_import_revisions add constraint retired_media_dated check(is_active or status not in ('rejected','superseded') or retired_at is not null);

-- Last-use checks for provisional and replaceable direct uploads.
update oss_files set candidate_after=now()+interval '30 days' where status='active' and
 (source='project_download' or source like 'blueprint_cover:%' or category like 'project/blueprints/%/files/releases/original'
 or category like 'project/%/files/imports/%' or (category like 'project/%' and source like 'creator_avatar:%'));
-- Materialized literal references. Use complete generated raw leaf identities,
-- never a digest match between unrelated upload tickets. Ambiguous legacy
-- names remain subject to offline inspection. FK owners are checked separately.
create table oss_literal_refs(token text primary key,uses bigint not null check(uses>=0), retired boolean not null default false, check(not retired or uses=0));
create function oss_literal_tokens(doc text,table_name text) returns setof text language sql immutable strict as $$
 select distinct x[1] from regexp_matches(replace(replace(lower(doc),'%2f','/'),'\/','/'),
 '([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}|[0-9a-f]{64}|\m[a-z0-9]{9}\M)','g') x where table_name<>'content_revisions'
 union select 'raw:'||x[1] from regexp_matches(replace(replace(lower(doc),'%2f','/'),'\/','/'),
 'v2/[a-f0-9]{64}/raw/(?:[a-z0-9._~-]+/)*([a-f0-9-]{36})','g') x
$$;
-- An upsert and CHECK on the same token serialize adoption and retirement,
-- including a writer that started before the retirement committed.
create function oss_retire_literal() returns trigger language plpgsql as $$
declare leaf text;
begin
 leaf=substring(new.object_key from '/v2/[0-9a-f]{64}/raw/(?:[^/]+/)*([0-9a-f-]{36})');
 if leaf is not null then
 insert into oss_literal_refs(token,uses,retired) values('raw:'||leaf,0,true)
 on conflict(token) do update set retired=true;
 end if;
 return null;
end $$;
create trigger oss_retire_literal after insert on oss_raw_retirements for each row execute function oss_retire_literal();
create function oss_literal_change() returns trigger language plpgsql as $$
declare old_doc text; new_doc text; r record;
begin
 if tg_op<>'INSERT' then old_doc=to_jsonb(old)::text;end if;
 if tg_op<>'DELETE' then new_doc=to_jsonb(new)::text;end if;
 for r in select token,sum(delta) d from (
 select oss_literal_tokens(old_doc,tg_table_name) token,-1 delta union all select oss_literal_tokens(new_doc,tg_table_name),1
 ) v group by token having sum(delta)<>0 order by token loop
 if r.d>0 then
 insert into oss_literal_refs values(r.token,1) on conflict(token) do update set uses=oss_literal_refs.uses+1;
 else
 update oss_literal_refs set uses=uses-1 where token=r.token;
 end if;
 end loop;
 return null;
end $$;
do $refs$
declare t text;
begin
 for t in select relname from pg_class where relnamespace=current_schema()::regnamespace and relkind in ('r','p') and not relispartition
 and relname in ('content_localizations','community_post_translations','knowledge_pages','site_page_translations','minecraft_server_profile_revisions','mod_content_section_localizations','mod_content_template_localizations','mod_resource_version_detail_localizations','project_changelog_localizations','simple_project_localizations','site_changelog_translations','report_snapshots','user_drafts','content_revisions','mods','modpacks','simple_projects','creators','community_posts','comments','markdown_playground_drafts','minecraft_servers','direct_messages','mod_contents','mod_content_revisions','project_editor_applications','creator_claims','users','change_requests') loop
 execute format('insert into oss_literal_refs select token,count(*) from %I t cross join lateral oss_literal_tokens(to_jsonb(t)::text,%L) token group by token on conflict(token) do update set uses=oss_literal_refs.uses+excluded.uses',t,t);
 execute format('create trigger oss_literal_change after insert or update or delete on %I for each row execute function oss_literal_change()',t);
 end loop;
end $refs$;

create table skin_invalidation(asset_id bigint primary key,generation bigint not null,queued_at timestamptz not null default now());
create index skin_invalidation_due on skin_invalidation(queued_at,asset_id);
create index skin_wardrobe_asset_users on skin_wardrobe(asset_id,user_id);
create function enqueue_skin_invalidation() returns trigger language plpgsql as $$
begin
 insert into skin_invalidation(asset_id,generation) values(new.id,1)
 on conflict(asset_id) do update set generation=skin_invalidation.generation+1,queued_at=now();
 return null;
end $$;
create trigger enqueue_skin_invalidation after update of status,model,visibility,review_status on skin_assets for each row
 when ((old.status,old.model,old.visibility,old.review_status) is distinct from (new.status,new.model,new.visibility,new.review_status))
 execute function enqueue_skin_invalidation();
create table oss_mirror_slots(id integer primary key,token text,deadline timestamptz);
insert into oss_mirror_slots(id) select generate_series(1,4);

create table oss_charged_usage(owner_id bigint primary key,source_bytes bigint not null check(source_bytes>=0),stored_bytes bigint not null check(stored_bytes>=0));
insert into oss_charged_usage select quota_owner,sum(coalesce(nullif(source_size_bytes,0),size_bytes)),sum(size_bytes)
 from oss_files where quota_owner is not null and status<>'deleted' group by quota_owner;
create function maintain_charged_storage() returns trigger language plpgsql as $$
begin
 if tg_op='UPDATE' and old.status='deleted' and new.status<>'deleted' and old.quota_owner is not null then
 raise exception 'retired upload needs fresh admission' using errcode='23514';
 end if;
 if tg_op<>'INSERT' and old.quota_owner is not null and old.status<>'deleted' then
 update oss_charged_usage set source_bytes=source_bytes-coalesce(nullif(old.source_size_bytes,0),old.size_bytes),stored_bytes=stored_bytes-old.size_bytes where owner_id=old.quota_owner;
 end if;
 if tg_op<>'DELETE' and new.quota_owner is not null and new.status<>'deleted' then
 insert into oss_charged_usage values(new.quota_owner,coalesce(nullif(new.source_size_bytes,0),new.size_bytes),new.size_bytes)
 on conflict(owner_id) do update set source_bytes=oss_charged_usage.source_bytes+excluded.source_bytes,stored_bytes=oss_charged_usage.stored_bytes+excluded.stored_bytes;
 end if;
 return null;
end $$;
create trigger maintain_charged_storage after insert or delete or update of quota_owner,status,size_bytes,source_size_bytes on oss_files for each row execute function maintain_charged_storage();

-- One estimate per immutable physical key, independent of logical aliases.
-- An issued grant is charged at its ceiling until absence is acknowledged.
create table oss_object_inventory(k text primary key,loc text not null,role text not null,n bigint not null check(n>=0),pending boolean not null default false);
create table oss_storage_totals(loc text,role text,shard int,bytes bigint not null,waiting bigint not null,primary key(loc,role,shard));
create function oss_storage_delta() returns trigger language plpgsql as $$
begin
 if tg_op<>'INSERT' then
 update oss_storage_totals set bytes=bytes-old.n,waiting=waiting-case when old.pending then old.n else 0 end
 where loc=old.loc and role=old.role and shard=(hashtext(old.k)&63);
 end if;
 if tg_op<>'DELETE' then
 insert into oss_storage_totals values(new.loc,new.role,hashtext(new.k)&63,new.n,case when new.pending then new.n else 0 end)
 on conflict(loc,role,shard) do update set bytes=oss_storage_totals.bytes+excluded.bytes,waiting=oss_storage_totals.waiting+excluded.waiting;
 end if;
 return null;
end $$;
create trigger oss_storage_delta after insert or update or delete on oss_object_inventory for each row execute function oss_storage_delta();
insert into oss_object_inventory(k,loc,role,n) select object_key,location_id,case when status='pending' then 'candidate' else 'stored' end,size_bytes from oss_files;
insert into oss_object_inventory(k,loc,role,n) select object_key,oss_location_id(bucket,endpoint),case state when 'issued' then 'issued' else 'raw' end,size_bytes from oss_upload_intents on conflict do nothing;
insert into oss_object_inventory(k,loc,role,n) select role.k,oss_location_id(b.bucket,b.endpoint),case b.status when 'committed' then role.kind else 'candidate' end,role.n
 from oss_upload_byte_bindings b cross join lateral (values(b.upload_object_key,'raw',b.declared_size_bytes),(b.sealed_source_key,'source',b.declared_size_bytes),(b.stored_object_key,'stored',coalesce(nullif(b.stored_verified_size_bytes,0),b.declared_size_bytes))) role(k,kind,n) where role.k<>'' on conflict do nothing;
insert into oss_object_inventory(k,loc,role,n) select a.source_key,oss_location_id(b.bucket,b.endpoint),'raw',b.source_verified_size_bytes from oss_upload_maintenance_actions a join oss_upload_byte_bindings b on b.id=a.binding_id where a.operation='promote' and a.state='promoted' and a.source_key<>a.target_key on conflict do nothing;
delete from oss_object_inventory i where exists(select from oss_object_deletion_outbox where object_key=i.k and outcome='removed') or exists(select from oss_raw_retirements where object_key=i.k and removed_at is not null);
update oss_object_inventory i set pending=true where exists(select from oss_object_deletion_outbox where object_key=i.k and status<>'completed');
create function oss_inventory_receipt() returns trigger language plpgsql as $$
declare l text;
begin
 if tg_table_name='oss_files' then
 insert into oss_object_inventory(k,loc,role,n,pending) values(new.object_key,new.location_id,case when new.status='pending' then 'candidate' else 'stored' end,new.size_bytes,new.status='deleted')
 on conflict(k) do update set role=excluded.role,n=excluded.n,pending=excluded.pending;
 elsif tg_table_name='oss_upload_intents' then
 insert into oss_object_inventory(k,loc,role,n) values(new.object_key,oss_location_id(new.bucket,new.endpoint),case new.state when 'issued' then 'issued' else 'raw' end,new.size_bytes)
 on conflict(k) do update set role=excluded.role;
 elsif tg_table_name='oss_upload_byte_bindings' then
 l=oss_location_id(new.bucket,new.endpoint);
 if tg_op='UPDATE' and old.status='preparing' and old.stored_object_key<>old.sealed_source_key
 and old.stored_object_key<>new.stored_object_key then
 -- The converter fell back to its original before dispatch.
 delete from oss_object_inventory where k=old.stored_object_key and role='candidate' and not pending;
 end if;
 if new.status in ('preparing','committed') then
 insert into oss_object_inventory(k,loc,role,n) values(new.sealed_source_key,l,case new.status when 'committed' then 'source' else 'candidate' end,new.declared_size_bytes)
 on conflict(k) do update set role=case when oss_object_inventory.role='stored' then 'stored' else excluded.role end;
 if new.stored_object_key<>new.sealed_source_key and new.stored_object_key<>'' then
 insert into oss_object_inventory(k,loc,role,n) values(new.stored_object_key,l,'candidate',new.declared_size_bytes) on conflict do nothing;
 end if;
 end if;
 elsif tg_table_name='oss_raw_retirements' then
 if new.removed_at is not null then delete from oss_object_inventory where k=new.object_key;end if;
 elsif tg_op='DELETE' then
 update oss_object_inventory set pending=false where k=old.object_key;
 elsif new.outcome='removed' then
 delete from oss_object_inventory where k=new.object_key;
 else
 if new.planned_bytes>0 and tg_op='INSERT' then
 insert into oss_object_inventory(k,loc,role,n) values(new.object_key,oss_location_id(new.bucket,new.endpoint),'candidate',new.planned_bytes) on conflict do nothing;
 end if;
 update oss_object_inventory set pending=new.status<>'completed' where k=new.object_key;
 end if;
 return null;
end $$;
create trigger oss_inventory_files after insert or update of object_key,status on oss_files for each row execute function oss_inventory_receipt();
create trigger oss_inventory_intents after insert or update of state on oss_upload_intents for each row execute function oss_inventory_receipt();
create trigger oss_inventory_binding after insert or update of status,stored_object_key on oss_upload_byte_bindings for each row execute function oss_inventory_receipt();
create trigger oss_inventory_delete after insert or delete or update of outcome,status on oss_object_deletion_outbox for each row execute function oss_inventory_receipt();
create trigger oss_inventory_raw after update of removed_at on oss_raw_retirements for each row execute function oss_inventory_receipt();
create index oss_unsettled_parts on oss_multipart_sessions(created_at,id) include(size_bytes) where status not in ('aborted','completed');

-- Count each immutable key once. A capacity row serializes competing admissions
-- for this location only. Backfill is unconstrained and releases always succeed.
create table oss_storage_capacity(loc text primary key,used_bytes bigint not null check(used_bytes>=0),
 limit_bytes bigint not null default 1099511627776 check(limit_bytes>=0));
insert into oss_storage_capacity(loc,used_bytes) select loc,sum(bytes) from oss_storage_totals group by loc;
create function oss_physical_admission() returns trigger language plpgsql as $$
declare delta bigint; cap bigint; total bigint;
begin
 if tg_op='DELETE' or (tg_op='UPDATE' and old.loc<>new.loc) then
 update oss_storage_capacity set used_bytes=used_bytes-old.n where loc=old.loc;
 end if;
 if tg_op='DELETE' then return null;end if;
 delta=new.n-case when tg_op='UPDATE' and old.loc=new.loc then old.n else 0 end;
 if delta=0 then return null;end if;
 insert into oss_storage_capacity(loc,used_bytes) values(new.loc,0) on conflict do nothing;
 update oss_storage_capacity set used_bytes=used_bytes+delta where loc=new.loc returning used_bytes,limit_bytes into total,cap;
 if delta>0 and total>cap then
 raise exception 'storage capacity exhausted' using errcode='23514',constraint='oss_physical_capacity';
 end if;
 return null;
end $$;
create trigger oss_capacity after insert or update or delete on oss_object_inventory for each row execute function oss_physical_admission();
create table oss_inventory_scan(loc text primary key,root text not null,marker text not null default '',
 scanned bigint not null default 0,unknown_bytes bigint not null default 0,mismatches bigint not null default 0,
 provider_bytes bigint,untracked_bytes bigint,size_conflicts bigint,completed_at timestamptz,
 next_scan timestamptz not null default now(),lease text,deadline timestamptz);
