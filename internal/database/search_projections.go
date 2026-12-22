package database

func searchProjectionsStatements() []string {
	return []string{
		`create table search_index_collections (
          collection_name text primary key,
          collection_kind text not null,
          schema_version integer not null check(schema_version>0),
          previous_target text not null default '',
          phase text not null check(phase in ('building','activating','active','retired')),
          updated_at timestamptz not null default now()
        )`,
		`create unique index search_one_activation on search_index_collections(collection_kind) where phase='activating'`,
		`create index search_retired_collections on search_index_collections(updated_at) where phase='retired'`,
		`drop trigger trg_search_mod_identifiers on mod_identifiers`,
		`drop trigger trg_search_mod_loaders on mod_loader_compatibilities`,
		`drop trigger trg_search_mod_tags on mod_tags`,
		`drop trigger trg_search_modpack_loaders on modpack_loader_compatibilities`,
		`drop trigger trg_search_modpack_tags on modpack_tags`,
		`drop trigger trg_search_simple_project_localizations on simple_project_localizations`,
		`drop trigger trg_search_community_project_refs on community_post_project_refs`,
		`drop trigger trg_search_community_resource_refs on community_post_resource_refs`,
		`drop trigger trg_search_community_translations on community_post_translations`,
		`drop trigger trg_search_server_mods on minecraft_server_mods`,
		`drop trigger trg_search_resource_snapshots on resource_import_snapshots`,
		`drop trigger trg_search_game_resources on game_resources`,
		`drop function enqueue_search_index_parent()`,
		`create function enqueue_typed_search_parents() returns trigger language plpgsql as $$
declare ids text;
begin
 ids:=case tg_op when 'INSERT' then format('select %I parent_id from added',tg_argv[1])
 when 'DELETE' then format('select %I parent_id from removed',tg_argv[1])
 else format('select %I parent_id from removed union select %I from added',tg_argv[1],tg_argv[1]) end;
 execute format('select enqueue_search_index_document($1,parent_id,''upsert'') from (select distinct parent_id from (%s) changed where parent_id is not null order by parent_id) ordered_ids',ids) using tg_argv[0];
 return null;end $$`,
		`create trigger trg_search_mod_identifiers_insert after insert on mod_identifiers referencing new table as added for each statement execute function enqueue_typed_search_parents('mod','mod_id')`,
		`create trigger trg_search_mod_identifiers_update after update on mod_identifiers referencing old table as removed new table as added for each statement execute function enqueue_typed_search_parents('mod','mod_id')`,
		`create trigger trg_search_mod_identifiers_delete after delete on mod_identifiers referencing old table as removed for each statement execute function enqueue_typed_search_parents('mod','mod_id')`,
		`create trigger trg_search_mod_loaders_insert after insert on mod_loader_compatibilities referencing new table as added for each statement execute function enqueue_typed_search_parents('mod','mod_id')`,
		`create trigger trg_search_mod_loaders_update after update on mod_loader_compatibilities referencing old table as removed new table as added for each statement execute function enqueue_typed_search_parents('mod','mod_id')`,
		`create trigger trg_search_mod_loaders_delete after delete on mod_loader_compatibilities referencing old table as removed for each statement execute function enqueue_typed_search_parents('mod','mod_id')`,
		`create trigger trg_search_mod_tags_insert after insert on mod_tags referencing new table as added for each statement execute function enqueue_typed_search_parents('mod','mod_id')`,
		`create trigger trg_search_mod_tags_update after update on mod_tags referencing old table as removed new table as added for each statement execute function enqueue_typed_search_parents('mod','mod_id')`,
		`create trigger trg_search_mod_tags_delete after delete on mod_tags referencing old table as removed for each statement execute function enqueue_typed_search_parents('mod','mod_id')`,
		`create trigger trg_search_modpack_loaders_insert after insert on modpack_loader_compatibilities referencing new table as added for each statement execute function enqueue_typed_search_parents('modpack','modpack_id')`,
		`create trigger trg_search_modpack_loaders_update after update on modpack_loader_compatibilities referencing old table as removed new table as added for each statement execute function enqueue_typed_search_parents('modpack','modpack_id')`,
		`create trigger trg_search_modpack_loaders_delete after delete on modpack_loader_compatibilities referencing old table as removed for each statement execute function enqueue_typed_search_parents('modpack','modpack_id')`,
		`create trigger trg_search_modpack_tags_insert after insert on modpack_tags referencing new table as added for each statement execute function enqueue_typed_search_parents('modpack','modpack_id')`,
		`create trigger trg_search_modpack_tags_update after update on modpack_tags referencing old table as removed new table as added for each statement execute function enqueue_typed_search_parents('modpack','modpack_id')`,
		`create trigger trg_search_modpack_tags_delete after delete on modpack_tags referencing old table as removed for each statement execute function enqueue_typed_search_parents('modpack','modpack_id')`,
		`create trigger trg_search_simple_project_localizations_insert after insert on simple_project_localizations referencing new table as added for each statement execute function enqueue_typed_search_parents('simple_project','project_id')`,
		`create trigger trg_search_simple_project_localizations_update after update on simple_project_localizations referencing old table as removed new table as added for each statement execute function enqueue_typed_search_parents('simple_project','project_id')`,
		`create trigger trg_search_simple_project_localizations_delete after delete on simple_project_localizations referencing old table as removed for each statement execute function enqueue_typed_search_parents('simple_project','project_id')`,
		`create trigger trg_search_community_project_refs_insert after insert on community_post_project_refs referencing new table as added for each statement execute function enqueue_typed_search_parents('community_post','post_id')`,
		`create trigger trg_search_community_project_refs_update after update on community_post_project_refs referencing old table as removed new table as added for each statement execute function enqueue_typed_search_parents('community_post','post_id')`,
		`create trigger trg_search_community_project_refs_delete after delete on community_post_project_refs referencing old table as removed for each statement execute function enqueue_typed_search_parents('community_post','post_id')`,
		`create trigger trg_search_community_resource_refs_insert after insert on community_post_resource_refs referencing new table as added for each statement execute function enqueue_typed_search_parents('community_post','post_id')`,
		`create trigger trg_search_community_resource_refs_update after update on community_post_resource_refs referencing old table as removed new table as added for each statement execute function enqueue_typed_search_parents('community_post','post_id')`,
		`create trigger trg_search_community_resource_refs_delete after delete on community_post_resource_refs referencing old table as removed for each statement execute function enqueue_typed_search_parents('community_post','post_id')`,
		`create trigger trg_search_community_translations_insert after insert on community_post_translations referencing new table as added for each statement execute function enqueue_typed_search_parents('community_post','post_id')`,
		`create trigger trg_search_community_translations_update after update on community_post_translations referencing old table as removed new table as added for each statement execute function enqueue_typed_search_parents('community_post','post_id')`,
		`create trigger trg_search_community_translations_delete after delete on community_post_translations referencing old table as removed for each statement execute function enqueue_typed_search_parents('community_post','post_id')`,
		`create trigger trg_search_server_mods_insert after insert on minecraft_server_mods referencing new table as added for each statement execute function enqueue_typed_search_parents('server','server_id')`,
		`create trigger trg_search_server_mods_update after update on minecraft_server_mods referencing old table as removed new table as added for each statement execute function enqueue_typed_search_parents('server','server_id')`,
		`create trigger trg_search_server_mods_delete after delete on minecraft_server_mods referencing old table as removed for each statement execute function enqueue_typed_search_parents('server','server_id')`,
		`create trigger trg_search_resource_snapshots_insert after insert on resource_import_snapshots referencing new table as added for each statement execute function enqueue_typed_search_parents('resource','resource_id')`,
		`create trigger trg_search_resource_snapshots_update after update on resource_import_snapshots referencing old table as removed new table as added for each statement execute function enqueue_typed_search_parents('resource','resource_id')`,
		`create trigger trg_search_resource_snapshots_delete after delete on resource_import_snapshots referencing old table as removed for each statement execute function enqueue_typed_search_parents('resource','resource_id')`,
		`create trigger trg_search_game_resources_insert after insert on game_resources referencing new table as added for each statement execute function enqueue_typed_search_parents('resource','entity_id')`,
		`create trigger trg_search_game_resources_update after update on game_resources referencing old table as removed new table as added for each statement execute function enqueue_typed_search_parents('resource','entity_id')`,
		`create trigger trg_search_game_resources_delete after delete on game_resources referencing old table as removed for each statement execute function enqueue_typed_search_parents('resource','entity_id')`,
		`create trigger creator_claim_search_insert after insert on creator_claims referencing new table as added for each statement execute function enqueue_typed_search_parents('creator','creator_id')`,
		`create trigger creator_claim_search_update after update on creator_claims referencing old table as removed new table as added for each statement execute function enqueue_typed_search_parents('creator','creator_id')`,
		`create trigger creator_claim_search_delete after delete on creator_claims referencing old table as removed for each statement execute function enqueue_typed_search_parents('creator','creator_id')`,
		`create or replace function enqueue_search_content_localization() returns trigger as $$
		declare  target_type text; target_id bigint; catalog_id bigint; document_type text; pass integer;
		begin
			for pass in 1..2 loop
				if pass=1 and TG_OP='INSERT' then continue; end if;
				if pass=2 and TG_OP='DELETE' then continue; end if;
				if pass=1 then catalog_id:=old.catalog_entity_id;target_type:=old.subject_type;target_id:=old.subject_id;
                else catalog_id:=new.catalog_entity_id;target_type:=new.subject_type;target_id:=new.subject_id;end if;
				if catalog_id is not null then perform enqueue_search_index_document('resource',catalog_id,'upsert'); end if;
				document_type=case target_type when 'mod' then 'mod' when 'modpack' then 'modpack'
					when 'plugin' then 'simple_project' when 'map' then 'simple_project'
					when 'resource_pack' then 'simple_project' when 'shader_pack' then 'simple_project'
					when 'datapack' then 'simple_project' when 'addon' then 'simple_project'
					when 'author' then 'creator' when 'team' then 'creator' else '' end;
				if document_type<>'' then perform enqueue_search_index_document(document_type,target_id,'upsert'); end if;
			end loop;
			if TG_OP='DELETE' then return old; end if;
			return new;
		end;
		$$ language plpgsql`,
		`select enqueue_search_index_document('creator',id,'upsert') from creators order by id`,
		`create or replace trigger trg_unresolved_reference_catalog_mod_label after update of primary_name,project_code on mods
 for each row when ((old.primary_name,old.project_code) is distinct from (new.primary_name,new.project_code))
 execute function refresh_unresolved_reference_catalog_source_label()`,
		`create or replace trigger trg_unresolved_reference_catalog_community_label after update of title,public_id on community_posts
 for each row when ((old.title,old.public_id) is distinct from (new.title,new.public_id))
 execute function refresh_unresolved_reference_catalog_source_label()`,
		`create or replace trigger trg_unresolved_reference_catalog_modpack_label after update of primary_name,public_id on modpacks
 for each row when ((old.primary_name,old.public_id) is distinct from (new.primary_name,new.public_id))
 execute function refresh_unresolved_reference_catalog_source_label()`,
		`create or replace trigger trg_unresolved_reference_catalog_server_label after update of name,public_id on minecraft_servers
 for each row when ((old.name,old.public_id) is distinct from (new.name,new.public_id))
 execute function refresh_unresolved_reference_catalog_source_label()`,
		`create or replace trigger trg_unresolved_reference_catalog_simple_project_label after update of primary_name,public_id on simple_projects
 for each row when ((old.primary_name,old.public_id) is distinct from (new.primary_name,new.public_id))
 execute function refresh_unresolved_reference_catalog_source_label()`,
		`create or replace trigger trg_unresolved_reference_catalog_entity_label after update of identity_key,public_id on catalog_entities
 for each row when ((old.identity_key,old.public_id) is distinct from (new.identity_key,new.public_id))
 execute function refresh_unresolved_reference_catalog_source_label()`,
		`create or replace function refresh_unresolved_reference_catalog_source_label() returns trigger as $$
		begin
			if TG_TABLE_NAME='mods' then
				update unresolved_reference_catalog c set source_label=new.primary_name,source_public_id=new.project_code
				from unresolved_references unresolved join mod_relationships relationship
				  on unresolved.source_type='mod_relationship' and unresolved.source_id=relationship.id
				where c.origin=0 and c.source_row_id=unresolved.id and relationship.mod_id=new.id;
			elsif TG_TABLE_NAME='community_posts' then
				update unresolved_reference_catalog c set source_label=new.title,source_public_id=new.public_id
				from unresolved_references unresolved join community_post_project_refs reference
				  on unresolved.source_type='community_post_project' and unresolved.source_id=reference.id
				where c.origin=0 and c.source_row_id=unresolved.id and reference.post_id=new.id;
				update unresolved_reference_catalog c set source_label=new.title,source_public_id=new.public_id
				from unresolved_references unresolved join community_post_resource_refs reference
				  on unresolved.source_type='community_post_resource' and unresolved.source_id=reference.id
				where c.origin=0 and c.source_row_id=unresolved.id and reference.post_id=new.id;
			elsif TG_TABLE_NAME='modpacks' then
				update unresolved_reference_catalog c set source_label=new.primary_name,source_public_id=new.public_id
				from unresolved_references unresolved join modpack_mods entry
				  on unresolved.source_type='modpack_mod' and unresolved.source_id=entry.id
				where c.origin=0 and c.source_row_id=unresolved.id and entry.modpack_id=new.id;
			elsif TG_TABLE_NAME='minecraft_servers' then
				update unresolved_reference_catalog c set source_label=new.name,source_public_id=new.public_id
				from unresolved_references unresolved join minecraft_server_mods server_mod
				  on unresolved.source_type='minecraft_server_mod' and unresolved.source_id=server_mod.id
				where c.origin=0 and c.source_row_id=unresolved.id and server_mod.server_id=new.id;
			elsif TG_TABLE_NAME='simple_projects' then
				update unresolved_reference_catalog c set source_label=new.primary_name,source_public_id=new.public_id
				from unresolved_references unresolved join simple_project_parent_refs parent_reference
				  on unresolved.source_type='simple_project_parent' and unresolved.source_id=parent_reference.id
				where c.origin=0 and c.source_row_id=unresolved.id and parent_reference.project_id=new.id;
			elsif TG_TABLE_NAME='catalog_entities' then
				update unresolved_reference_catalog c set source_label=coalesce((select canonical_source_id from recipes where entity_id=new.id),new.identity_key),source_public_id=new.public_id
				from unresolved_resource_references unresolved where c.origin=1 and c.source_row_id=unresolved.id and unresolved.source_entity_id=new.id;
				update unresolved_reference_catalog c set source_label=new.identity_key,source_public_id=new.public_id
				from unresolved_references unresolved
				where c.origin=0 and c.source_row_id=unresolved.id and unresolved.source_type='mod_content_resource' and unresolved.source_id=new.id;
			end if;
			return new;
		end;
		$$ language plpgsql`,
	}
}
