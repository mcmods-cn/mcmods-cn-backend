package database

func identitySchemaStatements() []string {
	return []string{
		`alter table email_verification_codes add column delivery text not null default 'delivered' check(delivery in ('pending','delivered','failed','superseded')),
add column settled_at timestamptz`,
		`create index verification_generation on email_verification_codes(email,purpose,id desc) where delivery='delivered'`,
		`create function revoke_launcher_sessions() returns trigger language plpgsql as $$
begin
 update yggdrasil_tokens set status='revoked', revoked_at=clock_timestamp() where user_id=new.id and status in ('active','stale');
 delete from yggdrasil_join_sessions where token_id in (select id from yggdrasil_tokens where user_id=new.id);
 return new;
end $$`,
		`create trigger user_auth_revokes_launcher after update on users for each row when (new.auth_version<>old.auth_version) execute function revoke_launcher_sessions()`,
		`create sequence role_edit_revision`,
		`alter table roles add column edit_revision bigint not null default nextval('role_edit_revision')`,
		`create function revise_role() returns trigger language plpgsql as $$
begin
 if tg_table_name='roles' then new.edit_revision=nextval('role_edit_revision');return new;end if;
 update roles set edit_revision=default where id=coalesce(new.role_id,old.role_id);
 return null;
end $$`,
		`create trigger role_revision before update of code,name,description,translations,weight,parents,status on roles for each row execute function revise_role()`,
		`create trigger role_rules_revision after insert or update or delete on role_permissions for each row execute function revise_role()`,
		`create table role_track_receipts(actor_id bigint not null references users on delete cascade,operation_id text not null,
 target_id bigint not null references users on delete cascade, track text not null,direction smallint not null,changed boolean not null,roles text[] not null, created_at timestamptz not null default clock_timestamp(),primary key(actor_id,operation_id))`,
		`alter table user_drafts add column payload_bytes integer generated always as (octet_length(payload::text)) stored,
 add column generation bigint not null default 1 check(generation>0),add column revision bigint not null default 1 check(revision>0),
 add column client_sequence bigint not null default 1 check(client_sequence>0),
 drop constraint user_drafts_submitted_status_check,add check(submitted_status in ('','pending','approved','rejected','conflicted','withdrawn'))`,
		`create table draft_generations(user_id bigint not null references users on delete cascade,draft_key text not null,generation bigint not null default 1,primary key(user_id,draft_key))`,
		`create function close_draft_generation() returns trigger language plpgsql as $$
begin
 if tg_op='DELETE' then
 update draft_generations set generation=generation+1 where user_id=old.user_id and draft_key=old.draft_key and generation=old.generation;
 elsif new.submitted_at is not null then
 update draft_generations set generation=generation+1 where user_id=new.user_id and draft_key=new.draft_key and generation=new.generation;
 end if;
 return null;
end $$`,
		`create trigger close_draft_generation after insert or update of submitted_at or delete on user_drafts for each row execute function close_draft_generation()`,
		`create table oauth_flows(flow_hash text primary key, provider text not null,client_id text not null,browser_hash text not null,next_path text not null,profile jsonb,expires_at timestamptz not null)`,
		`create index oauth_flow_expiry on oauth_flows(expires_at)`,
		`create table wechat_identities(alias text primary key,user_id bigint not null references users on delete cascade)`,
		`create unique index wechat_user_union on wechat_identities(user_id) where alias like 'union:%'`,
		`create table launcher_attempts(id bigint generated always as identity primary key,actor bigint,source text not null,started_at timestamptz not null default clock_timestamp())`,
		`create index launcher_attempt_user on launcher_attempts(actor,started_at)`,
		`create index launcher_attempt_source on launcher_attempts(source,started_at)`,
		`create index launcher_attempt_expiry on launcher_attempts(started_at)`,
		`create index launcher_session_serial on yggdrasil_tokens(user_id,id desc) where status in ('active','stale')`,
		`create index user_file_page on oss_files(uploader_id,created_at desc,id desc) where status='active'`,
		`alter table users add column message_receive_preference boolean`,
		`alter table oss_files add column png_animated boolean,add column png_checked_digest text`,
		`create table user_lifetime_experience(user_id bigint primary key references users(id) on delete cascade,total bigint not null check(total>=0))`,
		`create function add_lifetime_experience() returns trigger language plpgsql as $$
begin
 if new.amount_delta>0 then
 insert into user_lifetime_experience values(new.user_id,new.amount_delta)
 on conflict(user_id) do update set total=user_lifetime_experience.total+excluded.total;
 end if;
 return new;
end $$`,
		`create trigger add_lifetime_experience after insert on experience_transactions for each row execute function add_lifetime_experience()`,
		`insert into runtime_versions(name,version) values('unresolved_catalog',1)`,
		`create function bump_unresolved_version() returns trigger language plpgsql as $$
begin
update runtime_versions set version=version+1,updated_at=clock_timestamp() where name='unresolved_catalog' and xmin<>pg_current_xact_id()::xid;
return null;
end $$`,
		`create trigger bump_unresolved_version after insert or update or delete or truncate on unresolved_reference_catalog for each statement execute function bump_unresolved_version()`,
	}
}
