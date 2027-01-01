package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"

	"github.com/jackc/pgx/v5"
)

const latestGlobalExportScopeCTE = `
latest_packages as (
	select distinct on (revision.mod_id) revision.mod_id,revision.package_id
	from catalog_import_revisions revision
 where ` + publicImportRevisionSQL + ` and revision.source_kind<>'iconexporter'
	order by revision.mod_id,coalesce(revision.activated_at,revision.created_at) desc,revision.created_at desc,revision.package_id desc
), latest_revisions as (
	select revision.* from catalog_import_revisions revision
	join latest_packages package on package.mod_id=revision.mod_id and package.package_id=revision.package_id
	where ` + publicImportRevisionSQL + `
)`

const latestRecipeTitlesCTE = `, imported as (
			select distinct on (snapshot.recipe_type_id) snapshot.recipe_type_id,snapshot.title_names
			from latest_revisions revision join recipe_type_import_snapshots snapshot on snapshot.revision_id=revision.id
			order by snapshot.recipe_type_id,coalesce(revision.activated_at,revision.created_at) desc,revision.created_at desc,revision.id desc,snapshot.id desc
		)`

const latestGlobalResourceSnapshotCTE = `
latest_resource_snapshots as (
	select distinct on (snapshot.resource_id) snapshot.*
	from latest_revisions source
	join resource_import_snapshots snapshot on snapshot.revision_id=source.id
	order by snapshot.resource_id,coalesce(source.activated_at,source.created_at) desc,source.created_at desc,snapshot.id desc
)`

// Public recipes prefer the human-editable canonical definition. Import
// snapshots remain a fallback observation only when a recipe has not yet been
// materialized into that canonical layer.
const publicRecipeSelectionCTE = latestGlobalExportScopeCTE + `,
latest_recipe_observations as (
	select distinct on (recipe.entity_id)
		recipe.entity_id,snapshot.id snapshot_id,snapshot.semantic_fingerprint,snapshot.source_recipe_id,snapshot.source_id_kind,
		snapshot.revision_id,mod.slug mod_site_id
	from latest_revisions revision
	join recipe_import_snapshots snapshot on snapshot.revision_id=revision.id
	join recipes recipe on recipe.entity_id=snapshot.recipe_id
	join mods mod on mod.id=revision.mod_id
	order by recipe.entity_id,coalesce(revision.activated_at,revision.created_at) desc,revision.created_at desc,snapshot.id desc
), public_recipes as (
	select recipe.entity_id,entity.public_id,type_entity.public_id recipe_type_public_id,
		coalesce(recipe.canonical_source_id,entity.public_id) recipe_id,
		case when recipe.canonical_source_id is null then recipe.identity_source else 'canonical' end source_id_kind,
		(recipe.canonical_source_id is not null) recipe_id_canonical,recipe.semantic_fingerprint,
		''::text snapshot_id,coalesce(revision.public_id,'') source_revision_id,coalesce(mod.slug,'') mod_site_id,
		entity.default_locale,true authoritative
	from recipes recipe
	join recipe_definitions definition on definition.recipe_id=recipe.entity_id
	join catalog_entities entity on entity.id=recipe.entity_id and entity.status='active'
	join catalog_entities type_entity on type_entity.id=recipe.recipe_type_id and type_entity.status='active'
	left join content_revisions revision on revision.id=definition.published_revision_id
	left join mods mod on mod.id=recipe.owner_mod_id and mod.review_status='approved'
	union all
	select recipe.entity_id,entity.public_id,type_entity.public_id,
		coalesce(recipe.canonical_source_id,observation.source_recipe_id),observation.source_id_kind,
		(recipe.canonical_source_id is not null),observation.semantic_fingerprint,
		observation.snapshot_id,observation.revision_id,observation.mod_site_id,
		entity.default_locale,false
	from latest_recipe_observations observation
	join recipes recipe on recipe.entity_id=observation.entity_id
	join catalog_entities entity on entity.id=recipe.entity_id and entity.status='active'
	join catalog_entities type_entity on type_entity.id=recipe.recipe_type_id and type_entity.status='active'
	where not exists(select 1 from recipe_definitions definition where definition.recipe_id=recipe.entity_id)
)`

