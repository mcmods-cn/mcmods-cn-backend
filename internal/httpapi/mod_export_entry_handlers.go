package httpapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5"
)

const maxModExportEntryMarkdownBytes = 256 * 1024

type modExportEntryDetailResponse struct {
	RevisionID              string                           `json:"revisionId"`
	Registry                string                           `json:"registry"`
	ObjectID                string                           `json:"objectId"`
	IconPath                string                           `json:"iconPath"`
	PreviewPath             string                           `json:"previewPath"`
	BlockstatePath          string                           `json:"blockstatePath,omitempty"`
	TexturePaths            []string                         `json:"texturePaths"`
	NameLocale              string                           `json:"nameLocale"`
	NameProvenance          string                           `json:"nameProvenance"`
	BodyLocale              string                           `json:"bodyLocale"`
	BodyProvenance          string                           `json:"bodyProvenance"`
	RecipesHasMore          bool                             `json:"recipesHasMore"`
	RecipesNextCursor       string                           `json:"recipesNextCursor"`
	UsesHasMore             bool                             `json:"usesHasMore"`
	UsesNextCursor          string                           `json:"usesNextCursor"`
	PublicID                string                           `json:"publicId"`
	Data                    map[string]any                   `json:"data"`
	EntryTypeCode           string                           `json:"entryTypeCode"`
	DefinitionSchemaVersion int                              `json:"definitionSchemaVersion"`
	Name                    string                           `json:"name"`
	Summary                 string                           `json:"summary"`
	ContentMarkdown         string                           `json:"contentMarkdown"`
	ContentLocale           string                           `json:"contentLocale"`
	ContentProvenance       string                           `json:"contentProvenance"`
	ModelAvailable          bool                             `json:"modelAvailable"`
	ModelAssetPaths         []string                         `json:"modelAssetPaths"`
	BlockEntityModel        *modExportBlockEntityModelDetail `json:"blockEntityModel,omitempty"`
	Recipes                 []any                            `json:"recipes"`
	Uses                    []any                            `json:"uses"`
	Versions                []map[string]any                 `json:"versions"`
}

type modExportBlockEntityModelDetail struct {
	BlockID         string                              `json:"blockId"`
	BlockEntityType string                              `json:"blockEntityTypeId"`
	ModelSource     string                              `json:"modelSource"`
	ModelAvailable  bool                                `json:"modelAvailable"`
	Variants        []modExportBlockEntityVariantDetail `json:"variants"`
}

type modExportBlockEntityVariantDetail struct {
	VariantID       string           `json:"variantId"`
	OBJPath         string           `json:"objPath"`
	MeshPath        string           `json:"meshPath"`
	VertexCount     int              `json:"vertexCount"`
	QuadCount       int              `json:"quadCount"`
	CoordinateSpace string           `json:"coordinateSpace"`
	UVSpace         string           `json:"uvSpace"`
	UVOrigin        string           `json:"uvOrigin"`
	UVComplete      bool             `json:"uvComplete"`
	Textures        []map[string]any `json:"textures"`
	MeshURL         string           `json:"meshUrl,omitempty"`
	MeshDigest      string           `json:"meshSha256,omitempty"`
	MeshBytes       int64            `json:"meshByteLength"`
}

