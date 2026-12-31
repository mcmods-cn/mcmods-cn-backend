package httpapi

import (
	"context"
	"encoding/json"
)

// decorateResourceVersionRows keeps tags and resource pages attached to the
// immutable global identity while exposing every mod-content version that can
// supply a concrete name/icon/detail for that identity.
func (s *Server) decorateResourceVersionRows(ctx context.Context, items []map[string]any, primary, secondary string) error {
	return s.decorateVersionRows(ctx, items, primary, secondary, false)
}

func (s *Server) decorateVersionRows(ctx context.Context, items []map[string]any, primary, secondary string, preferred bool) error {
	resourcePublicIDs := make([]string, 0, len(items))
	byResource := make(map[string][]map[string]any, len(items))
	for _, item := range items {
		resourceID, _ := item["publicId"].(string)
		if resourceID == "" {
			item["versions"] = []map[string]any{}
			continue
		}
		if _, exists := byResource[resourceID]; !exists {
			resourcePublicIDs = append(resourcePublicIDs, resourceID)
		}
		item["versionCount"] = 0
		byResource[resourceID] = append(byResource[resourceID], item)
		item["versions"] = []map[string]any{}
	}
	if len(resourcePublicIDs) == 0 {
		return nil
	}
	from := publicResourceVersionsFromSQL
	count := "count(*) over(partition by entity.id)"
	if preferred {
		count = "chosen.total"
		from = resourceVersionRootSQL + ` join lateral (
 select best.id,sum(best.n) over() total from mod_resource_bindings b join mods m on m.id=b.mod_id and m.review_status='approved'
 cross join lateral(select v.id,v.updated_at,count(*) over() n from mod_content_versions v where v.mod_id=b.mod_id and v.status='active'
 order by v.updated_at desc,v.id desc limit 1) best where b.resource_id=resource.entity_id order by best.updated_at desc,best.id desc limit 1) chosen on true
 join mod_content_versions version on version.id=chosen.id join mods mod on mod.id=version.mod_id ` + resourceVersionDetailSQL
	}
	rows, err := s.db.Query(ctx, `select (`+count+`)::int,entity.public_id,resource.canonical_id,version.public_id,version.label,version.minecraft_versions,version.loaders,
		version.mod_version,
		true has_manual_page,
		(version_detail.resource_id is not null or snapshot.revision_id is not null) has_detail,
		coalesce(snapshot.revision_id,''),coalesce(snapshot.registry,''),coalesce(snapshot.icon_path,''),coalesce(snapshot.preview_path,''),mod.slug,
		coalesce(nullif(version_names.names,'{}'::jsonb),nullif(snapshot.names,'{}'::jsonb),'{}'::jsonb),
		coalesce(icon_file.public_id,''),coalesce(render_file.public_id,'')
		`+from+`left join oss_files icon_file on icon_file.id=version_detail.icon_file_id and icon_file.status='active'
		 and icon_file.scan_status in ('clean','trusted_generated')
		left join oss_files render_file on render_file.id=version_detail.render_file_id and render_file.status='active'
		 and render_file.scan_status in ('clean','trusted_generated')
		left join lateral (select jsonb_object_agg(localization.locale,localization.name) names
		 from mod_resource_version_detail_localizations localization where version_detail.resource_id is not null
		  and localization.resource_id=resource.entity_id and localization.version_id=version.id and coalesce(localization.name,'')<>'') version_names on true
		where entity.public_id=any($1::text[]) and entity.status='active' and entity.archived_at is null
		order by resource.entity_id,version.updated_at desc,version.id desc`, resourcePublicIDs)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var resourcePublicID, canonicalID, publicID, label, modVersion, revisionID, registry, iconPath, previewPath, modSiteID string
		var minecraftVersions, loaders []string
		var hasManualPage, hasDetail bool
		var names []byte
		var iconFilePublicID, renderFilePublicID string
		var total int
		if err = rows.Scan(&total, &resourcePublicID, &canonicalID, &publicID, &label, &minecraftVersions, &loaders, &modVersion, &hasManualPage, &hasDetail,
			&revisionID, &registry, &iconPath, &previewPath, &modSiteID, &names, &iconFilePublicID, &renderFilePublicID); err != nil {
			return err
		}
		locale, name := catalogResolvedName(names, primary, secondary, "en-US")
		detailURL := ""
		if hasDetail || hasManualPage {
			detailURL = "/mods/" + modSiteID + "/resources/" + resourcePublicID + "?version=" + publicID
		}
		version := map[string]any{"publicId": publicID, "label": label, "minecraftVersions": minecraftVersions, "loaders": loaders,
			"modVersion": modVersion, "hasDetail": hasDetail, "revisionId": revisionID,
			"registry": registry, "objectId": canonicalID, "iconPath": iconPath, "previewPath": previewPath, "modSiteId": modSiteID, "names": json.RawMessage(names), "locale": locale, "name": name,
			"iconFileId": iconFilePublicID, "renderFileId": renderFilePublicID, "detailUrl": detailURL}
		for _, item := range byResource[resourcePublicID] {
			item["versionCount"] = total
			item["versions"] = append(item["versions"].([]map[string]any), version)
		}
	}
	return rows.Err()
}

const resourceVersionRootSQL = `from game_resources resource
		join catalog_entities entity on entity.id=resource.entity_id`

var publicResourceVersionsFromSQL = resourceVersionRootSQL + `
 join mod_resource_bindings binding on binding.resource_id=resource.entity_id
		join mods mod on mod.id=binding.mod_id and mod.review_status='approved'
		join mod_content_versions version on version.mod_id=binding.mod_id and version.status='active'` + resourceVersionDetailSQL
var resourceVersionDetailSQL = `
 left join mod_resource_version_details version_detail on version_detail.resource_id=resource.entity_id and version_detail.version_id=version.id and version_detail.status='active'
 ` + resourceVersionSnapshotSQL

// Snapshot paths are exporter hints. Technical blocks can have a computed
// path but no registered raster. Never advertise those URLs as available.
// Alias and column are fixed SQL identifiers from the projections below.
func registeredRasterSQL(alias, column string) string {
	path := alias + "." + column
	return `case when ` + path + `<>'' and exists(select 1 from catalog_import_media media join oss_files raster on raster.id=media.oss_file_id
 where media.revision_id=` + alias + `.revision_id and media.asset_path=` + path + ` and media.media_kind='png'
 and raster.status='active' and raster.scan_status in ('clean','trusted_generated')
 and raster.raster_digest=media.sha256 and raster.stored_sha256=media.sha256 and raster.sha256=media.sha256
 and raster.size_bytes=media.byte_length and raster.content_type='image/png' and media.content_type='image/png')
 then ` + path + ` else '' end`
}

var snapshotIconSQL = registeredRasterSQL("imported", "icon_path")
var snapshotRasterColumns = registeredRasterSQL("snapshot", "icon_path") + " icon_path," + registeredRasterSQL("snapshot", "preview_path") + " preview_path"
var resourceVersionSnapshotSQL = `
 left join lateral (select imported.revision_id,imported.registry,` + snapshotIconSQL + ` icon_path,
 ` + registeredRasterSQL("imported", "preview_path") + ` preview_path,imported.names from resource_import_snapshots imported join catalog_import_revisions revision on revision.id=imported.revision_id
 where imported.resource_id=resource.entity_id and revision.target_version_id=version.id and revision.mod_id=version.mod_id and ` + publicImportRevisionSQL + `
 order by (revision.id=version_detail.import_revision_id) desc nulls last,(imported.icon_path<>'') desc,revision.created_at desc,revision.id desc limit 1) snapshot on true
 `
