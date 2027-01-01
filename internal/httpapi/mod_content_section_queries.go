package httpapi

import (
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5"
)

func (s *Server) modContentSections(w http.ResponseWriter, r *http.Request) {
	var identity modIdentityRecord
	if r.Method == http.MethodPost {
		var ok bool
		identity, ok = s.requireEditableMod(w, r)
		if !ok {
			return
		}
		var edit modContentSectionEdit
		if decodeJSON(r, &edit) != nil || edit.BaseRevisionID != nil || normalizeModContentSectionEdit(&edit) != nil {
			writeError(w, http.StatusUnprocessableEntity, "invalid content section")
			return
		}
		if s.enforceModContentSectionDisplayMode(r.Context(), identity.ID, &edit) != nil {
			writeError(w, http.StatusUnprocessableEntity, "content template not found")
			return
		}
		s.submitNewModContentSection(w, r, identity, edit)
		return
	}
	var err error
	identity, err = s.readableModIdentity(r.Context(), r.PathValue("siteId"), currentClaims(r), "content.review")
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "mod not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to read mod")
		return
	}
	primary, secondary := s.requestContentLocales(r)
	if requested := normalizeContentLocale(r.URL.Query().Get("locale")); requested != "" {
		primary = requested
	}
	rows, err := s.db.Query(r.Context(), `with counts as (
 select p.section_id,count(*)::int direct from mod_content_sections s join mod_content_section_resources p on p.section_id=s.id
 join catalog_entities e on e.id=p.resource_id and e.status='active' and e.archived_at is null
 where s.mod_id=$1 and s.status='active' group by p.section_id
 ) select `+contentSectionColumns+","+contentSectionNames+`,coalesce(counts.direct,0),
 case when section.parent_id is null and row_number() over(partition by section.template_id order by (section.parent_id is null) desc,section.ordinal,section.id)=1 then template.definition end
 `+contentSectionFrom+`left join counts on counts.section_id=section.id
 where section.mod_id=$1 and section.status='active' and version.status='active' order by section.ordinal,section.id`, identity.ID)
	if err != nil {
		writeError(w, 500, "failed to read content sections")
		return
	}
	defer rows.Close()
	items := make([]map[string]any, 0)
	templates := map[string]json.RawMessage{}
	for rows.Next() {
		var meta contentSectionMeta
		var direct int
		var def json.RawMessage
		if err = rows.Scan(meta.targets(&direct, &def)...); err != nil {
			writeError(w, 500, "failed to decode content sections")
			return
		}
		if def != nil {
			templates[meta.TemplatePublicID] = def
		}
		item := meta.response(direct, primary, secondary)
		item["directCount"] = direct
		if meta.ParentID == "" {
			item["definition"] = templates[meta.TemplatePublicID]
		} else {
			item["definition"] = nil
		}
		items = append(items, item)
	}
	if err = finishRows(rows); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to read content sections")
		return
	}
	if !rollupSectionCounts(items) {
		writeError(w, 500, "invalid section hierarchy")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (s *Server) modContentSectionResources(w http.ResponseWriter, r *http.Request) {
	if !s.allowModContentRead(w, r, "mod-content-section-cards", 60) {
		return
	}
	identity, err := s.readableModIdentity(r.Context(), r.PathValue("siteId"), currentClaims(r), "content.review")
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "mod not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to read mod")
		return
	}
	sectionPublicID := strings.ToLower(strings.TrimSpace(r.PathValue("sectionId")))
	primary, secondary := s.requestContentLocales(r)
	if requestedLocale := normalizeContentLocale(r.URL.Query().Get("locale")); requestedLocale != "" {
		primary = requestedLocale
	}
	localeCandidates := []string{strings.ToLower(normalizeContentLocale(primary)), strings.ToLower(normalizeContentLocale(secondary)), "en", "en-us", "zh-cn", "zh-tw"}
	query := strings.TrimSpace(r.URL.Query().Get("q"))
	if r.URL.Query().Has("offset") || r.URL.Query().Has("all") {
		writeAPIError(w, http.StatusBadRequest, "MOD_CONTENT_SECTION_CURSOR_REQUIRED", "offset and all pagination are no longer supported", 0, nil)
		return
	}
	if !validSectionSearch(query) {
		writeAPIError(w, http.StatusBadRequest, "MOD_CONTENT_SECTION_QUERY_INVALID", "resource search accepts 3 to 100 characters or a short exact Chinese name", 0, nil)
		return
	}
	limit := boundedLimit(r.URL.Query().Get("limit"), 120, maxModContentSectionPageSize)

	meta, err := s.readSectionMeta(r.Context(), identity.ID, sectionPublicID, false)
	sectionID, versionID := meta.ID, meta.VersionID
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "content section not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to read content section")
		return
	}
	revisionScope := meta.cursorRevision()
	cursorScope := modContentSectionCursorScope(identity.ID, sectionID, versionID, revisionScope, query, limit, "cards")
	cursor, cursorErr := decodeModContentSectionCursor(r.URL.Query().Get("cursor"), cursorScope)
	if cursorErr != nil {
		writeAPIError(w, http.StatusBadRequest, "MOD_CONTENT_SECTION_CURSOR_INVALID", "invalid resource page cursor", 0, nil)
		return
	}

	total := 0
	if cursor != nil {
		total = cursor.Total
	} else {
		err = s.db.QueryRow(r.Context(), `with recursive subtree as (
			select id from mod_content_sections where id=$1 and status='active'
			union all
			select child.id from mod_content_sections child join subtree parent on child.parent_id=parent.id where child.status='active'
		)
		select count(*)::int from subtree
		join mod_content_section_resources section_resource on section_resource.section_id=subtree.id
		join game_resources resource on resource.entity_id=section_resource.resource_id
		join catalog_entities entity on entity.id=resource.entity_id and entity.status='active' and entity.archived_at is null
		where section_resource.version_id=$2 and `+sectionSearch("section_resource", "$3")+``, sectionID, versionID, query).Scan(&total)
		if err != nil {
			log.Printf("count mod-content section resources: %v", err)
			writeError(w, http.StatusInternalServerError, "failed to count content section resources")
			return
		}
	}
	cursorActive := cursor != nil
	cursorPath := []int64{}
	cursorOrdinal := 0
	cursorResourceID := int64(0)
	if cursor != nil {
		cursorPath, cursorOrdinal, cursorResourceID = cursor.SortPath, cursor.Ordinal, cursor.ResourceID
	}

	rows, err := s.db.Query(r.Context(), `with recursive `+disabledSectionFieldsCTE+`, subtree as (
			select id,public_id,parent_id,array[ordinal::bigint,id] sort_path from mod_content_sections where id=$1 and status='active'
			union all
			select child.id,child.public_id,child.parent_id,parent.sort_path||array[child.ordinal::bigint,child.id]
			from mod_content_sections child join subtree parent on child.parent_id=parent.id where child.status='active'
		)
		select entity.public_id,resource.kind_code,resource.canonical_id,subtree.public_id,section_resource.ordinal,
		section_resource.similar_group_id,
		coalesce(imported.revision_id,''),`+snapshotIconSQL+`,coalesce(icon_file.public_id,''),
		coalesce(nullif(version_names.names,'{}'::jsonb),nullif((select jsonb_object_agg(name.key,name.value)
		 from jsonb_each_text(coalesce(imported.names,'{}'::jsonb)) name
		 where replace(lower(name.key),'_','-')=any($3::text[])),'{}'::jsonb),'{}'::jsonb),
		exists(select 1 from mod_resource_version_detail_localizations localization
		 where localization.resource_id=section_resource.resource_id and localization.version_id=$2
		  and replace(lower(localization.locale),'_','-')=any($3::text[])
		  and regexp_replace(regexp_replace(coalesce(localization.content_markdown,''),'<[^>]*>','','g'),
		   '[[:space:]#*_>\[\]()~-]+','','g')<>''),
		case when resource.kind_code='minecraft.advancement' then jsonb_strip_nulls(jsonb_build_object(
		 'parent',coalesce(effective.data->'parentId',effective.data->'parent'),'display',jsonb_strip_nulls(jsonb_build_object(
		  'x',effective.data#>'{display,x}','y',effective.data#>'{display,y}','frame',effective.data#>'{display,frame}'))))
		 when resource.kind_code='minecraft.loot_table' then jsonb_strip_nulls(jsonb_build_object(
		 'possible_item_ids',coalesce(effective.data->'possibleItemIds',effective.data->'possible_item_ids'))) else '{}'::jsonb end,
		subtree.sort_path,section_resource.resource_id
		from subtree join mod_content_section_resources section_resource on section_resource.section_id=subtree.id
		join catalog_entities entity on entity.id=section_resource.resource_id
		join game_resources resource on resource.entity_id=section_resource.resource_id
		left join mod_resource_version_details detail on detail.resource_id=section_resource.resource_id and detail.version_id=$2 and detail.status='active'
		left join oss_files icon_file on icon_file.id=detail.icon_file_id and icon_file.status='active'
		 and icon_file.scan_status in ('clean','trusted_generated')
		left join lateral (select snapshot.revision_id,snapshot.icon_path,snapshot.names,snapshot.data,snapshot.entry_type_code from resource_import_snapshots snapshot
		 join catalog_import_revisions revision on revision.id=snapshot.revision_id
		 where snapshot.resource_id=section_resource.resource_id and revision.target_version_id=$2 and `+publicImportRevisionSQL+`
		 order by (revision.id=detail.import_revision_id) desc nulls last,(snapshot.icon_path<>'') desc,revision.created_at desc limit 1) imported on true`+visibleSectionDefinitionJoin+`
		left join lateral (select jsonb_object_agg(localization.locale,localization.name) names
		 from mod_resource_version_detail_localizations localization
		 where detail.resource_id is not null and localization.resource_id=section_resource.resource_id and localization.version_id=$2
		  and coalesce(localization.name,'')<>'' and replace(lower(localization.locale),'_','-')=any($3::text[])) version_names on true
		where section_resource.version_id=$2 and entity.status='active' and entity.archived_at is null
		 and `+sectionSearch("section_resource", "$4")+`
		 and (not $5 or subtree.sort_path>$6::bigint[] or
		  (subtree.sort_path=$6::bigint[] and (section_resource.ordinal,section_resource.resource_id)>
		   ($7::integer,$8::bigint)))
		order by subtree.sort_path,section_resource.ordinal,section_resource.resource_id limit $9`,
		sectionID, versionID, localeCandidates, query, cursorActive, cursorPath, cursorOrdinal, cursorResourceID, limit+1)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to read content section resources")
		return
	}
	defer rows.Close()
	resources := make([]map[string]any, 0, min(limit+1, total))
	resourceCursors := make([]modContentSectionPageCursor, 0, min(limit+1, total))
	for rows.Next() {
		var resourcePublicID, kindCode, canonicalID, resourceSectionPublicID, similarGroupID, sourceRevisionID, iconPath, iconFileID string
		var resourceOrdinal int
		var internalResourceID int64
		var sortPath []int64
		var hasDetailDescription bool
		var names, definition []byte
		if err = rows.Scan(&resourcePublicID, &kindCode, &canonicalID, &resourceSectionPublicID, &resourceOrdinal, &similarGroupID, &sourceRevisionID, &iconPath, &iconFileID, &names, &hasDetailDescription, &definition, &sortPath, &internalResourceID); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to decode content section resources")
			return
		}
		iconURL := ""
		if iconFileID != "" || iconPath != "" {
			iconURL = catalogResourceAssetURL(resourcePublicID, "icon-small", meta.VersionPublicID)
		}
		resources = append(resources, map[string]any{"versionPublicId": meta.VersionPublicID, "resourcePublicId": resourcePublicID, "iconUrl": iconURL,
			"sectionPublicId": resourceSectionPublicID, "kindCode": kindCode, "canonicalId": canonicalID, "ordinal": resourceOrdinal, "revisionId": sourceRevisionID, "iconPath": iconPath,
			"iconFileId": iconFileID, "similarGroupId": similarGroupID, "names": json.RawMessage(names), "hasDetailDescription": hasDetailDescription, "definition": json.RawMessage(definition)})
		resourceCursors = append(resourceCursors, modContentSectionPageCursor{
			Version: modContentSectionCursorVersion, Scope: cursorScope, SortPath: sortPath,
			Ordinal: resourceOrdinal, ResourceID: internalResourceID, Total: total,
		})
	}
	if err = rows.Err(); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to read content section resources")
		return
	}
	hasMore := len(resources) > limit
	if hasMore {
		resources = resources[:limit]
		resourceCursors = resourceCursors[:limit]
	}
	nextCursor := ""
	if hasMore && len(resourceCursors) > 0 {
		nextCursor = encodeModContentSectionCursor(resourceCursors[len(resourceCursors)-1])
	}
	lootItems := make([]map[string]any, 0)
	lootResourceIndexes := make([]int, 0)
	lootRevisionIDs := make([]string, 0)
	for index, resource := range resources {
		if resource["kindCode"] != "minecraft.loot_table" {
			continue
		}
		var data map[string]any
		raw, _ := resource["definition"].(json.RawMessage)
		if err = json.Unmarshal(raw, &data); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to decode loot table summary")
			return
		}
		lootItems = append(lootItems, map[string]any{"data": data})
		lootResourceIndexes = append(lootResourceIndexes, index)
		sourceRevisionID, _ := resource["revisionId"].(string)
		lootRevisionIDs = append(lootRevisionIDs, sourceRevisionID)
	}
	if len(lootItems) > 0 {
		if err = s.decorateLootTableResourcesByRevision(r.Context(), lootRevisionIDs, lootItems, primary, secondary); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to resolve loot table preview icons")
			return
		}
		for index, item := range lootItems {
			data, _ := item["data"].(map[string]any)
			data["previewResources"] = lootTableIconPreviews(data)
			delete(data, "resourceSources")
			resources[lootResourceIndexes[index]]["definition"] = data
		}
	}
	data := map[string]any{"section": meta.response(total, primary, secondary), "versionLabel": meta.VersionLabel, "items": resources, "total": total, "limit": limit,
		"hasMore": hasMore, "nextCursor": nextCursor,
		"capabilities": modContentCapabilitiesFor(currentClaims(r), identity)}
	if !s.addCategoryPage(w, r, data, identity.ID, meta, "cards", localeCandidates, cursor == nil) {
		return
	}
	markModContentCapabilityResponse(w)
	writeJSON(w, http.StatusOK, data)
}
