package database

// Current development catalog only. Released installation inputs are frozen.
func storageLifecycleStatements() []string {
	return []string{
		`create function oss_location_id(bucket text,endpoint text) returns text language sql immutable strict parallel safe as $$
          select encode(sha256(convert_to(lower(trim(bucket)),'UTF8')||decode('00','hex')||convert_to(rtrim(lower(endpoint),'/'),'UTF8')),'hex')$$`,
		`alter table oss_files add column api_endpoint text not null default '',
 add column use_cname boolean not null default false,
 add column location_id text generated always as (oss_location_id(bucket,api_endpoint)) stored`,
		`create index idx_oss_files_catalog on oss_files(created_at desc,id desc)`,
		`create index idx_oss_files_hash_effective on oss_files(sha256,(coalesce(nullif(source_size_bytes,0),size_bytes)),bucket,created_at,id) where status='active' and source_hash_verified`,
		`create table oss_upload_intents(
        object_key text primary key, owner_id bigint not null check(owner_id>0),
        bucket text not null,endpoint text not null,region text not null,use_cname boolean not null,
        upload_id text not null,scope text not null,category text not null,source text not null,
        original_name text not null,content_type text not null,sha256 text not null check(sha256 ~ '^[0-9a-f]{64}$'),
        size_bytes bigint not null check(size_bytes between 1 and 2147483648),
        state text not null default 'issued' check(state in ('issued','adopted','retired','quarantined')),
        cleanup_after timestamptz not null,created_at timestamptz not null default now())`,
		`create index oss_intent_cleanup on oss_upload_intents(cleanup_after,object_key) where state in ('issued','quarantined')`,
		`alter table report_evidence add column scan_retired boolean not null default false`,
		`alter table oss_multipart_sessions add column merge_uncertain boolean not null default false`,
		`alter table oss_object_deletion_outbox add column outcome text not null default '',add column remote_started_at timestamptz,
 add column legacy_source_binding_id uuid unique references oss_upload_byte_bindings(id) on delete restrict,
 add constraint oss_deletion_single_raw_role check(num_nonnulls(raw_upload_binding_id,legacy_source_binding_id)<=1)`,
		`alter table oss_upload_byte_bindings add column reconcile_hold text not null default '',add column absent_checks integer not null default 0,add column repair_token text not null default '',add column repair_until timestamptz,add column raw_role text not null default 'source' check(raw_role in ('source','stored'))`,
		`create index oss_delete_barrier on oss_object_deletion_outbox(bucket,object_key) where remote_started_at is not null`,
		`create table oss_raw_retirements(object_key text primary key,binding_id uuid not null,action_id uuid unique,created_at timestamptz not null default now(),removed_at timestamptz)`,
		// Shared striped locks bound lock-table usage even for bulk inserts.
		// Retirement is exclusive, with a fresh snapshot for the final lookup.
		`create function oss_lock_retirement_key(k text,retiring boolean) returns void language plpgsql as $lock$
 begin
  if retiring then perform pg_advisory_xact_lock(740004,hashtext(k)&255);
  else perform pg_advisory_xact_lock_shared(740004,hashtext(k)&255); end if;
 end $lock$`,
		`create function oss_guard_retired_key() returns trigger language plpgsql as $guard$
 begin
  perform oss_lock_retirement_key(new.object_key,false);
  if exists(select from oss_raw_retirements where object_key=new.object_key) or
    exists(select from oss_object_deletion_outbox where bucket=new.bucket and object_key=new.object_key and remote_started_at is not null)
  then
    raise exception 'retired OSS key' using errcode='23514';
  end if;
  return new;
 end $guard$`,
		`create trigger oss_file_live_key before insert or update of object_key,bucket,status on oss_files for each row when(new.status<>'deleted') execute function oss_guard_retired_key()`,
		`create trigger oss_issued_live_key before insert or update of object_key on oss_upload_intents for each row execute function oss_guard_retired_key()`,
		`create index oss_active_raw_due on oss_upload_intents(cleanup_after,object_key) where state='adopted'`,
		`create index oss_binding_fresh_cleanup on oss_upload_byte_bindings(lease_expires_at,id) where status='cleanup_pending' and file_id is null`,
		`create index oss_retirement_due on oss_upload_byte_bindings(created_at,id) where status='committed'`,
		`create index oss_queue_updated on oss_object_deletion_outbox(status,updated_at desc,id desc) where status<>'dead'`,
		`drop index idx_oss_multipart_sessions_dead`,
		`create index idx_oss_multipart_sessions_dead on oss_multipart_sessions(dead_at desc nulls last,id desc) where status='dead'`,
		`drop index idx_oss_rehome_jobs_dead`,
		`create index idx_oss_rehome_jobs_dead on oss_rehome_jobs(dead_at desc nulls last,id desc) where status='dead'`,
		`create index oss_session_updated on oss_multipart_sessions(status,updated_at desc,id desc) where status<>'dead'`,
		`create index oss_move_updated on oss_rehome_jobs(status,updated_at desc,id desc) where status<>'dead'`,
		`create index if not exists oss_binding_live_sealed on oss_upload_byte_bindings(bucket,endpoint,sealed_source_key) where status in ('preparing','committed')`,
		`create index if not exists oss_binding_live_stored on oss_upload_byte_bindings(bucket,endpoint,stored_object_key) where status in ('preparing','committed')`,
	}
}
