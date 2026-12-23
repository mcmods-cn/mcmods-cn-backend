package database

// Every mutable observation belongs to a leased revision. The package owns
// immutable, byte-identical input shared by jobs and namespace revisions.
func importPipelineStatements() []string {
	return []string{
		`alter table catalog_import_jobs add column confirmation_expires_at timestamptz`,
		`create index import_confirmation_deadline on catalog_import_jobs(confirmation_expires_at,id) where status='confirmation_required'`,
		`create index import_jobs_creator_target on catalog_import_jobs(created_by,mod_id,target_version_id,created_at desc,id desc)`,
		`alter table catalog_import_revisions add column previous_revision_id text references catalog_import_revisions(id) on delete set null,
 add column baseline_captured boolean not null default false,add column complete_registries text[] not null default '{}',
 add column retired_at timestamptz,add column retain_media boolean not null default false`,
		`create index import_retired on catalog_import_revisions(retired_at,id) where not is_active and not retain_media`,
		`create table catalog_import_resource_aliases(
 revision_id text not null references catalog_import_revisions(id) on delete cascade,
 resource_id bigint not null references game_resources(entity_id) on delete cascade,
 raw_id text not null, primary key(revision_id,resource_id,raw_id))`,
		`alter table recipe_import_snapshots add column semantic_fingerprint text not null default ''`,
		`create table recipe_import_versions(
 revision_id text not null references catalog_import_revisions(id) on delete cascade,
 recipe_id bigint not null references recipes(entity_id) on delete cascade,version_code text not null,
 primary key(revision_id,recipe_id,version_code))`,
		`create index recipe_versions_lookup on recipe_import_versions(recipe_id,revision_id,version_code)`,
		`alter table mod_resource_version_details add column import_generation text not null default ''`,
		`create function advance_import_generation() returns trigger language plpgsql as $$
 begin
 if new.projection_source='import' then new.import_generation:=new_public_id();
 else new.import_generation:='';end if;
 return new;
 end $$`,
		`create trigger advance_import_generation before insert or update on mod_resource_version_details for each row execute function advance_import_generation()`,
		`create unique index metadata_source_inflight on mod_metadata_import_jobs(user_id,project_type,provider,md5(source_url)) where status in ('queued','running')`,
		`create index metadata_expired on mod_metadata_import_jobs(finished_at,id) where status in ('completed','failed')`,
		`create table catalog_package_capabilities(
 package_id text not null references catalog_import_packages(id) on delete cascade,
 capability_id text not null,status text not null,source text not null,data jsonb not null,
 primary key(package_id,capability_id))`,
		`insert into catalog_package_capabilities select distinct r.package_id,c.capability_id,c.status,c.source,c.data
 from catalog_import_capabilities c join catalog_import_revisions r on r.id=c.revision_id`,
		`drop table catalog_import_capabilities`,
		`create view catalog_import_capabilities as select r.id revision_id,c.capability_id,c.status,c.source,c.data
 from catalog_import_revisions r join catalog_package_capabilities c using(package_id)`,
		`alter table catalog_import_packages add column capability_document text`,
		`create table block_entity_meshes(
 revision_id text not null references catalog_import_revisions(id) on delete cascade,
 digest text not null, payload bytea not null check(octet_length(payload) between 1 and 16777216),
 primary key(revision_id,digest))`,
		`alter table block_entity_model_variants add column mesh_revision_id text, add column mesh_digest text,
 add foreign key(mesh_revision_id,mesh_digest) references block_entity_meshes(revision_id,digest) on delete cascade`,
	}
}