// Both public render endpoints use the reviewed recipe text edited by the
// canonical recipe editor. $2 and $3 are the requested content languages.
const publicRecipeNoteSQL = `coalesce((select localization.content_markdown from content_localizations localization
	where localization.catalog_entity_id=public_recipe.entity_id and localization.review_status='approved'
	order by case localization.locale when $2 then 0 when $3 then 1 when public_recipe.default_locale then 2
	when 'en-US' then 3 else 4 end,localization.locale limit 1),'')`

// A reviewed manual title replaces only the matching import language. Older
// exports use Minecraft locale keys such as en_us alongside the site's en-US.
const publicRecipeTypeNameProjectionSQL = `cross join lateral (
	select coalesce(jsonb_object_agg(chosen.locale,chosen.name),'{}'::jsonb) as names
	from (
		select distinct on (lower(replace(locale,'_','-'))) locale,name
		from (
			select localization.locale,localization.name,true as authoritative from content_localizations localization
			where localization.catalog_entity_id=entity.id and localization.review_status='approved' and localization.name<>''
			union all
			select entry.key,entry.value#>>'{}',false from jsonb_each(case when jsonb_typeof(imported.title_names)='object'
				then imported.title_names else '{}'::jsonb end) entry where jsonb_typeof(entry.value)='string' and entry.value#>>'{}'<>''
		) candidates
		order by lower(replace(locale,'_','-')),authoritative desc,(position('-' in locale)>0) desc,locale collate "C"
	) chosen
) display`

func (s *Server) globalRecipeTypes(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Get("view") == "options" {
		s.recipeTypeOptions(w, r)
		return
	}
	query := strings.TrimSpace(r.URL.Query().Get("q"))
	canonicalID := strings.TrimSpace(r.URL.Query().Get("canonicalId"))
	if len(canonicalID) > 512 {
		writeError(w, http.StatusBadRequest, "invalid exact recipe type filter")
		return
	}
	primary, secondary := requestedContentLocales(r)
	limit := boundedLimit(r.URL.Query().Get("limit"), 24, 60)
	offset := boundedOffset(r.URL.Query().Get("offset"))
	key := fmt.Sprintf("recipe-types:v7:list:%s:%s:%s:%d:%d:exact:%s", query, primary, secondary, limit, offset, canonicalID)
	s.writeCachedCatalog(w, r, key, func(ctx context.Context) (any, error) {
		var total int
		if err := s.db.QueryRow(ctx, `with `+latestGlobalExportScopeCTE+latestRecipeTitlesCTE+`
			select count(*)::int from recipe_types recipe_type
			join catalog_entities entity on entity.id=recipe_type.entity_id
			left join imported on imported.recipe_type_id=recipe_type.entity_id
		`+publicRecipeTypeNameProjectionSQL+`
			where entity.status='active' and `+publicCatalogEntitySQL("entity", "recipe_type")+` and ($2='' or recipe_type.canonical_id=$2) and ($1='' or recipe_type.canonical_id ilike '%'||$1||'%'
			 or exists(select 1 from jsonb_each_text(display.names) term where term.value ilike '%'||$1||'%'))`,
			query, canonicalID).Scan(&total); err != nil {
			return nil, err
		}
		rows, err := s.db.Query(ctx, `with `+latestGlobalExportScopeCTE+latestRecipeTitlesCTE+`, type_page as materialized (
 select recipe_type.entity_id,entity.public_id,recipe_type.canonical_id,display.names
 from recipe_types recipe_type join catalog_entities entity on entity.id=recipe_type.entity_id
		left join imported on imported.recipe_type_id=recipe_type.entity_id
		`+publicRecipeTypeNameProjectionSQL+`
		where entity.status='active' and `+publicCatalogEntitySQL("entity", "recipe_type")+` and ($4='' or recipe_type.canonical_id=$4) and ($1='' or recipe_type.canonical_id ilike '%'||$1||'%'
		 or exists(select 1 from jsonb_each_text(display.names) term where term.value ilike '%'||$1||'%'))
		order by recipe_type.canonical_id limit $2 offset $3
 ), recipe_counts as (
 select recipe.recipe_type_id,count(*)::int n from type_page t join recipes recipe on recipe.recipe_type_id=t.entity_id
 join catalog_entities e on e.id=recipe.entity_id and e.status='active'
 where exists(select from recipe_definitions d where d.recipe_id=recipe.entity_id)
 or exists(select from recipe_import_snapshots s join latest_revisions r on r.id=s.revision_id where s.recipe_id=recipe.entity_id)
 group by 1
 ), template_counts as (
 select template.recipe_type_id,count(*)::int n from type_page t join recipe_layout_templates template on template.recipe_type_id=t.entity_id
 join catalog_entities template_entity on template_entity.id=template.entity_id
 where template_entity.status='active' and `+publicCatalogEntitySQL("template_entity", "recipe_template")+` group by 1)
 select t.entity_id,t.public_id,t.canonical_id,t.names,coalesce(r.n,0),coalesce(l.n,0)
 from type_page t left join recipe_counts r on r.recipe_type_id=t.entity_id
 left join template_counts l on l.recipe_type_id=t.entity_id order by t.canonical_id`, query, limit, offset, canonicalID)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		items := make([]map[string]any, 0, limit)
		typeIDs := make([]int64, 0, limit)
		for rows.Next() {
			var entityID int64
			var publicID, id string
			var names []byte
			var recipeCount, templateCount int
			if err = rows.Scan(&entityID, &publicID, &id, &names, &recipeCount, &templateCount); err != nil {
				return nil, err
			}
			typeIDs = append(typeIDs, entityID)
			items = append(items, map[string]any{"publicId": publicID, "canonicalId": id,
				"names": json.RawMessage(names), "recipeCount": recipeCount, "templateCount": templateCount,
				"catalysts": []map[string]any{}})
		}
		if err = rows.Err(); err != nil {
			return nil, err
		}
		rows.Close()
		catalysts, err := s.catalogRecipeTypesCatalysts(ctx, typeIDs, primary, secondary, true)
		if err != nil {
			return nil, err
		}
		for index, typeID := range typeIDs {
			items[index]["catalysts"] = catalysts[typeID]
		}
		return map[string]any{"items": items, "total": total, "limit": limit, "offset": offset}, nil
	})
}

