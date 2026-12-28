package httpapi

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	aliyunoss "github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss"
	"github.com/jackc/pgx/v5"
)

const maxModExportReviewNoteBytes = 4096

type modExportRevisionSummary struct {
	ID                    string         `json:"id"`
	RevisionNo            int64          `json:"revisionNo"`
	Status                string         `json:"status"`
	MinecraftVersion      string         `json:"minecraftVersion"`
	Loader                string         `json:"loader"`
	ExporterVersion       string         `json:"exporterVersion"`
	SourceKind            string         `json:"sourceKind"`
	Namespace             string         `json:"namespace"`
	TargetVersionPublicID string         `json:"targetVersionPublicId"`
	IsActive              bool           `json:"isActive"`
	RegistryCounts        map[string]int `json:"registryCounts"`
	DocumentCounts        map[string]int `json:"documentCounts"`
	AssetCount            int            `json:"assetCount"`
	StructureCount        int            `json:"structureCount"`
	AdvancementCount      int            `json:"advancementCount"`
	KeyMappingCount       int            `json:"keyMappingCount"`
	RecipeCount           int            `json:"recipeCount"`
	TagCount              int            `json:"tagCount"`
	Capabilities          map[string]any `json:"capabilities"`
	CreatedAt             time.Time      `json:"createdAt"`
}

func (s *Server) modExportDataSummary(w http.ResponseWriter, r *http.Request) {
	identity, err := s.readableModIdentity(r.Context(), r.PathValue("siteId"), currentClaims(r), "project.review")
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "mod not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to read mod")
		return
	}
	rows, err := s.db.Query(r.Context(),
		`select r.id,r.revision_no,r.status,r.minecraft_version,r.loader,r.exporter_version,r.source_kind,r.source_namespace,version.public_id,
		 (r.is_active and version.status='active'),r.created_at,
		 coalesce(stats.registry_counts,'{}'::jsonb),coalesce(stats.document_counts,'{}'::jsonb),
		 coalesce(stats.asset_count,0),coalesce(stats.structure_count,0),coalesce(stats.advancement_count,0),
		 coalesce(stats.key_mapping_count,0),coalesce(stats.recipe_count,0),coalesce(stats.tag_count,0),
		 coalesce(stats.capability_statuses,'{}'::jsonb)
		 from catalog_import_revisions r
		 join mod_content_versions version on version.id=r.target_version_id
		 left join catalog_import_revision_stats stats on stats.revision_id=r.id
		 where r.mod_id=$1 and r.is_active and r.status in ('ready','partial') and version.status='active' and version.mod_id=r.mod_id
		 order by r.minecraft_version desc,r.loader,r.source_kind,r.source_namespace,r.revision_no desc`, identity.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to read export revisions")
		return
	}
	defer rows.Close()
	items := make([]modExportRevisionSummary, 0)
	for rows.Next() {
		var item modExportRevisionSummary
		var counts, documentCounts, capabilities []byte
		if err = rows.Scan(&item.ID, &item.RevisionNo, &item.Status, &item.MinecraftVersion, &item.Loader, &item.ExporterVersion, &item.SourceKind, &item.Namespace, &item.TargetVersionPublicID, &item.IsActive, &item.CreatedAt, &counts, &documentCounts, &item.AssetCount, &item.StructureCount, &item.AdvancementCount, &item.KeyMappingCount, &item.RecipeCount, &item.TagCount, &capabilities); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to decode export revision")
			return
		}
		if err = decodeModExportJSON(counts, &item.RegistryCounts, "revision registry counts"); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to decode export revision")
			return
		}
		if err = decodeModExportJSON(documentCounts, &item.DocumentCounts, "revision document counts"); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to decode export revision")
			return
		}
		if err = decodeModExportJSON(capabilities, &item.Capabilities, "revision capability statuses"); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to decode export revision")
			return
		}
		if item.RegistryCounts == nil || item.DocumentCounts == nil || item.Capabilities == nil {
			writeError(w, http.StatusInternalServerError, "failed to decode export revision")
			return
		}
		items = append(items, item)
	}
	if err = rows.Err(); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to read export revisions")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

const maxLegacyExportRegistryEntries = 100

