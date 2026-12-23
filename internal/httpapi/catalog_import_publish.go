package httpapi

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

var errImportBaseline = errors.New("import baseline or resource owner changed")

// Unpublished observations may reserve a stable placeholder identity for FKs.
// Ownership, resolution, public aliases and manual candidates change together
// only after the target version and the resource owners have been locked.
func promoteImportResources(ctx context.Context, tx pgx.Tx, ids []string) error {
	if _, err := tx.Exec(ctx, `create temp table publishing_resources on commit drop as
 select g.entity_id,g.kind_code,g.canonical_id,coalesce(a.raw_id,g.canonical_id) raw_id,r.mod_id,r.id revision_id
 from resource_import_snapshots s join game_resources g on g.entity_id=s.resource_id
 join catalog_import_revisions r on r.id=s.revision_id
 left join catalog_import_resource_aliases a using(revision_id,resource_id)
 where r.id=any($1) and r.is_active`, ids); err != nil {
		return err
	}
	deferDrop := func() error { _, err := tx.Exec(ctx, `drop table pg_temp.publishing_resources`); return err }
	if _, err := tx.Exec(ctx, `select g.entity_id from game_resources g where g.entity_id in (select entity_id from publishing_resources) order by g.entity_id for update`); err != nil {
		return err
	}
	var conflict bool
	if err := tx.QueryRow(ctx, `select exists(select from publishing_resources p join game_resources g using(entity_id)
 left join mod_resource_bindings b on b.resource_id=g.entity_id
 where g.owner_mod_id<>p.mod_id or b.mod_id<>p.mod_id
 or exists(select from game_resource_aliases a where a.kind_code=p.kind_code and a.alias_id in (p.raw_id,p.canonical_id) and a.resource_id<>p.entity_id))`).Scan(&conflict); err != nil {
		return err
	}
	if conflict {
		return errImportBaseline
	}
	if _, err := tx.Exec(ctx, `update game_resources g set owner_mod_id=p.mod_id,resolved=true,created_from_revision_id=coalesce(g.created_from_revision_id,p.revision_id),updated_at=now()
 from (select distinct on (entity_id) * from publishing_resources order by entity_id,revision_id) p where p.entity_id=g.entity_id and (not g.resolved or g.owner_mod_id is null)`); err != nil {
		return err
	}
	// A review can assign the owner of a newly reserved identity. Never
	// reparent an edited or previously published recipe.
	if _, err := tx.Exec(ctx, `update recipes recipe set owner_mod_id=origin.mod_id
 from (select distinct snapshot.recipe_id,revision.mod_id from recipe_import_snapshots snapshot
 join catalog_import_revisions revision on revision.id=snapshot.revision_id
 join catalog_entities entity on entity.id=snapshot.recipe_id and entity.status='placeholder'
 where snapshot.revision_id=any($1) and revision.is_active) origin
 where recipe.entity_id=origin.recipe_id and recipe.owner_mod_id is null`, ids); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `update catalog_entities set status='active',updated_at=now()
 where status='placeholder' and id in (
 select entity_id from publishing_resources union select tag_id from tag_import_snapshots where revision_id=any($1)
 union select recipe_id from recipe_import_snapshots where revision_id=any($1)
 union select recipe_type_id from recipe_type_import_snapshots where revision_id=any($1))`, ids); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `insert into game_resource_aliases(kind_code,alias_id,resource_id,source)
 select distinct on(kind_code,alias_id) kind_code,alias_id,entity_id,case when alias_id=canonical_id then 'canonical' else 'mod_id' end
 from publishing_resources cross join lateral unnest(array[raw_id,canonical_id]) alias_id where alias_id<>''
 order by kind_code,alias_id,entity_id on conflict(kind_code,alias_id) do nothing`); err != nil {
		return err
	}
	if err := tx.QueryRow(ctx, `select exists(select from publishing_resources p join game_resource_aliases a on a.kind_code=p.kind_code and a.alias_id in (p.raw_id,p.canonical_id) where a.resource_id<>p.entity_id)`).Scan(&conflict); err != nil {
		return err
	}
	if conflict {
		return errImportBaseline
	}
	// Resolve only aliases represented by this import batch. The previous query
	// joined every pending reference to the complete alias/resource catalog and
	// filtered the imported entities afterwards. On large exporter packages that
	// allowed PostgreSQL to choose a very expensive global join plan.
	if _, err := execImportStatement(ctx, tx, `with imported_aliases as materialized (
			select distinct source.kind_code,source.alias_id,resource.entity_id as resource_id
			from (
				select kind_code,raw_id as alias_id,canonical_id
				from publishing_resources
				union
				select kind_code,canonical_id as alias_id,canonical_id
				from publishing_resources
			) source
			join game_resources resource
				on resource.kind_code=source.kind_code and resource.canonical_id=source.canonical_id
			where source.alias_id<>''
		), matches as materialized (
			select unresolved.id,unresolved.source_entity_id,
				unresolved.resolved_resource_id old_resource_id,imported.resource_id new_resource_id
			from unresolved_resource_references unresolved
			join imported_aliases imported
			  on unresolved.kind_code=imported.kind_code and unresolved.raw_resource_id=imported.alias_id
			where unresolved.status='pending' and (unresolved.source_revision_id is null or exists(select from catalog_import_revisions live where live.id=unresolved.source_revision_id and live.is_active))
		), updated as (
		update unresolved_resource_references unresolved
		set resolved_resource_id=imported.resource_id,status='resolved',resolved_at=now()
		from imported_aliases imported
		where unresolved.status='pending' and (unresolved.source_revision_id is null or exists(select from catalog_import_revisions live where live.id=unresolved.source_revision_id and live.is_active))
			and unresolved.kind_code=imported.kind_code
			and unresolved.raw_resource_id=imported.alias_id
		returning unresolved.id
		)
		update recipe_binding_candidates candidate
		set resource_id=matches.new_resource_id
		from recipe_bindings binding,matches
		where candidate.binding_id=binding.id
		  and binding.recipe_id=matches.source_entity_id
		  and candidate.resource_id=matches.old_resource_id
		  and matches.old_resource_id is distinct from matches.new_resource_id`); err != nil {
		return fmt.Errorf("resolve resource references: %w", err)
	}
	if _, err := execImportStatement(ctx, tx, `with imported_aliases as materialized (
		select distinct source.kind_code,lower(source.alias_id) alias_id,resource.entity_id resource_id
		from (
			select kind_code,raw_id alias_id,canonical_id from publishing_resources
			union select kind_code,canonical_id alias_id,canonical_id from publishing_resources
		) source join game_resources resource
		  on resource.kind_code=source.kind_code and resource.canonical_id=source.canonical_id
		where source.alias_id<>''
	), matches as materialized (
		select unresolved.id,unresolved.source_id,imported.resource_id
		from unresolved_references unresolved join imported_aliases imported
		  on unresolved.reference_type=imported.kind_code and unresolved.normalized_identifier=imported.alias_id
		where unresolved.source_type='community_post_resource' and unresolved.status='pending'
	), references_updated as (
		update community_post_resource_refs reference set resource_id=matches.resource_id,raw_resource_id=''
		from matches where reference.id=matches.source_id and reference.resource_id is null
		returning matches.id,matches.resource_id
	)
	update unresolved_references unresolved
	set status='resolved',resolved_type='resource',resolved_id=references_updated.resource_id,
		resolved_at=now(),updated_at=now()
	from references_updated where unresolved.id=references_updated.id and unresolved.status='pending'`); err != nil {
		return fmt.Errorf("resolve community post resource references: %w", err)
	}
	return deferDrop()
}