// Filter both the observation ranking and authoritative branch before sorting.
var recipesForTypeCTE = strings.NewReplacer(
	"join recipes recipe on recipe.entity_id=snapshot.recipe_id", "join recipes recipe on recipe.entity_id=snapshot.recipe_id and recipe.recipe_type_id=$1",
	"join recipe_definitions definition on definition.recipe_id=recipe.entity_id", "join recipe_definitions definition on definition.recipe_id=recipe.entity_id and recipe.recipe_type_id=$1",
).Replace(publicRecipeSelectionCTE)

func (s *Server) globalRecipeTypeCatalog(w http.ResponseWriter, r *http.Request) {
	publicID := strings.ToLower(strings.TrimSpace(r.PathValue("publicId")))
	primary, secondary := requestedContentLocales(r)
	limit := boundedLimit(r.URL.Query().Get("limit"), 24, 80)
	offset := boundedOffset(r.URL.Query().Get("offset"))
	if !validCatalogPublicID(publicID) {
		writeError(w, http.StatusBadRequest, "publicId must be a 9-character mcmods.cn public ID")
		return
	}
	// The cached public projection is not authority for the current parent
	// state. Recheck before either a conditional cache response or its loader.
	entity, err := s.catalogEditorEntityByPublicID(r.Context(), publicID, "recipe_type")
	if errors.Is(err, errCatalogEditorNotFound) {
		writeError(w, http.StatusNotFound, "recipe type not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to read recipe type")
		return
	}
	if !s.requirePublicCatalogEntity(w, r, entity) {
		return
	}
	key := fmt.Sprintf("recipe-types:v10:detail:%s:%s:%s:%d:%d", publicID, primary, secondary, limit, offset)
	s.writeCachedCatalog(w, r, key, func(ctx context.Context) (any, error) {
		var entityID int64
		var canonicalID string
		var names []byte
		err := s.db.QueryRow(ctx, `with `+latestGlobalExportScopeCTE+latestRecipeTitlesCTE+`
			select recipe_type.entity_id,entity.public_id,recipe_type.canonical_id,
				display.names
			from recipe_types recipe_type
			join catalog_entities entity on entity.id=recipe_type.entity_id and entity.status='active'
			left join imported on imported.recipe_type_id=recipe_type.entity_id
		`+publicRecipeTypeNameProjectionSQL+`
			where entity.public_id=$1 and `+publicCatalogEntitySQL("entity", "recipe_type")+`
			limit 1`, publicID).Scan(&entityID, &publicID, &canonicalID, &names)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, errCatalogNotFound
		}
		if err != nil {
			return nil, err
		}
		decoratedCatalysts, err := s.catalogRecipeTypeCatalysts(ctx, entityID, primary, secondary, true)
		if err != nil {
			return nil, err
		}
		content, contentLocale, _, err := s.localizedEntityContent(ctx, entityID, primary, secondary)
		if err != nil {
			return nil, err
		}
		var total, templateCount int
		if err = s.db.QueryRow(ctx, `with `+recipesForTypeCTE+`
			select
				(select count(*)::int from public_recipes public_recipe
				 join recipes recipe on recipe.entity_id=public_recipe.entity_id where recipe.recipe_type_id=$1),
				(select count(*)::int from recipe_layout_templates template
				 join catalog_entities entity on entity.id=template.entity_id
				 where template.recipe_type_id=$1 and entity.status='active' and `+publicCatalogEntitySQL("entity", "recipe_template")+`)`, entityID).Scan(&total, &templateCount); err != nil {
			return nil, err
		}
		rows, err := s.db.Query(ctx, `with `+recipesForTypeCTE+`
		select public_recipe.entity_id,public_recipe.public_id,public_recipe.recipe_id,public_recipe.source_id_kind,
			public_recipe.recipe_id_canonical,public_recipe.semantic_fingerprint,public_recipe.snapshot_id,
			public_recipe.source_revision_id,public_recipe.mod_site_id,`+publicRecipeNoteSQL+`,public_recipe.authoritative
		from public_recipes public_recipe join recipes recipe on recipe.entity_id=public_recipe.entity_id
		where recipe.recipe_type_id=$1 order by public_recipe.entity_id limit $4 offset $5`, entityID, primary, secondary, limit, offset)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		recipes := make([]map[string]any, 0, limit)
		for rows.Next() {
			var recipeEntityID int64
			var recipePublicID, recipeID, sourceKind, fingerprint, snapshotID, sourceRevisionID, siteID, note string
			var canonical, authoritative bool
			if err = rows.Scan(&recipeEntityID, &recipePublicID, &recipeID, &sourceKind, &canonical, &fingerprint,
				&snapshotID, &sourceRevisionID, &siteID, &note, &authoritative); err != nil {
				return nil, err
			}
			recipeResult := map[string]any{"publicId": recipePublicID, "recipeTypePublicId": publicID,
				"recipeId": recipeID, "recipeIdSource": sourceKind,
				"recipeIdCanonical": canonical, "semanticFingerprint": fingerprint, "recipeSnapshotId": snapshotID,
				"revisionId": sourceRevisionID, "modSiteId": siteID, "note": note,
				"_recipeEntityId": recipeEntityID, "_authoritative": authoritative}
			recipes = append(recipes, recipeResult)
		}
		if err = s.hydratePublicRecipeRenderLayouts(ctx, recipes); err != nil {
			return nil, err
		}
		if err = s.decorateRecipeResources(ctx, recipes, primary, secondary); err != nil {
			return nil, err
		}
		stripPublicRecipeInternalFields(recipes)
		return map[string]any{"publicId": publicID, "canonicalId": canonicalID,
			"names": json.RawMessage(names), "contentMarkdown": content, "contentLocale": contentLocale,
			"catalysts": decoratedCatalysts, "templateCount": templateCount,
			"recipes": recipes, "total": total, "limit": limit, "offset": offset}, rows.Err()
	})
}

