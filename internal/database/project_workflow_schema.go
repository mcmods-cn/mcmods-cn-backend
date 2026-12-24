package database

func projectWorkflowDDL() []string {
	statements := []string{
		`create index project_editor_history_idx on project_editor_applications(target_route_id,user_id,created_at desc,id desc)`,
		`alter table project_update_notification_tasks add column failure_count bigint not null default 0,add column generation bigint not null default 0`,
		`create table project_update_batches (
        project_route_id bigint not null references public_routes(id) on delete cascade,
        publication_batch_id text not null,
        event_id bigint not null references project_update_events(id) on delete cascade,
        revision_id bigint references content_revisions(id) on delete restrict,
        primary key(project_route_id,publication_batch_id))`,
		`create index project_update_batches_event_idx on project_update_batches(event_id)`,

		`create index simple_projects_features_gin on simple_projects using gin(features)`,
		`create index simple_projects_loaders_gin on simple_projects using gin(loaders)`,
	}
	statements = append(statements, automationRunDDL()...)
	statements = append(statements, projectFileLifecycleDDL()...)
	return append(statements, projectGalleryDDL()...)
}

const generation178Definition = "3b8226a41ffa04fbf7e5d67a49ba6c97e65be9c78884434594a416e5ba6dbd3f"

func projectWorkflowUpgradeDDL() []string {
	// The history indexes and the non-null mirror index now cover these FKs.
	statements := append(projectWorkflowDDL(), `drop index if exists
       idx_fk_project_editor_applications_project_editor_appl_fcc4e436,
       idx_fk_project_auto_update_runs_project_auto_update_ru_9882b61b,
       idx_fk_mirrored_project_files_mirrored_project_files_o_efbab52a`,
		`insert into project_update_batches(project_route_id,publication_batch_id,event_id,revision_id)
        select project_route_id,publication_batch_id,id,revision_id from project_update_events`)
	for _, spec := range [][2]string{{"mod_gallery_images", "mod_id"}, {"modpack_gallery_images", "modpack_id"}, {"simple_project_gallery_images", "project_id"}} {
		statements = append(statements, `insert into project_gallery_owners(file_id,gallery_table,project_id,image_public_id) select oss_file_id,'`+spec[0]+`',`+spec[1]+`,public_id from `+spec[0])
	}
	return statements
}

func automationRunDDL() []string {
	return []string{
		`alter table project_auto_update_settings add column execution_generation bigint not null default 1`,
		`alter table project_external_sources add column game_versions text[] not null default '{}',add column binding_generation bigint not null default 1`,
		`alter table project_auto_update_runs
      add column trigger_kind text not null default 'manual' check(trigger_kind in ('manual','scheduled')),
      add column source_type text not null default '',add column external_id text not null default '',
      add column source_id bigint,add column binding_generation bigint,add column execution_generation bigint,
      add column checkpoint jsonb not null default '{}',add column completed_batches integer not null default 0`,
		`create index project_runs_history on project_auto_update_runs(setting_id,created_at desc,id desc)`,
		`create index project_runs_recent on project_auto_update_runs(created_at desc,id desc)`,
		`create index project_settings_recent on project_auto_update_settings(updated_at desc,id desc)`,
		`create function project_execution_generation() returns trigger language plpgsql as $$
    begin
      if tg_table_name='project_external_sources' then
        if (new.external_project_id,new.game_versions) is distinct from (old.external_project_id,old.game_versions) then
            new.binding_generation:=old.binding_generation+1;
        end if;
      elsif (new.source_type,new.license_override,new.license_override_reason,new.license_override_source)
         is distinct from (old.source_type,old.license_override,old.license_override_reason,old.license_override_source) then
         new.execution_generation:=old.execution_generation+1;
      end if;
      return new;
    end $$`,
		`create trigger execution_generation before update on project_auto_update_settings for each row execute function project_execution_generation()`,
		`create trigger binding_generation before update on project_external_sources for each row execute function project_execution_generation()`,
		`create function snapshot_project_run() returns trigger language plpgsql as $$
    begin
      select coalesce(s.source_type,''),s.execution_generation into new.source_type,new.execution_generation
          from project_auto_update_settings s where s.id=new.setting_id for share;
      select b.id,b.binding_generation,b.external_project_id into new.source_id,new.binding_generation,new.external_id
          from project_external_sources b join project_auto_update_settings s on s.project_route_id=b.project_route_id
          where s.id=new.setting_id and b.source_type=new.source_type for share of b;
      new.external_id:=coalesce(new.external_id,'');
      return new;
    end $$`,
		`create trigger project_run_identity before insert on project_auto_update_runs for each row execute function snapshot_project_run()`,
		`alter table mirrored_project_files add column promote_attempts integer not null default 0,
        add column promote_after timestamptz not null default '-infinity',add column promote_error text not null default ''`,
		`create index mirror_promote_due on mirrored_project_files(promote_after,id) where status in ('scanning','ready','failed')`,
		`create index mirror_content_identity on mirrored_project_files(project_route_id,source_type,file_sha256,byte_size,license_spdx_id)`,
		`create table project_release_cache(
        source_key text not null,file_id text not null,source_version text not null,body text,
        next_check_at timestamptz not null,failures integer not null default 0,last_error text not null default '',
        primary key(source_key,file_id))`,
		`create index release_cache_recheck on project_release_cache(next_check_at)`,
	}
}

func projectFileLifecycleDDL() []string {
	return []string{
		`alter table mirrored_project_files add column license_boundary text not null default ''`,
		`alter table project_files drop constraint project_files_project_type_project_internal_id_oss_file_id_key,
       add column mirror_id bigint unique references mirrored_project_files(id) on delete cascade,
       add column retain_until timestamptz,add column released_at timestamptz,add column check_after timestamptz,
       add constraint project_file_retention_check check(status='deleted' or (retain_until is null and released_at is null))`,
		`create unique index project_files_upload_key on project_files(project_type,project_internal_id,oss_file_id) where mirror_id is null`,
		`create index project_file_oss_refs on project_files(oss_file_id) where released_at is null`,
		`create index mirror_oss_refs on mirrored_project_files(oss_file_id) where oss_file_id is not null`,
		`create index project_files_due on project_files(check_after,id) where status='deleted' and released_at is null`,
		`create table project_file_signatures(
       id bigint generated always as identity primary key,event_key text unique not null,
       file_id bigint not null references project_files(id) on delete cascade,
       signed_at timestamptz not null default now(),aggregated_at timestamptz)`,
		`create index project_file_signatures_pending on project_file_signatures(id) where aggregated_at is null`,
		`create index project_file_signatures_completed on project_file_signatures(aggregated_at) where aggregated_at is not null`,
	}
}
