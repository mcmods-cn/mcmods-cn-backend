package database

const generation179Definition = "55bd504e507c05b1dd3f35b9363fa7d15321f8e56d5b95c522588467bbda3590"

func catalogAndServerDDL() []string {
	return []string{
		// Adjacent character pairs index CJK and punctuation. A residual literal
		// substring predicate removes false positives, including one-character terms.
		`create function catalog_search_grams(value text) returns text[] language sql immutable strict parallel safe as $$
 select array(select distinct substr(v,i,2) from (select lower(value) v) s cross join lateral generate_series(1,length(v)-1) i)
 $$`,
		`create function catalog_import_names(names jsonb) returns text language sql immutable strict parallel safe as $$
 select coalesce(string_agg(value,chr(31) order by key),'') from jsonb_each_text(names)
 $$`,
		`create index catalog_search_resources on game_resources using gin(catalog_search_grams(canonical_id))`,
		`create index catalog_tag_registry_key_folded on catalog_tags(lower(registry||':'||canonical_id),entity_id)`,
		`create index catalog_search_aliases on game_resource_aliases using gin(catalog_search_grams(alias_id))`,
		`create index catalog_search_tags on catalog_tags using gin(catalog_search_grams(canonical_id))`,
		`create index catalog_search_translations on content_localizations using gin(catalog_search_grams(name)) where catalog_entity_id is not null and review_status='approved'`,
		`create index catalog_search_imports on resource_import_snapshots using gin(catalog_search_grams(catalog_import_names(names)))`,
		`create index catalog_name_search_prefix on content_localizations(lower(name) text_pattern_ops) where catalog_entity_id is not null and review_status='approved'`,
		`drop index idx_minecraft_servers_search`,
		`create index idx_minecraft_servers_search on minecraft_servers using gin(to_tsvector('simple',name||' '||short_description||' '||body_markdown||' '||last_motd))`,
		`create index minecraft_server_name_grams on minecraft_servers using gin(catalog_search_grams(name))`,
		`create table minecraft_server_icons(digest text primary key check(digest ~ '^[0-9a-f]{64}$'),png bytea not null check(octet_length(png) between 1 and 32768))`,
		`alter table minecraft_servers drop column icon_data_uri,
 add column icon_digest text references minecraft_server_icons(digest),
 add column profile_version bigint not null default 1 check(profile_version>0),
 add column last_complete_at timestamptz,add column detected_modded boolean not null default false`,
		`create index minecraft_server_icon_refs on minecraft_servers(icon_digest) where icon_digest is not null`,
		`create table minecraft_server_profile_revisions(
 server_id bigint not null references minecraft_servers(id) on delete cascade,
 version bigint not null check(version>0),snapshot jsonb not null check(jsonb_typeof(snapshot)='object'),
 actor_id bigint references users(id) on delete set null,created_at timestamptz not null default now(),primary key(server_id,version))`,
		`create index minecraft_server_profile_actor on minecraft_server_profile_revisions(actor_id)`,
		`create or replace trigger trg_search_servers after insert or delete on minecraft_servers for each row execute function enqueue_search_index_root('server')`,
		`create trigger trg_search_server_changes after update of public_id,name,short_description,body_markdown,last_motd,primary_tag,languages,minecraft_versions,loader,modded,last_online,has_whitelist,online_mode,review_status,created_at,updated_at on minecraft_servers
 for each row when((old.public_id,old.name,old.short_description,old.body_markdown,old.last_motd,old.primary_tag,old.languages,old.minecraft_versions,old.loader,old.modded,old.last_online,old.has_whitelist,old.online_mode,old.review_status,old.created_at,old.updated_at)
 is distinct from (new.public_id,new.name,new.short_description,new.body_markdown,new.last_motd,new.primary_tag,new.languages,new.minecraft_versions,new.loader,new.modded,new.last_online,new.has_whitelist,new.online_mode,new.review_status,new.created_at,new.updated_at))
 execute function enqueue_search_index_root('server')`,
		`create or replace trigger trg_admin_project_catalog_servers after update of public_id,name,short_description,address,review_status,submitted_by,updated_at,published_at on minecraft_servers
 for each row execute function refresh_admin_project_catalog_from_project('minecraft_server')`,

		`alter table catalog_import_job_artifacts
 add column upload_token uuid, add column upload_until timestamptz, add column uploaded_at timestamptz,
 add column cleanup_reason text, add check ((upload_token is null)=(upload_until is null))`,
		`alter table recipe_template_slots drop constraint recipe_template_slots_template_id_ordinal_key,
 add constraint recipe_template_slots_template_id_ordinal_key unique(template_id,ordinal) deferrable initially deferred`,
	}
}