func (s *Server) globalRecipeRender(w http.ResponseWriter, r *http.Request) {
	publicID := strings.ToLower(strings.TrimSpace(r.PathValue("publicId")))
	if !validCatalogPublicID(publicID) {
		writeError(w, http.StatusBadRequest, "publicId must be a 9-character mcmods.cn public ID")
		return
	}
	primary, secondary := requestedContentLocales(r)
	var recipeEntityID int64
	var recipePublicID, recipeTypePublicID, recipeID, sourceKind, fingerprint, snapshotID, sourceRevisionID, siteID, note string
	var canonical, authoritative bool
	err := s.db.QueryRow(r.Context(), `with `+publicRecipeSelectionCTE+`
	select entity_id,public_id,recipe_type_public_id,recipe_id,source_id_kind,recipe_id_canonical,
		semantic_fingerprint,snapshot_id,source_revision_id,mod_site_id,`+publicRecipeNoteSQL+`,authoritative
	from public_recipes public_recipe where public_id=$1 limit 1`, publicID, primary, secondary).Scan(&recipeEntityID, &recipePublicID, &recipeTypePublicID, &recipeID, &sourceKind, &canonical,
		&fingerprint, &snapshotID, &sourceRevisionID, &siteID, &note, &authoritative)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "renderable recipe not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to read recipe")
		return
	}
	result := map[string]any{
		"publicId": recipePublicID, "recipeTypePublicId": recipeTypePublicID,
		"recipeId": recipeID, "recipeIdSource": sourceKind, "recipeIdCanonical": canonical,
		"semanticFingerprint": fingerprint, "recipeSnapshotId": snapshotID,
		"revisionId": sourceRevisionID, "modSiteId": siteID, "note": note,
		"_recipeEntityId": recipeEntityID, "_authoritative": authoritative,
	}
	recipes := []map[string]any{result}
	if err = s.hydratePublicRecipeRenderLayouts(r.Context(), recipes); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to build recipe layout")
		return
	}
	if err = s.decorateRecipeResources(r.Context(), recipes, primary, secondary); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to decorate recipe resources")
		return
	}
	stripPublicRecipeInternalFields(recipes)
	writeJSON(w, http.StatusOK, result)
}

