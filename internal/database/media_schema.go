package database

func mediaSchemaStatements() []string {
	return []string{
		`create table oss_prefix_owners(prefix text primary key,location_id text not null)`,
		`create table catalog_media_keys(
 file_id bigint primary key references oss_files(id) on delete cascade,
 encoder text not null, width integer not null check(width>0),height integer not null check(height>0), digest text not null)`,
		`create index catalog_media_match on catalog_media_keys(digest,encoder,width,height,file_id)`,
		`create table catalog_media_holds(
 job_id text not null references catalog_import_jobs(id) on delete cascade, run_token text not null,
 file_id bigint not null references oss_files(id) on delete restrict, primary key(job_id,run_token,file_id))`,
		`create function release_catalog_holds() returns trigger language plpgsql as $$
 begin
 delete from catalog_media_holds where job_id=old.id and run_token=old.run_token;
 return null;end $$`,
		`create trigger release_catalog_holds after update of status,run_token on catalog_import_jobs for each row
 when(new.status not in ('validating','importing') or new.run_token<>old.run_token) execute function release_catalog_holds()`,
		`create function guard_catalog_derivative() returns trigger language plpgsql as $$
 begin
 if exists(select from catalog_media_keys where file_id=old.id) then
 if new.status='deleted' and (exists(select from catalog_import_media where oss_file_id=old.id) or exists(select from catalog_media_holds where file_id=old.id)) then
 raise exception 'catalog media is still referenced' using errcode='23503';
 end if;
 if (old.object_key,old.bucket,old.endpoint,old.sha256,old.size_bytes) is distinct from
 (new.object_key,new.bucket,new.endpoint,new.sha256,new.size_bytes) then raise exception 'immutable catalog media';end if;
 end if;
 return new;end $$`,
		`create trigger guard_catalog_derivative before update of status,object_key,bucket,endpoint,sha256,size_bytes on oss_files
 for each row when(old.status='active') execute function guard_catalog_derivative()`,
	}
}