func (s *Server) modExportRegistry(w http.ResponseWriter, r *http.Request) {
	revisionID := r.PathValue("revisionId")
	if !s.canReadModExportRevision(w, r, revisionID) {
		return
	}
	registry := strings.ToLower(strings.TrimSpace(r.PathValue("registry")))
	// Using one extra ID establishes whether the complete registry fits
	// without reading its JSON or counting the entire revision. PostgreSQL
	// checks the selected values before sending them to the HTTP server.
	rows, err := s.db.Query(r.Context(), `with `+disabledBuiltinFieldsCTE+`, candidate_ids as materialized (
		select id from resource_import_snapshots where revision_id=$1 and registry=$2 limit $3
	), candidate_count as materialized (
		select count(*) total from candidate_ids
	), entries as materialized (
		select entity.public_id,resource.canonical_id,resource.namespace,resource.resource_path,
		       snapshot.translation_key,snapshot.names,`+visibleSnapshotData+` data,snapshot.icon_path,snapshot.preview_path
		from candidate_ids candidate
		join resource_import_snapshots snapshot on snapshot.id=candidate.id
		join game_resources resource on resource.entity_id=snapshot.resource_id`+importedFieldPolicyJoin+`
		join catalog_entities entity on entity.id=resource.entity_id
		where (select total from candidate_count)<$3
	), budget as (
		select total >= $3 or coalesce((
			select sum(octet_length(names::text)::bigint + octet_length(data::text)
				+ octet_length(public_id) + octet_length(canonical_id) + octet_length(namespace)
				+ octet_length(resource_path) + octet_length(translation_key) + octet_length(icon_path)
				+ octet_length(preview_path))
			from entries),0)>$4 exceeded from candidate_count
	)
	select budget.exceeded,coalesce(entry.public_id,''),coalesce(entry.canonical_id,''),
	       coalesce(entry.namespace,''),coalesce(entry.resource_path,''),coalesce(entry.translation_key,''),
	       coalesce(entry.names,'{}'::jsonb),coalesce(entry.data,'{}'::jsonb),
	       coalesce(entry.icon_path,''),coalesce(entry.preview_path,'')
	from budget left join entries entry on not budget.exceeded order by entry.canonical_id`,
		revisionID, registry, maxLegacyExportRegistryEntries+1, maxCatalogResponseBytes)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to read registry")
		return
	}
	defer rows.Close()
	items := make([]map[string]any, 0)
	for rows.Next() {
		var tooLarge bool
		var publicID, objectID, namespace, objectPath, translationKey, iconPath, previewPath string
		var names, data []byte
		if err = rows.Scan(&tooLarge, &publicID, &objectID, &namespace, &objectPath, &translationKey, &names, &data, &iconPath, &previewPath); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to decode registry")
			return
		}
		if tooLarge {
			writeLegacyExportRegistryLimit(w, revisionID, registry)
			return
		}
		if publicID == "" {
			continue
		}
		namesValue, decodeErr := decodeModExportJSONObjectValue(names, "registry entry names")
		if decodeErr != nil {
			writeError(w, http.StatusInternalServerError, "failed to decode registry")
			return
		}
		dataValue, decodeErr := decodeModExportJSONObjectValue(data, "registry entry data")
		if decodeErr != nil {
			writeError(w, http.StatusInternalServerError, "failed to decode registry")
			return
		}
		items = append(items, map[string]any{"publicId": publicID, "id": objectID, "registry": registry,
			"namespace": namespace, "path": objectPath, "translationKey": translationKey,
			"iconPath": iconPath, "previewPath": previewPath, "names": namesValue, "data": dataValue})
	}
	if err = rows.Err(); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to read registry")
		return
	}
	payload, err := json.Marshal(apiResponse{Data: map[string]any{"registry": registry, "items": items}})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to encode registry")
		return
	}
	if len(payload) > maxCatalogResponseBytes {
		writeLegacyExportRegistryLimit(w, revisionID, registry)
		return
	}
	writeJSONBytes(w, http.StatusOK, payload)
}

func writeLegacyExportRegistryLimit(w http.ResponseWriter, revisionID, registry string) {
	parameters := url.Values{"registries": {registry}}
	pageURL := "/api/v1/export-revisions/" + url.PathEscape(revisionID) + "/registry-entries?" + parameters.Encode()
	w.Header().Set("Link", "<"+pageURL+`>; rel="alternate"`)
	writeAPIError(w, http.StatusUnprocessableEntity, "registry_response_too_large",
		"registry exceeds the full response budget; use the paginated registry endpoint", 0,
		map[string]any{"pageURL": pageURL, "maxEntries": maxLegacyExportRegistryEntries, "maxResponseBytes": maxCatalogResponseBytes})
}

func (s *Server) modExportRegistryEntries(w http.ResponseWriter, r *http.Request) {
	revisionID := r.PathValue("revisionId")
	if !s.canReadModExportRevision(w, r, revisionID) {
		return
	}
	registries := make([]string, 0, 8)
	seen := make(map[string]bool)
	for _, value := range strings.Split(r.URL.Query().Get("registries"), ",") {
		value = strings.ToLower(strings.TrimSpace(value))
		if value == "" || seen[value] || !isExportRegistryName(value) {
			continue
		}
		seen[value] = true
		registries = append(registries, value)
		if len(registries) == 8 {
			break
		}
	}
	if len(registries) == 0 {
		writeError(w, http.StatusBadRequest, "at least one registry is required")
		return
	}
	canonicalItemsAndBlocks := seen["items"] && seen["blocks"]
	query := strings.TrimSpace(r.URL.Query().Get("q"))
	locale := normalizeExportContentLocale(r.URL.Query().Get("locale"))
	limit := boundedLimit(r.URL.Query().Get("limit"), 80, 100)
	offset := boundedOffset(r.URL.Query().Get("offset"))
	summaryOnly := r.URL.Query().Get("summary") == "1"
	if summaryOnly {
		s.writeModExportRegistryEntrySummaries(w, r, revisionID, registries, query, locale, limit, offset, canonicalItemsAndBlocks)
		return
	}
	total, err := s.countExportEntries(r.Context(), revisionID, registries, query, canonicalItemsAndBlocks)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to count registry entries")
		return
	}
	rows, err := s.db.Query(r.Context(), `with `+disabledBuiltinFieldsCTE+`
		select entity.public_id,resource.canonical_id,snapshot.registry,
			resource.namespace,resource.resource_path,snapshot.translation_key,
			snapshot.names,
			(`+visibleSnapshotData+`)-'names',snapshot.icon_path,snapshot.preview_path
		from resource_import_snapshots snapshot
		join game_resources resource on resource.entity_id=snapshot.resource_id`+importedFieldPolicyJoin+`
		join catalog_entities entity on entity.id=resource.entity_id
		where snapshot.revision_id=$1 and snapshot.registry=any($2::text[])
		  and ($3='' or resource.canonical_id ilike '%' || $3 || '%' or snapshot.names::text ilike '%' || $3 || '%')
		  and (not $6 or snapshot.registry<>'items' or not exists(
			select 1 from game_resource_asset_bindings binding
			join resource_import_snapshots block_snapshot on block_snapshot.id=binding.snapshot_id
			where binding.item_resource_id=resource.entity_id and block_snapshot.revision_id=snapshot.revision_id
		  ))
		order by resource.canonical_id,snapshot.registry limit $4 offset $5`,
		revisionID, registries, query, limit, offset, canonicalItemsAndBlocks)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to read registry entries")
		return
	}
	defer rows.Close()
	items := make([]map[string]any, 0, limit)
	for rows.Next() {
		var publicID, objectID, registry, namespace, objectPath, translationKey, iconPath, previewPath string
		var names, data []byte
		if err = rows.Scan(&publicID, &objectID, &registry, &namespace, &objectPath, &translationKey, &names, &data, &iconPath, &previewPath); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to decode registry entry")
			return
		}
		namesValue, decodeErr := decodeModExportJSONObjectValue(names, "registry entry names")
		if decodeErr != nil {
			writeError(w, http.StatusInternalServerError, "failed to decode registry entry")
			return
		}
		dataValue, decodeErr := decodeModExportJSONObjectValue(data, "registry entry data")
		if decodeErr != nil {
			writeError(w, http.StatusInternalServerError, "failed to decode registry entry")
			return
		}
		items = append(items, map[string]any{
			"publicId": publicID, "id": objectID, "registry": registry, "namespace": namespace, "path": objectPath,
			"translationKey": translationKey, "iconPath": iconPath, "previewPath": previewPath, "names": namesValue, "data": dataValue,
		})
	}
	if err = rows.Err(); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to read registry entries")
		return
	}
	if err = s.decorateExportTranslationNames(r.Context(), revisionID, locale, items); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to resolve registry translations")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "total": total, "limit": limit, "offset": offset})
}

