package httpapi

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
)

func lockModContentParent(ctx context.Context, tx pgx.Tx, modID int64, checkPending bool) error {
	var id int64
	if err := tx.QueryRow(ctx, `select id from mods where id=$1 for share`, modID).Scan(&id); err != nil {
		return err
	}
	if checkPending {
		var pending bool
		if err := tx.QueryRow(ctx, `select exists(select from change_requests where entity_type='mod' and entity_id=$1 and status='pending')`, modID).Scan(&pending); err != nil {
			return err
		}
		if pending {
			return errReviewInProgress
		}
	}
	return nil
}

// All imports and manual changes share this order before locking a detail.
func lockContentVersion(ctx context.Context, tx pgx.Tx, versionID int64) error {
	if _, err := tx.Exec(ctx, `select pg_advisory_xact_lock(hashtextextended('mod-content-import:'||$1::bigint::text,0))`, versionID); err != nil {
		return err
	}
	if tag, err := tx.Exec(ctx, `select id from mod_content_versions where id=$1 for update`, versionID); err != nil {
		return err
	} else if tag.RowsAffected() != 1 {
		return errCatalogEditorConflict
	}
	return lockContentRoots(ctx, tx, versionID)
}
func lockContentRoots(ctx context.Context, tx pgx.Tx, versionID int64) error {
	_, err := tx.Exec(ctx, `select id from mod_content_sections where version_id=$1 and parent_id is null and status='active' order by id for update`, versionID)
	return err
}

func lockModContentScope(ctx context.Context, tx pgx.Tx, s modContentSnapshot) error {
	if err := lockModContentParent(ctx, tx, s.ModID, false); err != nil {
		return err
	}
	var id int64
	var err error
	switch s.Kind {
	case "section", "layout":
		err = tx.QueryRow(ctx, `select version_id from mod_content_sections where public_id=$1 and mod_id=$2`, s.PublicID, s.ModID).Scan(&id)
	case "resource", "version":
		version := s.PublicID
		if s.Kind == "resource" {
			if s.Resource == nil {
				return errCatalogEditorInvalid
			}
			version = s.Resource.VersionPublicID
		}
		err = tx.QueryRow(ctx, `select id from mod_content_versions where public_id=$1 and mod_id=$2`, version, s.ModID).Scan(&id)
	default:
		return nil
	}
	if err != nil {
		return err
	}
	if err = lockContentVersion(ctx, tx, id); err != nil {
		return err
	}
	if s.Layout != nil && s.Layout.Generation != nil {
		var current int64
		if err = tx.QueryRow(ctx, `select layout_generation from mod_content_sections where public_id=$1 and version_id=$2 and status='active'`, s.PublicID, id).Scan(&current); err != nil {
			return err
		}
		if current != *s.Layout.Generation {
			return errCatalogEditorConflict
		}
	}
	return nil
}

var errVersionImportConflict = fmt.Errorf("%w: active import environment cannot change", errCatalogEditorConflict)

func validatePublishedVersion(ctx context.Context, tx pgx.Tx, s modContentSnapshot) error {
	if err := lockModContentScope(ctx, tx, s); err != nil {
		return err
	}
	if err := validateVersionSelection(ctx, tx, s.ModID, *s.Version); err != nil {
		if errors.Is(err, errCatalogEditorInvalid) {
			return errCatalogEditorConflict
		}
		return err
	}
	var conflict bool
	if err := tx.QueryRow(ctx, `select exists(select from catalog_import_revisions r join mod_content_versions v on v.id=r.target_version_id
 where v.mod_id=$1 and v.public_id=$2 and r.is_active and
 (not r.minecraft_version=any($3::text[]) or not exists(select from unnest($4::text[]) l where lower(l)=lower(r.loader))))`, s.ModID, s.PublicID, s.Version.MinecraftVersions, s.Version.Loaders).Scan(&conflict); err != nil {
		return err
	}
	if conflict {
		return errVersionImportConflict
	}
	return nil
}

