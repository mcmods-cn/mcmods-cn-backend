package database

func mediaPublicationStatements() []string {
	return []string{
		`create table site_logo_assets(
 file_id bigint primary key references oss_files(id) on delete cascade,
 creator_id bigint references users(id) on delete set null,
 published boolean not null default false,
 created_at timestamptz not null default now())`,
		`create index site_logo_creator on site_logo_assets(creator_id)`,
		`alter table site_page_translations add column published_revision bigint not null default 0,add column published_title text,add column published_body text`,
		`alter table site_changelog_translations add column revision bigint not null default 1,add column published_revision bigint not null default 0,add column published_title text,add column published_body text,add column published_summary text not null default ''`,
		`create function site_translation_publish() returns trigger language plpgsql as $$
 begin
 if new.status='published' then
 new.published_title:=new.title;
 new.published_body:=new.body_markdown;
 new.published_revision:=new.revision;
 elsif new.published_revision=0 then
 new.published_title:=null;
 new.published_body:=null;
 end if;
 return new;
 end $$`,
		`create trigger about_publish before insert or update on site_page_translations for each row execute function site_translation_publish()`,
		`create trigger changelog_publish before insert or update on site_changelog_translations for each row execute function site_translation_publish()`,
		`create index site_changelog_live on site_changelog_translations(changelog_id,locale) where published_revision>0`,
		`alter table blueprints add column forced_review_reason text not null default ''`,
		`alter table blueprint_job_artifacts add column retire_at timestamptz,add column legal_hold boolean not null default false`,
		`create index blueprint_retire_due on blueprint_job_artifacts(retire_at,id) where status='active' and retire_at is not null and not legal_hold`,
		`create function schedule_blueprint_retirement() returns trigger language plpgsql as $$
 begin
  if new.status='deleted' and old.status<>'deleted' then
   update blueprint_job_artifacts set retire_at=coalesce(retire_at,now()+interval '7 days') where blueprint_id=new.id and status='active';
  elsif old.cover_file_id is distinct from new.cover_file_id then
   update blueprint_job_artifacts set retire_at=case when file_id=new.cover_file_id then null else now()+interval '7 days' end
    where file_id in(old.cover_file_id,new.cover_file_id) and blueprint_id=new.id and status='active' and role='cover';
  end if;
  return new;
 end $$`,
		`create trigger blueprint_retirement after update of status,cover_file_id on blueprints for each row execute function schedule_blueprint_retirement()`,
		`create index skin_assets_owner_created on skin_assets(owner_id,created_at desc)`,
		`create table skin_texture_locations (
    blob_hash text not null references skin_texture_blobs(hash) on delete cascade,
    file_id bigint primary key references oss_files(id),
    unique(blob_hash,file_id))`,
	}
}