func (s *Server) writeModExportRegistryEntrySummaries(w http.ResponseWriter, r *http.Request, revisionID string, registries []string, query, locale string, limit, offset int, canonicalItemsAndBlocks bool) {
	cacheKey := fmt.Sprintf("export-registry-summary:v7:%s:%s:%s:%s:%d:%d:%t", revisionID, strings.Join(registries, ","), query, locale, limit, offset, canonicalItemsAndBlocks)
	payload, err := s.cache.GetOrLoad(r.Context(), cacheKey, func(ctx context.Context) ([]byte, error) {
		total, err := s.countExportEntries(ctx, revisionID, registries, query, canonicalItemsAndBlocks)
		if err != nil {
			return nil, err
		}
		rows, loadErr := s.db.Query(ctx, `select entity.public_id,resource.canonical_id,snapshot.registry,
		resource.namespace,resource.resource_path,snapshot.translation_key,
		snapshot.names,
		'{}'::jsonb,snapshot.icon_path,snapshot.preview_path
		from resource_import_snapshots snapshot
		join game_resources resource on resource.entity_id=snapshot.resource_id
		join catalog_entities entity on entity.id=resource.entity_id
		where snapshot.revision_id=$1 and snapshot.registry=any($2::text[])
		  and ($3='' or resource.canonical_id ilike '%' || $3 || '%' or snapshot.names::text ilike '%' || $3 || '%')
		  and (not $6 or snapshot.registry<>'items' or not exists(
			select 1 from game_resource_asset_bindings binding
			join resource_import_snapshots block_snapshot on block_snapshot.id=binding.snapshot_id
			where binding.item_resource_id=resource.entity_id and block_snapshot.revision_id=snapshot.revision_id
		  ))
		order by resource.canonical_id,snapshot.registry limit $4 offset $5`, revisionID, registries, query, limit, offset, canonicalItemsAndBlocks)
		if loadErr != nil {
			return nil, loadErr
		}
		defer rows.Close()
		items := make([]map[string]any, 0, limit)
		for rows.Next() {
			var publicID, objectID, registry, namespace, objectPath, translationKey, iconPath, previewPath string
			var names, data []byte
			if loadErr = rows.Scan(&publicID, &objectID, &registry, &namespace, &objectPath, &translationKey, &names, &data, &iconPath, &previewPath); loadErr != nil {
				return nil, loadErr
			}
			namesValue, decodeErr := decodeModExportJSONObjectValue(names, "registry summary names")
			if decodeErr != nil {
				return nil, decodeErr
			}
			dataValue, decodeErr := decodeModExportJSONObjectValue(data, "registry summary data")
			if decodeErr != nil {
				return nil, decodeErr
			}
			items = append(items, map[string]any{"publicId": publicID, "id": objectID, "registry": registry, "namespace": namespace, "path": objectPath,
				"translationKey": translationKey, "iconPath": iconPath, "previewPath": previewPath, "names": namesValue, "data": dataValue})
		}
		if loadErr = rows.Err(); loadErr != nil {
			return nil, loadErr
		}

		return json.Marshal(apiResponse{Data: map[string]any{"items": items, "total": total, "limit": limit, "offset": offset}})
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to read registry entry summaries")
		return
	}
	s.writeTranslatedExportPage(w, r, revisionID, locale, payload)
}

func (s *Server) modExportDocumentEntries(w http.ResponseWriter, r *http.Request) {
	revisionID := r.PathValue("revisionId")
	if !s.canReadModExportRevision(w, r, revisionID) {
		return
	}
	kind := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("kind")))
	if !isExportDocumentKind(kind) {
		writeError(w, http.StatusBadRequest, "unsupported document entry kind")
		return
	}
	query := strings.TrimSpace(r.URL.Query().Get("q"))
	locale := normalizeExportContentLocale(r.URL.Query().Get("locale"))
	limit := boundedLimit(r.URL.Query().Get("limit"), 80, 100)
	offset := boundedOffset(r.URL.Query().Get("offset"))
	summaryOnly := r.URL.Query().Get("summary") == "1"
	var datasetVersion int64
	if err := s.db.QueryRow(r.Context(), `select version from catalog_dataset_state where singleton`).Scan(&datasetVersion); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to read catalog version")
		return
	}
	cacheKey := fmt.Sprintf("export-document:v12:%d:%s:%s:%s:%s:%d:%d:%t", datasetVersion, revisionID, kind, query, locale, limit, offset, summaryOnly)
	payload, err := s.cache.GetOrLoad(r.Context(), cacheKey, func(ctx context.Context) ([]byte, error) {
		var total int
		if loadErr := s.db.QueryRow(ctx, `select count(*)::int
			from resource_import_snapshots snapshot join game_resources resource on resource.entity_id=snapshot.resource_id
			where snapshot.revision_id=$1 and snapshot.registry=$2
			and ($3='' or resource.canonical_id ilike '%' || $3 || '%' or snapshot.names::text ilike '%' || $3 || '%')`,
			revisionID, kind, query).Scan(&total); loadErr != nil {
			return nil, loadErr
		}
		rows, loadErr := s.db.Query(ctx, `with `+disabledBuiltinFieldsCTE+` select entity.public_id,resource.canonical_id,
			snapshot.names,resource.namespace,snapshot.translation_key,snapshot.icon_path,snapshot.preview_path,
			case when not $6 then visible.data
				when snapshot.registry='advancements' then jsonb_strip_nulls(jsonb_build_object('parent',coalesce(visible.data->'parentId',visible.data->'parent'),'display',visible.data->'display'))
				when snapshot.registry='loot_tables' then jsonb_strip_nulls(jsonb_build_object(
					'category',visible.data->'category','path',visible.data->'path','possible_item_ids',visible.data->'possibleItemIds'))
				when snapshot.registry='natural_generation' then jsonb_strip_nulls(jsonb_build_object(
					'entry_kind',visible.data->'entryKind','category',visible.data->'category',
					'feature_type',visible.data->'featureType','carver_type',visible.data->'carverType',
					'normalization_status',visible.data->'normalizationStatus','outputs',visible.data->'outputs',
					'generation_steps',visible.data->'generationSteps'))
				when snapshot.registry='world_structures' then jsonb_strip_nulls(jsonb_build_object(
					'catalog_kind',visible.data->'catalogKind','structure_type',visible.data->'structureType',
					'generation_step',visible.data->'generationStep','biomes',visible.data->'biomes',
					'terrain_adaptation',visible.data->'terrainAdaptation','structure_set_ids',visible.data->'structureSetIds'))
				else '{}'::jsonb end
			from resource_import_snapshots snapshot
			join game_resources resource on resource.entity_id=snapshot.resource_id`+importedFieldPolicyJoin+`
			cross join lateral (select `+visibleSnapshotData+` data) visible
			join catalog_entities entity on entity.id=resource.entity_id
			where snapshot.revision_id=$1 and snapshot.registry=$2
			and ($3='' or resource.canonical_id ilike '%' || $3 || '%' or snapshot.names::text ilike '%' || $3 || '%')
			order by resource.canonical_id limit $4 offset $5`, revisionID, kind, query, limit, offset, summaryOnly)
		if loadErr != nil {
			return nil, loadErr
		}
		defer rows.Close()
		items := make([]map[string]any, 0, limit)
		for rows.Next() {
			var publicID, id, namespace, translationKey, iconPath, previewPath string
			var names, data []byte
			if loadErr = rows.Scan(&publicID, &id, &names, &namespace, &translationKey, &iconPath, &previewPath, &data); loadErr != nil {
				return nil, loadErr
			}
			namesValue, decodeErr := decodeModExportJSONObjectValue(names, "document entry names")
			if decodeErr != nil {
				return nil, decodeErr
			}
			dataValue, decodeErr := decodeModExportJSONObjectValue(data, "document entry data")
			if decodeErr != nil {
				return nil, decodeErr
			}
			items = append(items, map[string]any{
				"publicId": publicID, "id": id, "registry": kind, "namespace": namespace, "path": id,
				"translationKey": translationKey, "iconPath": iconPath, "previewPath": previewPath,
				"names": namesValue, "data": dataValue,
			})
		}
		if loadErr = rows.Err(); loadErr != nil {
			return nil, loadErr
		}

		if kind == "loot_tables" {
			if loadErr = s.decorateLootTableResources(ctx, revisionID, items, locale); loadErr != nil {
				return nil, loadErr
			}
			if loadErr = s.decorateLootTableReferences(ctx, revisionID, items, locale); loadErr != nil {
				return nil, loadErr
			}
		}
		return json.Marshal(apiResponse{Data: map[string]any{"items": items, "total": total, "limit": limit, "offset": offset}})
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to read document entry index")
		return
	}
	s.writeTranslatedExportPage(w, r, revisionID, locale, payload)
}