type recipeCandidate struct {
	key  exportResourceKey
	item map[string]any
}

func recipeCandidates(recipes []map[string]any) ([]recipeCandidate, error) {
	var result []recipeCandidate
	for i, recipe := range recipes {
		if recipe["layout"] == nil {
			continue
		}
		layout, ok := recipe["layout"].(map[string]any)
		if !ok {
			return nil, fmt.Errorf("recipe %d: invalid layout", i)
		}
		if layout["slots"] == nil {
			continue
		}
		slots, ok := layout["slots"].([]any)
		if !ok {
			return nil, fmt.Errorf("recipe %d: invalid slots", i)
		}
		for j, raw := range slots {
			slot, ok := raw.(map[string]any)
			if !ok || slot == nil {
				return nil, fmt.Errorf("recipe %d: invalid slot %d", i, j)
			}
			if slot["alternatives"] == nil {
				continue
			}
			items, ok := slot["alternatives"].([]any)
			if !ok {
				return nil, fmt.Errorf("recipe %d slot %d: invalid alternatives", i, j)
			}
			for k, value := range items {
				item, ok := value.(map[string]any)
				if !ok || item == nil {
					return nil, fmt.Errorf("recipe %d slot %d: invalid alternative %d", i, j, k)
				}
				result = append(result, recipeCandidate{recipeRenderResourceKey(recipe, slot, item), item})
			}
		}
	}
	return result, nil
}

func presentRecipeResource(item map[string]any, id, kind string, source exportResourceSource, found bool) {
	clearImportedResourcePresentation(item)
	item["id"], item["kind"], item["namespace"], item["registry"] = id, kind, resourceNamespace(id), catalogResourceRegistry(kind, "")
	item["unresolved"] = !found
	if !found {
		return
	}
	item["resourcePublicId"], item["modSiteId"], item["versionPublicId"] = source.PublicID, source.ModSiteID, source.VersionPublicID
	item["publicId"], item["id"], item["kind"] = source.PublicID, source.ObjectID, source.KindCode
	item["registry"] = catalogResourceRegistry(source.KindCode, source.Registry)
	item["namespace"] = resourceNamespace(source.ObjectID)
	item["detailUrl"], item["iconPath"] = canonicalResourceDetailURL(source), source.IconPath
}
func (s *Server) decorateRecipeResources(ctx context.Context, recipes []map[string]any, locales ...string) error {
	candidates, err := recipeCandidates(recipes)
	if err != nil {
		return err
	}
	keys := make([]exportResourceKey, len(candidates))
	for i, c := range candidates {
		keys[i] = c.key
	}
	resolved, err := s.resolveExportResources(publicCatalogContext(ctx), keys)
	if err != nil {
		return err
	}
	for _, c := range candidates {
		source, ok := resolved[c.key]
		presentRecipeResource(c.item, c.key.ResourceID, c.key.Kind, source, ok)
		if !ok {
			continue
		}
		item := c.item
		item["sourceRevisionId"], item["sourceModSiteId"], item["sourceVersionPublicId"] = source.RevisionID, source.ModSiteID, source.VersionPublicID
		addRecipePresentation(item, source, locales...)
		item["previewPath"] = source.PreviewPath
	}
	return nil
}