func (s *Server) modExportEntryDetail(w http.ResponseWriter, r *http.Request) {
	revisionID := r.PathValue("revisionId")
	if !s.canReadModExportRevision(w, r, revisionID) {
		return
	}
	registry := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("registry")))
	objectID := strings.TrimSpace(r.URL.Query().Get("objectId"))
	entityPublicID := strings.TrimSpace(r.URL.Query().Get("publicId"))
	if !isExportRegistryName(registry) || (objectID == "" && entityPublicID == "") {
		writeError(w, http.StatusBadRequest, "registry and publicId or objectId are required")
		return
	}
	var resourceID, modID int64
	var publicID, entryTypeCode, iconPath, previewPath string
	var definitionSchemaVersion int
	var snapshotData []byte
	err := s.db.QueryRow(r.Context(), `with `+disabledBuiltinFieldsCTE+`
		select resource.entity_id,entity.public_id,resource.canonical_id,revision.mod_id,
		snapshot.entry_type_code,snapshot.definition_schema_version,`+visibleSnapshotData+`,`+snapshotRasterColumns+`
		from resource_import_snapshots snapshot
		join game_resources resource on resource.entity_id=snapshot.resource_id`+importedFieldPolicyJoin+`
		join catalog_entities entity on entity.id=resource.entity_id
		join catalog_import_revisions revision on revision.id=snapshot.revision_id
		where snapshot.revision_id=$1 and snapshot.registry=$2
		and (($3<>'' and entity.public_id=$3) or ($3='' and resource.canonical_id=$4))`,
		revisionID, registry, entityPublicID, objectID).Scan(&resourceID, &publicID, &objectID, &modID, &entryTypeCode, &definitionSchemaVersion, &snapshotData, &iconPath, &previewPath)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "entry not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to read entry")
		return
	}
	data, err := decodeModExportEntryData(snapshotData)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to decode entry data")
		return
	}
	response := modExportEntryDetailResponse{
		PublicID: publicID, RevisionID: revisionID, Registry: registry, ObjectID: objectID, IconPath: iconPath, PreviewPath: previewPath, TexturePaths: []string{}, Data: data, EntryTypeCode: entryTypeCode, DefinitionSchemaVersion: definitionSchemaVersion,
		ModelAssetPaths: []string{}, Recipes: []any{}, Uses: []any{}, Versions: []map[string]any{},
	}
	recipeResourceID := resourceID
	primary, secondary := s.requestContentLocales(r)
	if requested, ok := optionalExportContentLocale(r.URL.Query().Get("locale")); ok {
		primary = requested
	}
	if requested, ok := optionalExportContentLocale(r.URL.Query().Get("secondaryLocale")); ok {
		secondary = requested
	}
	locale := primary
	items := []map[string]any{{"data": response.Data}}
	if registry == "loot_tables" {
		if err = s.decorateLootTableResources(r.Context(), revisionID, items, primary, secondary); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to resolve loot table resources")
			return
		}
	}
	if registry == "items" {
		if err = s.decorateCompatibleEnchantmentResources(r.Context(), revisionID, items, primary, secondary); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to resolve compatible enchantments")
			return
		}
	}
	if err = s.decorateLootTableReferences(r.Context(), revisionID, items, primary, secondary); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to resolve loot table references")
		return
	}
	if err = s.decorateCanonicalDefinitionReferences(r.Context(), revisionID, items, primary, secondary); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to resolve resource references")
		return
	}
	localized, localizationErr := s.loadCatalogLocalizationDescriptors(r.Context(), publicID)
	if localizationErr != nil && !errors.Is(localizationErr, pgx.ErrNoRows) {
		writeError(w, http.StatusInternalServerError, "failed to resolve entry localization")
		return
	}
	if localizationErr == nil {
		available := make([]string, 0, len(localized.Localizations))
		for availableLocale := range localized.Localizations {
			available = append(available, availableLocale)
		}
		resolution := resolveContentLocale(primary, secondary, localized.DefaultLocale, available)
		if content, ok := localized.Localizations[resolution.ResolvedLocale]; ok {
			if !s.selectedLocalizationBody(w, r, localized, &content) {
				return
			}
			response.Name = content.Name
			response.Summary = content.Summary
			response.ContentMarkdown = content.ContentMarkdown
			if strings.TrimSpace(content.Name) != "" {
				response.NameLocale, response.NameProvenance = content.Locale, content.Provenance
			}
			if strings.TrimSpace(content.ContentMarkdown) != "" {
				response.BodyLocale, response.BodyProvenance = content.Locale, content.Provenance
			}
		}
	}
	if strings.TrimSpace(response.Name) == "" {
		var translationKey string
		var importedNames []byte
		nameErr := s.db.QueryRow(r.Context(), `select translation_key,names
			from resource_import_snapshots where revision_id=$1 and resource_id=$2`,
			revisionID, resourceID).Scan(&translationKey, &importedNames)
		if nameErr != nil && !errors.Is(nameErr, pgx.ErrNoRows) {
			writeError(w, http.StatusInternalServerError, "failed to resolve imported entry name")
			return
		}
		if nameErr == nil {
			names, decodeErr := decodeModExportJSONObjectValue(importedNames, "imported entry names")
			if decodeErr != nil {
				writeError(w, http.StatusInternalServerError, "failed to resolve imported entry name")
				return
			}
			item := map[string]any{"translationKey": translationKey, "names": names}
			if nameErr = s.decorateExportTranslationNames(r.Context(), revisionID, primary, []map[string]any{item}); nameErr != nil {
				writeError(w, http.StatusInternalServerError, "failed to resolve imported entry translation")
				return
			}
			names, _ = item["names"].(map[string]any)
			available := make([]string, 0, len(names))
			for availableLocale := range names {
				available = append(available, availableLocale)
			}
			resolution := resolveContentLocale(primary, secondary, "en-US", available)
			response.Name, _ = names[resolution.ResolvedLocale].(string)
			if response.Name != "" {
				response.NameLocale = resolution.ResolvedLocale
				response.NameProvenance = "import"
			}
		}
	}
	if strings.TrimSpace(response.ContentMarkdown) == "" {
		response.ContentMarkdown = ""
		var pageLocale, pageMarkdown string
		pageErr := s.db.QueryRow(r.Context(), `
			select locale,content_markdown from knowledge_pages
			where entity_id=$1 and content_markdown ~ '[^[:space:]]' and locale=any($2::text[])
			order by array_position($2::text[],locale) limit 1`,
			resourceID, []string{primary, secondary, "zh-CN", "zh-TW", "en-US"}).Scan(&pageLocale, &pageMarkdown)
		if pageErr != nil && !errors.Is(pageErr, pgx.ErrNoRows) {
			writeError(w, http.StatusInternalServerError, "failed to read entry knowledge page")
			return
		}
		if pageErr == nil && pageMarkdown != "" {
			response.ContentMarkdown = pageMarkdown
			response.BodyLocale, response.BodyProvenance = pageLocale, "knowledge"
		}
	}
	versionCarrier := map[string]any{"publicId": publicID, "versions": []map[string]any{}}
	if err = s.decorateResourceVersionRows(r.Context(), []map[string]any{versionCarrier}, primary, secondary); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to resolve entry versions")
		return
	}
	response.Versions, _ = versionCarrier["versions"].([]map[string]any)
	if registry == "blocks" {
		var itemResourceID sql.NullInt64
		var blockstatePath, itemModelPath string
		var modelPaths, texturePaths []string
		// Older workers let a model shadow a texture at the same resource
		// location. Recover only declared, registered PNGs in this revision.
		bindingErr := s.db.QueryRow(r.Context(), `
			select binding.item_resource_id,binding.blockstate_path,binding.item_model_path,binding.model_paths,
			array(select distinct media.asset_path from (
				select unnest(binding.texture_paths) path
				union all
				select 'assets/' || case when strpos(t.value,':')>0 then replace(t.value,':','/textures/')
					else split_part(model.asset_path,'/',2)||'/textures/'||t.value end || '.png'
				from unnest(binding.model_paths) p(path)
				join catalog_import_text_assets model on model.revision_id=snapshot.revision_id and model.asset_path=p.path
				cross join lateral jsonb_each_text(case when jsonb_typeof(model.json_content->'textures')='object'
					then model.json_content->'textures' else '{}'::jsonb end) t
				where t.value not like '#%'
			) candidate join catalog_import_media media on media.revision_id=snapshot.revision_id
			 and media.asset_path=candidate.path and media.media_kind='png'
			 join oss_files raster on raster.id=media.oss_file_id and raster.status='active'
			 and raster.scan_status in ('clean','trusted_generated') and raster.raster_digest=media.sha256
			 order by media.asset_path limit 4096)
			from game_resource_asset_bindings binding
			join resource_import_snapshots snapshot on snapshot.id=binding.snapshot_id
			where snapshot.revision_id=$1 and binding.block_resource_id=$2`,
			revisionID, resourceID).Scan(&itemResourceID, &blockstatePath, &itemModelPath, &modelPaths, &texturePaths)
		if bindingErr != nil && !errors.Is(bindingErr, pgx.ErrNoRows) {
			writeError(w, http.StatusInternalServerError, "failed to read block resource binding")
			return
		}
		response.BlockstatePath = blockstatePath
		response.TexturePaths = append(response.TexturePaths, texturePaths...)
		paths := make(map[string]struct{}, 2+len(modelPaths)+len(texturePaths))
		for _, assetPath := range append([]string{blockstatePath, itemModelPath}, append(modelPaths, texturePaths...)...) {
			if assetPath != "" {
				paths[assetPath] = struct{}{}
			}
		}
		response.BlockEntityModel, err = s.loadModExportBlockEntityModel(r.Context(), revisionID, resourceID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to read block entity model")
			return
		}
		if response.BlockEntityModel != nil {
			response.ModelAvailable = response.BlockEntityModel.ModelAvailable
			for _, variant := range response.BlockEntityModel.Variants {
				if variant.OBJPath != "" {
					paths[variant.OBJPath] = struct{}{}
				}
				if variant.MeshPath != "" {
					paths[variant.MeshPath] = struct{}{}
				}
				for _, texture := range variant.Textures {
					if texturePath, ok := texture["path"].(string); ok && texturePath != "" {
						paths[texturePath] = struct{}{}
					}
				}
			}
		}
		response.ModelAssetPaths = sortedExportPaths(paths)
		response.ModelAvailable = response.ModelAvailable || blockstatePath != ""
		if itemResourceID.Valid {
			recipeResourceID = itemResourceID.Int64
		}
	}
	if registry == "items" || registry == "blocks" {
		q := r.URL.Query()
		layouts := q.Get("includeLayouts") == "1"
		maxRecipes := 100
		if layouts {
			maxRecipes = 20
		}
		limit, valid := parsePageLimit(q.Get("recipeLimit"), maxRecipes, maxRecipes)
		alimit, validAlt := parsePageLimit(q.Get("alternativeLimit"), 16, 64)
		offset, ok := parseBoundedOffset(q.Get("alternativeOffset"), 10000000)
		if !ok || !valid || !validAlt {
			writeError(w, 400, "invalid recipe expansion page")
			return
		}
		page := exportRecipePage{limit: limit, layouts: layouts, alternativeLimit: alimit, alternativeOffset: offset}
		page.produces, err = decodeModExportPageCursor(q.Get("recipesCursor"), revisionID, "recipes:"+publicID)
		if err == nil {
			page.uses, err = decodeModExportPageCursor(q.Get("usesCursor"), revisionID, "uses:"+publicID)
		}
		if err != nil || page.produces.Second != "" || page.uses.Second != "" || page.produces.Ordinal != 0 || page.uses.Ordinal != 0 {
			writeError(w, 400, "invalid recipe cursor")
			return
		}
		response.Recipes, response.Uses, err = s.readExportRecipePage(r.Context(), revisionID, recipeResourceID, locale, page)
		response.RecipesHasMore, response.RecipesNextCursor = page.trim(&response.Recipes, page.produces)
		response.UsesHasMore, response.UsesNextCursor = page.trim(&response.Uses, page.uses)
		if err != nil {
			if errors.Is(err, errRecipeLayoutBudget) {
				writeAPIError(w, 422, "RECIPE_EXPANSION_LIMIT", "reduce recipeLimit or alternativeLimit", 0, nil)
				return
			}
			writeError(w, http.StatusInternalServerError, "failed to read entry recipes")
			return
		}
	}
	response.ContentLocale, response.ContentProvenance = response.BodyLocale, response.BodyProvenance
	if response.ContentLocale == "" {
		response.ContentLocale, response.ContentProvenance = response.NameLocale, response.NameProvenance
	}
	if response.ContentLocale != "" {
		w.Header().Set("Content-Language", response.ContentLocale)
	}
	if r.URL.Query().Get("includeLayouts") == "1" {
		dedupeExportLayouts(response.Recipes, response.Uses)
		w.Header().Set("X-Recipe-Layout-Version", "2")
		writeLimitedPage(w, response, 8<<20)
		return
	}
	writeJSON(w, http.StatusOK, response)
}