func isExportDocumentKind(value string) bool {
	switch value {
	case "advancements", "key_mappings", "biomes", "dimensions", "natural_generation",
		"world_structures", "loot_tables", "ingredients", "worldgen_data":
		return true
	default:
		return false
	}
}

func isExportRegistryName(value string) bool {
	if value == "" {
		return false
	}
	for _, character := range value {
		if (character < 'a' || character > 'z') && (character < '0' || character > '9') && character != '_' && character != '-' && character != '.' {
			return false
		}
	}
	return true
}

func boundedOffset(raw string) int {
	value, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || value < 0 {
		return 0
	}
	return min(value, 1_000_000)
}

func (s *Server) modExportAssetIndex(w http.ResponseWriter, r *http.Request) {
	revisionID := r.PathValue("revisionId")
	if !s.canReadModExportRevision(w, r, revisionID) {
		return
	}
	pathsOnly := r.URL.Query().Get("pathsOnly") == "1"
	limit := boundedLimit(r.URL.Query().Get("limit"), 200, 500)
	scope := "assets:full"
	if pathsOnly {
		scope = "assets:paths"
	}
	cursor, err := decodeModExportPageCursor(r.URL.Query().Get("cursor"), revisionID, scope)
	if err != nil || cursor.Second != "" || (pathsOnly && cursor.Ordinal != 0) || (!pathsOnly && cursor.Ordinal > 2) {
		writeError(w, http.StatusBadRequest, "invalid asset cursor")
		return
	}
	if pathsOnly && !strings.Contains(w.Header().Get("Cache-Control"), "no-store") {
		// Asset paths are immutable within an export revision. Private revalidation
		// keeps read permission changes effective for every page, including 304s.
		digest := sha256.Sum256([]byte(fmt.Sprintf("paths-v1/%s/%d/%s", revisionID, limit, cursor.First)))
		w.Header().Set("Cache-Control", "private, no-cache, must-revalidate")
		if respondNotModified(w, r, fmt.Sprintf(`"%x"`, digest)) {
			return
		}
	}
	rows, hasMore, err := loadModExportAssetPage(r.Context(), s.db, revisionID, pathsOnly, cursor.First, cursor.Ordinal, limit)
	if err != nil {
		w.Header().Del("ETag")
		writeError(w, http.StatusInternalServerError, "failed to read asset index")
		return
	}
	nextCursor := ""
	if hasMore && len(rows) > 0 {
		last := rows[len(rows)-1]
		nextCursor = encodeModExportPageCursor(modExportPageCursor{RevisionID: revisionID, Scope: scope, First: last.Path, Ordinal: last.SourceOrder})
	}
	if pathsOnly {
		items := make([]string, len(rows))
		for index, row := range rows {
			items[index] = row.Path
		}
		writeJSON(w, http.StatusOK, map[string]any{"items": items, "limit": limit, "hasMore": hasMore, "nextCursor": nextCursor})
		return
	}
	items := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		items = append(items, map[string]any{"path": row.Path, "kind": row.Kind, "contentType": row.ContentType,
			"sha256": row.SHA256, "byteLength": row.ByteLength, "media": row.Media})
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "limit": limit, "hasMore": hasMore, "nextCursor": nextCursor})
}

