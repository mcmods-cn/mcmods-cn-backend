package database

// A single unique file key also excludes a concurrent binding in a different
// gallery table. The owner is removed by cascaded deletes as well.
func projectGalleryDDL() []string {
	statements := []string{
		`create table project_gallery_owners(file_id bigint primary key references oss_files(id) on delete restrict,gallery_table text not null,project_id bigint not null,image_public_id text not null)`,
		`create function sync_project_gallery_owner() returns trigger language plpgsql as $$
        begin
            if tg_op<>'INSERT' then
                delete from project_gallery_owners where file_id=old.oss_file_id and gallery_table=tg_table_name and image_public_id=old.public_id;
            end if;
            if tg_op<>'DELETE' then
                insert into project_gallery_owners(file_id,gallery_table,project_id,image_public_id)
                values(new.oss_file_id,tg_table_name,(to_jsonb(new)->>tg_argv[0])::bigint,new.public_id);
            end if;
            return null;
        end $$`,
	}
	for _, spec := range [][2]string{{"mod_gallery_images", "mod_id"}, {"modpack_gallery_images", "modpack_id"}, {"simple_project_gallery_images", "project_id"}} {
		table, column := spec[0], spec[1]
		statements = append(statements, `create trigger gallery_owner after insert or delete or update of oss_file_id,public_id,`+column+` on `+table+` for each row execute function sync_project_gallery_owner('`+column+`')`)
	}
	return statements
}