func addRecipePresentation(item map[string]any, source exportResourceSource, locales ...string) {
	names := localizedExportResourceNames(source.Names, locales...)
	item["names"] = names
	for _, locale := range append(locales, "zh-CN", "en-US") {
		if name := names[normalizeContentLocale(locale)]; name != "" {
			item["name"], item["displayName"] = name, name
			break
		}
	}
	if source.IconPath != "" && source.RevisionID != "" {
		item["iconUrl"] = "/api/v1/export-revisions/" + url.PathEscape(source.RevisionID) + "/assets/content?path=" + url.QueryEscape(source.IconPath)
	} else if source.PublicID != "" && source.HasVersionIcon {
		item["iconUrl"] = catalogResourceAssetURL(source.PublicID, "icon", source.VersionPublicID)
	}
	if k := ingredientStorageKind(source.KindCode); k != "" {
		visual := "chemical"
		if k == "minecraft.fluid" {
			visual = "fluid"
		}
		item["visualType"] = visual
		item["ingredientKind"] = normalizeExportResourceKind(source.KindCode)
	}
}

func recipeRenderResourceKey(recipe, slot, alternative map[string]any) exportResourceKey {
	revisionID, _ := recipe["revisionId"].(string)
	kind := firstCatalogString(alternative, nil, "ingredient_kind", "ingredient_type")
	if kind == "" || kind == "custom" || kind == "unknown" {
		kind = firstCatalogString(alternative, slot, "ingredient_type", "type", "ingredient_kind")
	}
	if authoritative, _ := recipe["_authoritative"].(bool); authoritative {
		if canonicalKind, _ := alternative["kind"].(string); canonicalKind != "" {
			kind = canonicalKind
		}
	}
	return exportResourceKey{
		RevisionID: revisionID,
		ResourceID: recipeAlternativeItemID(alternative),
		Kind:       normalizeExportResourceKind(kind),
	}
}

func firstCatalogString(primary, fallback map[string]any, keys ...string) string {
	for _, key := range keys {
		if value, _ := primary[key].(string); value != "" {
			return value
		}
		if value, _ := fallback[key].(string); value != "" {
			return value
		}
	}
	return ""
}

func recipeAlternativeItemID(alternative map[string]any) string {
	itemID, _ := alternative["id"].(string)
	if itemID == "" {
		itemID, _ = alternative["item"].(string)
	}
	if itemID == "" {
		itemID, _ = alternative["resource_location"].(string)
	}
	return itemID
}

var errCatalogNotFound = errors.New("catalog entry not found")

func (s *Server) writeCachedCatalog(w http.ResponseWriter, r *http.Request, key string, loader func(context.Context) (any, error)) {
	var datasetVersion string
	if err := s.db.QueryRow(r.Context(), `select version::text from catalog_dataset_state where singleton`).Scan(&datasetVersion); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to read catalog version")
		return
	}
	cacheKey := "public-source:v1:" + key + ":dataset:" + datasetVersion
	data, err := s.cache.GetOrLoad(publicCatalogContext(r.Context()), cacheKey, func(ctx context.Context) ([]byte, error) {
		value, loadErr := loader(ctx)
		if loadErr != nil {
			return nil, loadErr
		}
		return json.Marshal(apiResponse{Data: value})
	})
	if errors.Is(err, errCatalogNotFound) {
		writeError(w, http.StatusNotFound, "catalog entry not found")
		return
	}
	if err != nil {
		slog.Error("global catalog query failed", "cache_key", key, "error", err)
		writeError(w, http.StatusInternalServerError, "failed to query catalog")
		return
	}
	w.Header().Set("Cache-Control", "public, max-age=30, stale-while-revalidate=90")
	writeJSONBytes(w, http.StatusOK, data)
}

func requestedContentLocales(r *http.Request) (string, string) {
	primary := normalizeExportContentLocale(r.URL.Query().Get("locale"))
	secondary := normalizeExportContentLocale(r.URL.Query().Get("secondaryLocale"))
	if secondary == primary {
		secondary = "en-US"
	}
	return primary, secondary
}