func (s *Server) modExportAssetContent(w http.ResponseWriter, r *http.Request) {
	revisionID := r.PathValue("revisionId")
	if !s.canReadModExportRevision(w, r, revisionID) {
		return
	}
	assetPath := strings.TrimSpace(r.URL.Query().Get("path"))
	if assetPath == "" {
		writeError(w, http.StatusBadRequest, "asset path is required")
		return
	}
	var contentType, text string
	var jsonContent, binary []byte
	err := s.db.QueryRow(r.Context(), `select content_type,coalesce(text_content,''),json_content::text from catalog_import_text_assets where revision_id=$1 and asset_path=$2
 union all select 'application/json',p.capability_document,null from catalog_import_revisions r join catalog_import_packages p on p.id=r.package_id
 where r.id=$1 and $2='compatibility/capabilities.json' and p.capability_document is not null`, revisionID, assetPath).Scan(&contentType, &text, &jsonContent)
	if err == nil {
		w.Header().Set("Content-Type", contentType)
		setPublicCacheControlIfAllowed(w, "private, no-cache, must-revalidate")
		if len(jsonContent) > 0 && string(jsonContent) != "null" {
			_, _ = w.Write(jsonContent)
		} else {
			_, _ = w.Write([]byte(text))
		}
		return
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusInternalServerError, "failed to read asset")
		return
	}
	err = s.db.QueryRow(r.Context(), `select content_type,data from catalog_import_binary_assets where revision_id=$1 and asset_path=$2`, revisionID, assetPath).Scan(&contentType, &binary)
	if err == nil {
		w.Header().Set("Content-Type", contentType)
		setPublicCacheControlIfAllowed(w, "private, no-cache, must-revalidate")
		_, _ = w.Write(binary)
		return
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusInternalServerError, "failed to read asset")
		return
	}
	s.redirectModExportMedia(w, r, revisionID, assetPath)
}

func (s *Server) modExportStructures(w http.ResponseWriter, r *http.Request) {
	revisionID := r.PathValue("revisionId")
	if !s.canReadModExportRevision(w, r, revisionID) {
		return
	}
	rows, err := s.db.Query(r.Context(), `select id,structure_id,asset_path,source_format,summary from catalog_import_structures where revision_id=$1 order by structure_id`, revisionID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to read structures")
		return
	}
	defer rows.Close()
	items := make([]map[string]any, 0)
	for rows.Next() {
		var id, structureID, assetPath, sourceFormat string
		var summary []byte
		if err = rows.Scan(&id, &structureID, &assetPath, &sourceFormat, &summary); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to decode structures")
			return
		}
		summaryValue, decodeErr := decodeModExportJSONObjectValue(summary, "structure summary")
		if decodeErr != nil {
			writeError(w, http.StatusInternalServerError, "failed to decode structures")
			return
		}
		item := map[string]any{"id": id, "structureId": structureID, "assetPath": assetPath, "sourceFormat": sourceFormat, "summary": summaryValue}
		items = append(items, item)
	}
	if err = rows.Err(); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to read structures")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (s *Server) modExportStructureTemplate(w http.ResponseWriter, r *http.Request) {
	revisionID := r.PathValue("revisionId")
	if !s.canReadModExportRevision(w, r, revisionID) {
		return
	}
	var contentType, name string
	var data []byte
	err := s.db.QueryRow(r.Context(),
		`select b.content_type,b.asset_path,b.data from catalog_import_structures s join catalog_import_binary_assets b on b.id=s.template_blob_id where s.id=$1 and s.revision_id=$2`,
		r.PathValue("structureId"), revisionID).Scan(&contentType, &name, &data)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "structure not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to read structure")
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Disposition", fmt.Sprintf("inline; filename*=UTF-8''%s", url.PathEscape(name)))
	setPublicCacheControlIfAllowed(w, "private, no-cache, must-revalidate")
	_, _ = w.Write(data)
}