func checkCanonicalOwner(ctx context.Context, tx pgx.Tx, modID, resourceID int64) error {
	// A public resource ID must pass the same namespace checks as a canonical
	// name. Take the identifier publisher's lock before checking current owners.
	var namespace string
	if err := tx.QueryRow(ctx, `select namespace from game_resources where entity_id=$1`, resourceID).Scan(&namespace); err != nil {
		return err
	}
	if _, reserved := excludedImportNamespaces[strings.ToLower(namespace)]; reserved {
		return errCatalogEditorConflict
	}
	if _, err := tx.Exec(ctx, `select pg_advisory_xact_lock(hashtextextended('mod-namespace:'||lower($1),0))`, namespace); err != nil {
		return err
	}
	var allowed bool
	err := tx.QueryRow(ctx, `select (r.owner_mod_id is null or r.owner_mod_id=$1)
 and not exists(select from mod_identifiers i where lower(i.identifier)=lower(r.namespace) and i.mod_id<>$1)
 and (not exists(select from mod_identifiers i where i.mod_id=$1)
 or exists(select from mod_identifiers i where i.mod_id=$1 and lower(i.identifier)=lower(r.namespace))
 )
 from game_resources r where r.entity_id=$2 and r.namespace=$3 for update`, modID, resourceID, namespace).Scan(&allowed)
	if err != nil {
		return err
	}
	if !allowed {
		return errCatalogEditorConflict
	}
	return nil
}
func releaseResourceReservation(ctx context.Context, tx pgx.Tx, id, modID int64, created bool) error {
	// Retain the canonical entity, public route and immutable history. Delete only
	// uncommitted archived draft rows cascading from this exclusive reservation.
	var locked int64
	if err := tx.QueryRow(ctx, `select resource_id from mod_resource_bindings where resource_id=$1 and mod_id=$2 for update`, id, modID).Scan(&locked); err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, `delete from mod_resource_bindings where resource_id=$1 and mod_id=$2
 and not exists(select from mod_resource_version_details where resource_id=$1 and (status<>'archived' or published_revision_id is not null or projection_source='import'))
 and not exists(select from mod_content_section_resources where resource_id=$1)
 and not exists(select from resource_import_snapshots where resource_id=$1)`, id, modID)
	if err != nil || !created || tag.RowsAffected() == 0 {
		return err
	}
	_, err = tx.Exec(ctx, `update game_resources set owner_mod_id=null,resolved=false where entity_id=$1 and owner_mod_id=$2 and exists(select from catalog_entities where id=$1 and status='placeholder')`, id, modID)
	return err
}
func clearVersionReferences(ctx context.Context, tx pgx.Tx, resource, version int64) error {
	prefix := fmt.Sprintf("version.%d.%%", version)
	if _, err := tx.Exec(ctx, `delete from unresolved_resource_references where source_entity_id=$1 and source_revision_id is null and field_path like $2`, resource, prefix); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `delete from unresolved_references where source_type='mod_content_resource' and source_id=$1 and field_path like $2`, resource, prefix)
	return err
}
func finishPlacementChange(ctx context.Context, tx pgx.Tx, revision, actor, src int64, group string, targetRoot int64) error {
	if group != "" {
		if _, err := tx.Exec(ctx, `update mod_content_section_resources set similar_group_id='' where section_id=$1 and similar_group_id=$2 and
 (select count(*) from mod_content_section_resources where section_id=$1 and similar_group_id=$2)<2`, src, group); err != nil {
			return err
		}
	}
	_, err := tx.Exec(ctx, `with recursive ancestors as (select id,parent_id from mod_content_sections where id in ($1,$2)
 union select s.id,s.parent_id from mod_content_sections s join ancestors a on a.parent_id=s.id)
 update mod_content_sections set published_revision_id=$3,updated_by=nullif($4::bigint,0),updated_at=now()
 where id in(select id from ancestors where parent_id is null)`, src, targetRoot, revision, actor)
	return err
}

func archiveContentDetail(ctx context.Context, tx pgx.Tx, s modContentSnapshot, revision, actor int64) error {
	var id, version, section int64
	var group string
	err := tx.QueryRow(ctx, `update mod_resource_version_details d set status='archived',published_revision_id=$3,updated_at=now()
 from catalog_entities e,mod_content_versions v where e.public_id=$1 and d.resource_id=e.id and v.public_id=$2 and d.version_id=v.id
 and v.mod_id=$4 and d.status='active' returning d.resource_id,d.version_id`, s.PublicID, s.Resource.VersionPublicID, revision, s.ModID).Scan(&id, &version)
	if errors.Is(err, pgx.ErrNoRows) {
		return errCatalogEditorConflict
	}
	if err != nil {
		return err
	}
	if err = clearVersionReferences(ctx, tx, id, version); err != nil {
		return err
	}
	err = tx.QueryRow(ctx, `select section_id,similar_group_id from mod_content_section_resources where resource_id=$1 and version_id=$2 for update`, id, version).Scan(&section, &group)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	// A block can represent an item with the same name or an imported alias.
	tag, err := tx.Exec(ctx, `with replacement as (
 select b.entity_id from game_resources a join game_resources b on b.kind_code in ('minecraft.item','minecraft.block') and b.kind_code<>a.kind_code
 join mod_resource_version_details d on d.resource_id=b.entity_id and d.version_id=$2 and d.status='active'
 where a.entity_id=$1 and a.kind_code in ('minecraft.item','minecraft.block') and
 (a.canonical_id=b.canonical_id or exists(select from game_resource_asset_bindings ab join resource_import_snapshots rs on rs.id=ab.snapshot_id
 join catalog_import_revisions r on r.id=rs.revision_id and r.target_version_id=$2 and r.is_active where ab.block_resource_id=$1 and ab.item_resource_id=b.entity_id))
 and not exists(select from mod_content_section_resources p where p.version_id=$2 and p.resource_id=b.entity_id)
 order by (a.canonical_id=b.canonical_id) desc,b.entity_id limit 1)
 update mod_content_section_resources set resource_id=replacement.entity_id from replacement where resource_id=$1 and version_id=$2`, id, version)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		if _, err = tx.Exec(ctx, `delete from mod_content_section_resources where resource_id=$1 and version_id=$2`, id, version); err != nil {
			return err
		}
	}
	return finishPlacementChange(ctx, tx, revision, actor, section, group, 0)
}