func (s *Server) localizedEntityContent(ctx context.Context, entityID int64, primary, secondary string) (string, string, *string, error) {
	locales := []string{primary, secondary, "en-US", "zh-CN"}
	var content, locale string
	var revisionID *string
	err := s.db.QueryRow(ctx, `select content_markdown,locale,
		(select revision.public_id from content_revisions revision where revision.id=knowledge_pages.published_revision_id)
		from knowledge_pages
		where entity_id=$1 and locale=any($2::text[]) order by array_position($2::text[],locale) limit 1`, entityID, locales).
		Scan(&content, &locale, &revisionID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", nil, nil
	}
	return content, locale, revisionID, err
}

func clearImportedResourcePresentation(item map[string]any) {
	for _, key := range []string{
		"resourcePublicId", "displayName", "name", "visualType", "ingredientKind", "entityId", "item", "resource_location", "canonicalId", "kindCode", "sourceRegistry", "sourceObjectId",
		"publicId", "detailUrl", "names", "iconPath", "iconUrl", "iconURL", "previewPath", "previewUrl",
		"revisionId", "modSiteId", "versionPublicId", "sourceRevisionId", "sourceModSiteId", "sourceVersionPublicId",
	} {
		delete(item, key)
	}
}

func importedCatalystIdentity(catalyst map[string]any, revisionID string) (exportResourceKey, string) {
	ingredientKind := exportString(catalyst["ingredient_kind"])
	ingredientType := firstCatalogString(catalyst, nil, "ingredient_type", "type")
	kindCode := "minecraft.item"
	if ingredientKind != "" || ingredientType != "" {
		kindCode = resourceKindForIngredient(ingredientKind, ingredientType)
	}
	return exportResourceKey{
		RevisionID: revisionID, ResourceID: recipeAlternativeItemID(catalyst), Kind: normalizeExportResourceKind(kindCode),
	}, kindCode
}

type catalogCatalystBatch struct {
	TypeID     int64
	Raw        []byte
	RevisionID string
}

func decodeCatalogCatalysts(raw []byte, revisionID string) ([]map[string]any, error) {
	var catalysts []map[string]any
	if len(raw) == 0 || string(raw) == "null" {
		return nil, fmt.Errorf("decode recipe catalysts for revision %s: expected array", revisionID)
	}
	if err := json.Unmarshal(raw, &catalysts); err != nil {
		return nil, fmt.Errorf("decode recipe catalysts for revision %s: %w", revisionID, err)
	}
	if catalysts == nil {
		return nil, fmt.Errorf("decode recipe catalysts for revision %s: expected array", revisionID)
	}
	for _, catalyst := range catalysts {
		if catalyst == nil {
			return nil, fmt.Errorf("decode recipe catalysts for revision %s: expected catalyst object", revisionID)
		}
	}
	return catalysts, nil
}

func (s *Server) decorateCatalystBatches(ctx context.Context, batches []catalogCatalystBatch) (map[int64][]map[string]any, error) {
	result := make(map[int64][]map[string]any, len(batches))
	keys := make([]exportResourceKey, 0)
	for _, batch := range batches {
		catalysts, err := decodeCatalogCatalysts(batch.Raw, batch.RevisionID)
		if err != nil {
			return nil, err
		}
		result[batch.TypeID] = catalysts
		for _, catalyst := range catalysts {
			key, _ := importedCatalystIdentity(catalyst, batch.RevisionID)
			keys = append(keys, key)
		}
	}
	resolved, err := s.resolveExportResources(publicCatalogContext(ctx), keys)
	if err != nil {
		return nil, err
	}
	for _, batch := range batches {
		for _, catalyst := range result[batch.TypeID] {
			key, kindCode := importedCatalystIdentity(catalyst, batch.RevisionID)
			source, exists := resolved[key]
			presentRecipeResource(catalyst, key.ResourceID, kindCode, source, exists)
			if !exists {
				continue
			}
			catalyst["names"] = source.Names
			catalyst["revisionId"] = source.RevisionID
			catalyst["modSiteId"] = source.ModSiteID
			catalyst["versionPublicId"] = source.VersionPublicID

		}
	}
	return result, nil
}

func resourceNamespace(id string) string {
	if namespace, _, found := strings.Cut(id, ":"); found {
		return namespace
	}
	return ""
}