func (s *Server) activateModExportRevision(w http.ResponseWriter, r *http.Request) {
	revisionID := r.PathValue("revisionId")
	var request struct {
		Status string `json:"status"`
		Note   string `json:"note"`
	}
	if err := decodeJSON(r, &request); err != nil {
		writeError(w, http.StatusBadRequest, "invalid review request")
		return
	}
	request.Status = strings.ToLower(strings.TrimSpace(request.Status))
	request.Note = strings.TrimSpace(request.Note)
	if request.Status != "approved" && request.Status != "rejected" {
		writeError(w, http.StatusBadRequest, "review status must be approved or rejected")
		return
	}
	if len(request.Note) > maxModExportReviewNoteBytes {
		writeError(w, http.StatusBadRequest, "review note is too long")
		return
	}
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to begin review")
		return
	}
	defer tx.Rollback(r.Context())
	var modID int64
	var namespace, sourceKind, status string
	var isActive bool
	var targetVersionID int64
	var overwriteExistingImportData bool
	var projectID string
	var submittedBy int64
	err = tx.QueryRow(r.Context(), `select revision.mod_id,revision.source_namespace,revision.source_kind,revision.status,revision.is_active,revision.target_version_id,job.overwrite_existing,mod.project_code,coalesce(revision.submitted_by,job.created_by,0)
		from catalog_import_revisions revision join catalog_import_jobs job on job.id=revision.job_id
		join mods mod on mod.id=revision.mod_id where revision.id=$1`, revisionID).
		Scan(&modID, &namespace, &sourceKind, &status, &isActive, &targetVersionID, &overwriteExistingImportData, &projectID, &submittedBy)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "export revision not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to read export revision")
		return
	}
	claims := currentClaims(r)
	if !canReviewProjectSubmission(claims, projectID, submittedBy) {
		writeError(w, http.StatusForbidden, "permission denied")
		return
	}
	if status != "ready" && status != "partial" {
		writeError(w, http.StatusConflict, "export revision is not ready")
		return
	}
	// The actual Worker/publication path takes advisory -> version row. A
	// reviewer must use the same order before locking a revision: row-first
	// review can otherwise deadlock against a Worker already owning advisory.
	_, err = lockImportedContentVersionTx(r.Context(), tx, targetVersionID)
	archived := errors.Is(err, pgx.ErrNoRows)
	if err != nil && !archived {
		writeError(w, http.StatusInternalServerError, "failed to lock target content version")
		return
	}
	allowed, err := catalogReviewerAllowedTx(r.Context(), tx, claims, projectID, submittedBy)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusUnauthorized, "review session is no longer active")
		return
	}
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "review permissions are temporarily unavailable")
		return
	}
	if !allowed {
		writeError(w, http.StatusForbidden, "permission denied")
		return
	}
	if archived {
		if err = cancelArchivedImportReviewTx(r.Context(), tx, revisionID, claims.Subject); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to cancel import for archived target")
			return
		}
		if err = tx.Commit(r.Context()); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to commit archived-target cancellation")
			return
		}
		writeError(w, http.StatusConflict, "target content version is no longer active; upload again after restoring it")
		return
	}
	err = tx.QueryRow(r.Context(), `select status,is_active from catalog_import_revisions where id=$1 for update`, revisionID).Scan(&status, &isActive)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusInternalServerError, "failed to lock export revision")
		return
	}
	if err != nil || (status != "ready" && status != "partial") {
		writeError(w, http.StatusConflict, "export revision is not ready")
		return
	}
	// Rejecting a published revision would leave its public projection behind.
	// Publication withdrawal is a separate, projection-aware state transition.
	if request.Status == "rejected" && isActive {
		writeError(w, http.StatusConflict, "published imports cannot be rejected; withdraw the publication first")
		return
	}
	audit := modExportRevisionReviewAudit{
		RevisionID: revisionID, Decision: request.Status, Note: request.Note,
		BeforeStatus: status, BeforeActive: isActive, ModID: modID, TargetVersionID: targetVersionID,
		Namespace: namespace, SourceKind: sourceKind, ActorID: claims.Subject,
		IP: s.requestClientLocation(r).IP, UserAgent: r.UserAgent(),
	}
	if request.Status == "rejected" {
		if _, err = tx.Exec(r.Context(), `update catalog_import_revisions set status='rejected',is_active=false,retired_at=now() where id=$1`, revisionID); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to reject export revision")
			return
		}
		audit.AfterStatus = "rejected"
		audit.AfterActive = false
		if err = recordModExportRevisionReviewTx(r.Context(), tx, audit); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to record export review")
			return
		}
		if err = recordImportReviewResult(r.Context(), tx, revisionID); err != nil {
			writeError(w, 500, "failed to record review outcome")
			return
		}
		if err = bumpCatalogDatasetVersionTx(r.Context(), tx); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to update catalog version")
			return
		}
		if err = tx.Commit(r.Context()); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to commit export review")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"id": revisionID, "status": "rejected", "isActive": false})
		return
	}
	if isActive {
		// A lost HTTP response can lead to the same approval being submitted
		// again. Preserve the original activation, projections and review audit.
		skipRequestActivity(r)
		writeJSON(w, http.StatusOK, map[string]any{"id": revisionID, "status": status, "isActive": true})
		return
	}
	if err = publishCatalogRevisionsTx(r.Context(), tx, []string{revisionID}, targetVersionID, overwriteExistingImportData, claims.Subject); err != nil {
		if errors.Is(err, errImportBaseline) || errors.Is(err, errVersionImportConflict) {
			writeError(w, http.StatusConflict, "export scope changed; compare and import again")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to publish export revision")
		return
	}
	audit.AfterStatus = status
	audit.AfterActive = true
	if err = recordModExportRevisionReviewTx(r.Context(), tx, audit); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to record export review")
		return
	}
	if err = recordImportReviewResult(r.Context(), tx, revisionID); err != nil {
		writeError(w, 500, "failed to record review outcome")
		return
	}
	if err = tx.Commit(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to commit export revision")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": revisionID, "status": status, "isActive": true})
}

type modExportRevisionReviewAudit struct {
	RevisionID      string
	Decision        string
	Note            string
	BeforeStatus    string
	BeforeActive    bool
	AfterStatus     string
	AfterActive     bool
	ModID           int64
	TargetVersionID int64
	Namespace       string
	SourceKind      string
	ActorID         int64
	IP              string
	UserAgent       string
}