func decodeModExportEntryData(raw []byte) (map[string]any, error) {
	data := make(map[string]any)
	if len(raw) == 0 {
		return data, nil
	}
	if err := json.Unmarshal(raw, &data); err != nil {
		return nil, err
	}
	if data == nil {
		data = make(map[string]any)
	}
	return data, nil
}

func (s *Server) loadModExportBlockEntityModel(ctx context.Context, revisionID string, resourceID int64) (*modExportBlockEntityModelDetail, error) {
	var modelID string
	model := &modExportBlockEntityModelDetail{Variants: []modExportBlockEntityVariantDetail{}}
	err := s.db.QueryRow(ctx, `select id,block_id,block_entity_type_id,model_source,model_available
		from block_entity_model_snapshots where revision_id=$1 and block_resource_id=$2`, revisionID, resourceID).
		Scan(&modelID, &model.BlockID, &model.BlockEntityType, &model.ModelSource, &model.ModelAvailable)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	rows, err := s.db.Query(ctx, `select variant_id,obj_path,mesh_path,vertex_count,quad_count,coordinate_space,
		uv_space,uv_origin,uv_complete,textures,coalesce(m.digest,''),coalesce(octet_length(m.payload),0) from block_entity_model_variants v
 left join block_entity_meshes m on (m.revision_id,m.digest)=(v.mesh_revision_id,v.mesh_digest) and m.revision_id=$2
		where model_snapshot_id=$1 order by case variant_id when 'single' then 0 when 'default' then 1 else 2 end,variant_id`, modelID, revisionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var variant modExportBlockEntityVariantDetail
		var texturesRaw []byte
		if err = rows.Scan(&variant.VariantID, &variant.OBJPath, &variant.MeshPath, &variant.VertexCount,
			&variant.QuadCount, &variant.CoordinateSpace, &variant.UVSpace, &variant.UVOrigin,
			&variant.UVComplete, &texturesRaw, &variant.MeshDigest, &variant.MeshBytes); err != nil {
			return nil, err
		}
		variant.Textures = []map[string]any{}

		if len(texturesRaw) > 0 {
			if err = decodeModExportJSON(texturesRaw, &variant.Textures, "block entity variant textures"); err != nil {
				return nil, fmt.Errorf("variant %s: %w", variant.VariantID, err)
			}
			if variant.Textures == nil {
				return nil, fmt.Errorf("variant %s textures must be a JSON array", variant.VariantID)
			}
		}
		if variant.MeshDigest != "" {
			variant.MeshURL = "/api/v1/export-revisions/" + revisionID + "/meshes/" + variant.MeshDigest
		}
		model.Variants = append(model.Variants, variant)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	return model, nil
}

func publishModExportEntryContentTx(ctx context.Context, tx pgx.Tx, revisionID, entityID int64, locale, markdown string, actorID int64) error {
	_, err := tx.Exec(ctx, `
		insert into knowledge_pages(entity_id,locale,content_markdown,updated_by,published_revision_id)
		values($1,$2,$3,$4,$5)
		on conflict(entity_id,locale) do update set
		content_markdown=excluded.content_markdown,updated_by=excluded.updated_by,
		published_revision_id=excluded.published_revision_id,updated_at=now()`,
		entityID, locale, markdown, nullableActorID(actorID), revisionID)
	return err
}

func (s *Server) modExportRecipesForObject(ctx context.Context, revisionID string, resourceID int64, locale string) ([]any, []any, error) {
	return s.readExportRecipePage(ctx, revisionID, resourceID, locale, exportRecipePage{limit: 100, layouts: true, exact: true})
}

type exportRecipePage struct {
	alternativeLimit, alternativeOffset int
	produces, uses                      modExportPageCursor
	limit                               int
	layouts, exact                      bool
}

func (p exportRecipePage) trim(rows *[]any, cursor modExportPageCursor) (bool, string) {
	if len(*rows) <= p.limit {
		return false, ""
	}
	*rows = (*rows)[:p.limit]
	cursor.First = (*rows)[p.limit-1].(map[string]any)["entityId"].(string)
	return true, encodeModExportPageCursor(cursor)
}
func (s *Server) readExportRecipePage(ctx context.Context, revisionID string, resourceID int64, locale string, page exportRecipePage) ([]any, []any, error) {
	n := page.limit
	if !page.exact {
		n++
	}
	produces := make([]any, 0, 8)
	uses := make([]any, 0, 8)
	decorations := make([]map[string]any, 0, 16)
	rows, err := s.db.Query(ctx, `with preferred as (
		select minecraft_version,loader from catalog_import_revisions where id=$1
	), ranked as (
		select binding.recipe_snapshot_id,snapshot.recipe_id,bool_or(slot.role in ('output','byproduct')) produces,
			bool_or(slot.role in ('input','catalyst')) uses,
			row_number() over(partition by snapshot.recipe_id order by (snapshot.revision_id=$1) desc,
			(revision.minecraft_version=preferred.minecraft_version) desc,
			(revision.loader=preferred.loader) desc,coalesce(revision.activated_at,revision.created_at) desc,snapshot.id) rank
		from recipe_import_binding_candidates alternative
		join recipe_import_bindings binding on binding.id=alternative.binding_id
		join recipe_template_import_slots slot on slot.id=binding.template_slot_id
		join recipe_import_snapshots snapshot on snapshot.id=binding.recipe_snapshot_id
		join catalog_import_revisions revision on revision.id=snapshot.revision_id
		cross join preferred
		where alternative.resource_id=$2 and binding.ingredient_present
			and (snapshot.revision_id=$1 or (`+publicImportRevisionSQL+`))
		group by binding.recipe_snapshot_id,snapshot.id,snapshot.recipe_id,snapshot.revision_id,
			revision.minecraft_version,revision.loader,preferred.minecraft_version,preferred.loader,
			revision.activated_at,revision.created_at
	), roles as (
		(select recipe_snapshot_id,true produces,false uses from ranked
		 where rank=1 and produces and ($3='' or recipe_id>(select id from catalog_entities where public_id=$3)) order by recipe_id limit $5)
		union all
		(select recipe_snapshot_id,false,true from ranked
		 where rank=1 and uses and ($4='' or recipe_id>(select id from catalog_entities where public_id=$4)) order by recipe_id limit $5)
	), selected as (
		select recipe_snapshot_id,bool_or(produces) produces,bool_or(uses) uses
		from roles group by recipe_snapshot_id
	)
	select recipe_entity.public_id,recipe_type.canonical_id,snapshot.id,selected.produces,selected.uses,snapshot.revision_id,
		coalesce(recipe.canonical_source_id,snapshot.source_recipe_id)
	from selected join recipe_import_snapshots snapshot on snapshot.id=selected.recipe_snapshot_id
	join recipes recipe on recipe.entity_id=snapshot.recipe_id
	join catalog_entities recipe_entity on recipe_entity.id=recipe.entity_id
	join recipe_types recipe_type on recipe_type.entity_id=recipe.recipe_type_id
	order by recipe.entity_id`, revisionID, resourceID, page.produces.First, page.uses.First, n)
	if err != nil {
		return produces, uses, err
	}
	defer rows.Close()
	for rows.Next() {
		var recipePublicID, recipeTypeID, snapshotID, sourceRevisionID, sourceRecipeID string
		var isProduced, isUsed bool
		if err = rows.Scan(&recipePublicID, &recipeTypeID, &snapshotID, &isProduced, &isUsed, &sourceRevisionID, &sourceRecipeID); err != nil {
			return produces, uses, err
		}
		recipe := map[string]any{"entityId": recipePublicID, "id": recipePublicID, "recipeId": sourceRecipeID, "type": recipeTypeID,
			"recipeSnapshotId": snapshotID, "revisionId": sourceRevisionID}
		if page.layouts && (isProduced && len(produces) < page.limit || isUsed && len(uses) < page.limit) {
			decorations = append(decorations, recipe)
		}
		if isProduced {
			produces = append(produces, recipe)
		}
		if isUsed {
			uses = append(uses, recipe)
		}
	}
	if err = rows.Err(); err != nil {
		return produces, uses, err
	}
	if !page.layouts {
		return produces, uses, nil
	}
	if err = s.hydrateRecipeLayoutPage(ctx, decorations, page); err != nil {
		return produces, uses, err
	}

	if err = s.decorateRecipeResources(ctx, decorations, locale); err != nil {
		return produces, uses, err
	}
	return produces, uses, nil
}

func normalizeExportContentLocale(value string) string {
	value = normalizeContentLocale(value)
	if value == "" || len(value) > 32 || !validContentLocaleTag(value) {
		return "zh-CN"
	}
	return value
}

func optionalExportContentLocale(value string) (string, bool) {
	if strings.TrimSpace(value) == "" {
		return "", false
	}
	value = normalizeContentLocale(value)
	if value == "" || len(value) > 32 || !validContentLocaleTag(value) {
		return "", false
	}
	return value, true
}

func dedupeExportLayouts(produced, used []any) {
	ids := map[string]bool{}
	for _, v := range produced {
		r := v.(map[string]any)
		if r["layout"] != nil {
			ids[r["entityId"].(string)] = true
		}
	}
	for i, v := range used {
		r := v.(map[string]any)
		id := r["entityId"].(string)
		if ids[id] {
			r = maps.Clone(r)
			delete(r, "layout")
			r["layoutRef"] = id
			used[i] = r
		}
	}
}