func recordModExportRevisionReviewTx(ctx context.Context, tx pgx.Tx, audit modExportRevisionReviewAudit) error {
	_, err := tx.Exec(ctx, `insert into audit_events(
		aggregate_type,aggregate_key,actor_id,action,ip,user_agent,metadata)
		values('catalog_import_revision',$1,$2,$3,$4,$5,jsonb_build_object(
			'decision',$6::text,'note',$7::text,'beforeStatus',$8::text,'beforeActive',$9::boolean,
			'afterStatus',$10::text,'afterActive',$11::boolean,'modId',$12::bigint,'targetVersionId',$13::bigint,
			'namespace',$14::text,'sourceKind',$15::text))`,
		audit.RevisionID, audit.ActorID, "review_"+audit.Decision, audit.IP, audit.UserAgent,
		audit.Decision, audit.Note, audit.BeforeStatus, audit.BeforeActive,
		audit.AfterStatus, audit.AfterActive, audit.ModID, audit.TargetVersionID,
		audit.Namespace, audit.SourceKind)
	if err != nil {
		return fmt.Errorf("record mod export revision review: %w", err)
	}
	return nil
}

func (s *Server) canReadModExportRevision(w http.ResponseWriter, r *http.Request, revisionID string) bool {
	var identity modIdentityRecord
	var active bool
	var submittedBy int64
	err := s.db.QueryRow(r.Context(), `select m.id,m.project_code,m.slug,m.submitted_by,
		(e.is_active and e.status in ('ready','partial') and version.status='active' and version.mod_id=m.id and m.review_status='approved'),coalesce(e.submitted_by,job.created_by,0)
		from catalog_import_revisions e
		join mods m on m.id=e.mod_id
		join catalog_import_jobs job on job.id=e.job_id
		join mod_content_versions version on version.id=e.target_version_id
		where e.id=$1`, revisionID).Scan(&identity.ID, &identity.UniqueID, &identity.SiteID, &identity.SubmittedByID, &active, &submittedBy)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "export revision not found")
		return false
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to read export revision")
		return false
	}
	claims := currentClaims(r)
	if !active && !canEditMod(claims, identity) && !canReviewProjectSubmission(claims, identity.UniqueID, submittedBy) {
		writeError(w, http.StatusForbidden, "export revision is awaiting review")
		return false
	}
	if !active {
		w.Header().Set("Cache-Control", "private, no-store")
		w.Header().Add("Vary", "Authorization")
		w.Header().Add("Vary", "Cookie")
	}
	return true
}

func setPublicCacheControlIfAllowed(w http.ResponseWriter, value string) {
	if w.Header().Get("Cache-Control") == "" {
		w.Header().Set("Cache-Control", value)
	}
}

func (s *Server) redirectModExportMedia(w http.ResponseWriter, r *http.Request, revisionID, assetPath string) {
	var objectKey, contentType, digest, bucket, endpoint, region string
	var cname bool
	var byteLength int64
	// A reviewer can read pending media on this same route. Only mark a
	// redirect embeddable when the exact derived PNG is also public on its own.
	var publicPNG bool
	const mediaSQL = `select f.object_key,m.content_type,m.byte_length,
		m.sha256,f.bucket,f.api_endpoint,f.region,f.use_cname,(m.media_kind='png'
 and revision.is_active and revision.status in ('ready','partial')
		 and version.status='active' and mod.review_status='approved')
		from catalog_import_media m join oss_files f on f.id=m.oss_file_id
		join catalog_import_revisions revision on revision.id=m.revision_id
		join mods mod on mod.id=revision.mod_id
		join mod_content_versions version on version.id=revision.target_version_id and version.mod_id=mod.id
		where m.revision_id=$1 and m.asset_path=$2 and f.status='active' and f.scan_status in ('clean','trusted_generated')
 and f.content_type=m.content_type and f.stored_sha256=m.sha256 and f.sha256=m.sha256 and f.size_bytes=m.byte_length and m.byte_length>0
 and ((m.media_kind='png' and f.raster_digest=m.sha256 and m.content_type='image/png') or
 (m.media_kind='translation_bundle' and m.content_type='application/gzip' and m.asset_path like '_locales/%.json.gz'))`
	err := s.db.QueryRow(r.Context(), mediaSQL, revisionID, assetPath).
		Scan(&objectKey, &contentType, &byteLength, &digest, &bucket, &endpoint, &region, &cname, &publicPNG)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "asset not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to read media asset")
		return
	}
	cfg, e := s.ossConfigFromSettingsStrictWithQueryer(r.Context(), s.db)
	if e != nil || !cfg.Enabled {
		writeAPIError(w, 503, "OSS_STORAGE_UNAVAILABLE", "storage unavailable", 15, nil)
		return
	}
	if bucket != cfg.Bucket || endpoint != cfg.Endpoint || region != cfg.Region || cname != cfg.UseCName {
		writeError(w, 404, "asset not found")
		return
	}
	authorize := func() bool {
		ctx := r.Context()
		err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
			if e := s.lockOSSSettingsRevision(ctx, tx, cfg); e != nil {
				return e
			}
			var key, mime, sha, b, ep, reg string
			var n int64
			var use, public bool
			if e := tx.QueryRow(ctx, mediaSQL+" for share", revisionID, assetPath).Scan(&key, &mime, &n, &sha, &b, &ep, &reg, &use, &public); e != nil {
				return e
			}
			if key != objectKey || mime != contentType || sha != digest || byteLength != n || b != bucket || ep != endpoint || reg != region || use != cname || public != publicPNG {
				return errOSSCompletedIdentityConflict
			}
			if public {
				return nil
			}
			var identity modIdentityRecord
			var active bool
			var submitted int64
			if e := tx.QueryRow(ctx, `select m.id,m.project_code,m.slug,m.submitted_by,
 e.is_active and e.status in ('ready','partial') and v.status='active' and v.mod_id=m.id and m.review_status='approved',coalesce(e.submitted_by,j.created_by,0)
 from catalog_import_revisions e join mods m on m.id=e.mod_id join catalog_import_jobs j on j.id=e.job_id join mod_content_versions v on v.id=e.target_version_id where e.id=$1 for share`, revisionID).Scan(&identity.ID, &identity.UniqueID, &identity.SiteID, &identity.SubmittedByID, &active, &submitted); e != nil {
				return e
			}
			if active {
				return nil
			}
			actor, e := resolveCurrentWriteActorTx(ctx, tx, currentClaims(r))
			if e != nil {
				return e
			}
			if !canEditMod(actor, identity) && !canReviewProjectSubmission(actor, identity.UniqueID, submitted) {
				return errWritePermissionDenied
			}
			return nil
		})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) || errors.Is(err, errWritePermissionDenied) || errors.Is(err, errOSSCompletedIdentityConflict) {
				writeError(w, 404, "asset not found")
			} else {
				writeAPIError(w, 503, "OSS_STORAGE_UNAVAILABLE", "storage unavailable", 15, nil)
			}
			return false
		}
		return true
	}
	if r.URL.Query().Get("proxy") == "renderer" && isRendererTextureAsset(assetPath) {
		if contentType != "image/png" {
			writeError(w, 404, "asset not found")
			return
		}
		if byteLength > 4*1024*1024 {
			writeError(w, http.StatusRequestEntityTooLarge, "renderer texture exceeds proxy limit")
			return
		}
		client, clientErr := configuredOSSClient(cfg, false)
		if clientErr != nil {
			writeError(w, http.StatusServiceUnavailable, clientErr.Error())
			return
		}
		result, getErr := client.GetObject(r.Context(), &aliyunoss.GetObjectRequest{Bucket: aliyunoss.Ptr(cfg.Bucket), Key: aliyunoss.Ptr(objectKey)})
		if getErr != nil {
			writeError(w, http.StatusBadGateway, "failed to read renderer texture")
			return
		}
		data, err := readVerifiedExportMedia(result.Body, byteLength, digest)
		closeErr := result.Body.Close()
		if err != nil || closeErr != nil {
			w.Header().Set("Cache-Control", "private, no-store")
			writeError(w, 502, "invalid renderer texture")
			return
		}
		if authorize() {
			writeCheckedExportBytes(w, r, contentType, digest, data)
		}
		return
	}
	w.Header().Set("Cache-Control", "private, no-store")
	access, err := s.resolveOSSObjectAccessWithConfig(r.Context(), cfg, objectKey, ossObjectAccessOptions{})
	if err != nil {
		writeError(w, 502, "failed to generate OSS access URL")
		return
	}
	if !authorize() {
		return
	}
	if err = s.commitRequestActivity(r); err != nil {
		writeError(w, 500, "failed to persist download activity")
		return
	}
	http.Redirect(anonymousPublicRasterRedirect(w, publicPNG), r, access.URL, http.StatusTemporaryRedirect)
}

func isRendererTextureAsset(assetPath string) bool {
	return strings.HasPrefix(assetPath, "assets/") && strings.Contains(assetPath, "/textures/") && strings.HasSuffix(strings.ToLower(assetPath), ".png")
}

func jsonValue(raw []byte) any {
	var value any
	if json.Unmarshal(raw, &value) != nil {
		return map[string]any{}
	}
	return value
}

func readVerifiedExportMedia(reader io.Reader, n int64, digest string) ([]byte, error) {
	if n <= 0 || n > 32<<20 {
		return nil, errors.New("invalid media length")
	}
	raw, err := io.ReadAll(io.LimitReader(reader, n+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) != n || sha256Hex(raw) != digest {
		return nil, errors.New("invalid media integrity")
	}
	return raw, nil
}
func writeCheckedExportBytes(w http.ResponseWriter, r *http.Request, contentType, digest string, data []byte) {
	setPublicCacheControlIfAllowed(w, "private, no-cache, must-revalidate")
	etag := strconv.Quote(digest)
	w.Header().Set("ETag", etag)
	if r.Header.Get("If-None-Match") == etag {
		w.WriteHeader(304)
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	_, _ = w.Write(data)
}
func (s *Server) modExportMesh(w http.ResponseWriter, r *http.Request) {
	rev, digest := r.PathValue("revisionId"), r.PathValue("digest")
	if !s.canReadModExportRevision(w, r, rev) {
		return
	}
	if len(digest) != 64 || strings.Trim(digest, "0123456789abcdef") != "" {
		writeError(w, 400, "invalid mesh digest")
		return
	}
	var data []byte
	err := s.db.QueryRow(r.Context(), `select payload from block_entity_meshes where revision_id=$1 and digest=$2`, rev, digest).Scan(&data)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, 404, "mesh not found")
		return
	}
	if err != nil || sha256Hex(data) != digest {
		writeError(w, 500, "failed to read mesh")
		return
	}
	writeCheckedExportBytes(w, r, "application/json", digest, data)
}
func (s *Server) countExportEntries(ctx context.Context, revisionID string, registries []string, query string, canonicalItemsAndBlocks bool) (int, error) {
	var total int
	err := s.db.QueryRow(ctx, `
		select count(*)::int
		from resource_import_snapshots snapshot
		join game_resources resource on resource.entity_id=snapshot.resource_id
		where snapshot.revision_id=$1 and snapshot.registry=any($2::text[])
		  and ($3='' or resource.canonical_id ilike '%' || $3 || '%' or snapshot.names::text ilike '%' || $3 || '%')
		  and (not $4 or snapshot.registry<>'items' or not exists(
			select 1 from game_resource_asset_bindings binding
			join resource_import_snapshots block_snapshot on block_snapshot.id=binding.snapshot_id
			where binding.item_resource_id=resource.entity_id and block_snapshot.revision_id=snapshot.revision_id
		  ))`,
		revisionID, registries, query, canonicalItemsAndBlocks).Scan(&total)
	return total, err
}
