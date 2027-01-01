package httpapi

import (
	"context"
	"fmt"
	"strings"

	"mcmods-cn-backend/internal/security"
)

// Resource references can span many projects. Build a bounded SQL visibility
// scope from the already-resolved request permissions, preserving their
// priority and explicit-deny semantics without a query per referenced mod.
func resourceReferencePreviewScope(ctx context.Context) (bool, []string, []string) {
	claims, _ := ctx.Value(claimsContextKey).(security.Claims)
	allowed, denied := []string{}, []string{}
	if claims.Subject <= 0 {
		return false, allowed, denied
	}
	review := claimsAllow(claims, "content.review") || claimsAllow(claims, "project.review")
	all := review || claimsAllow(claims, "project.edit") || claimsAllow(claims, "project.edit.")
	seen := make(map[string]bool)
	for _, rule := range claims.PermissionRules {
		code, ok := strings.CutPrefix(rule.Code, "project.edit.")
		if !ok || code == "" || strings.ContainsAny(code, ".*") || seen[code] {
			continue
		}
		seen[code] = true
		if review || canEditMod(claims, modIdentityRecord{UniqueID: code}) {
			allowed = append(allowed, code)
		} else {
			denied = append(denied, code)
		}
	}
	return all, allowed, denied
}

type exportResourceKey struct {
	RevisionID string
	ResourceID string
	Kind       string
}

type exportResourceSource struct {
	PublicID        string
	RevisionID      string
	ModSiteID       string
	VersionPublicID string
	KindCode        string
	Registry        string
	ObjectID        string
	IconPath        string
	PreviewPath     string
	HasVersionIcon  bool
	Names           map[string]string
}

// resolveExportResources resolves exported resources in one query. It prefers
// the requesting revision, then compatible active revisions across all mods.
// Registry entries and JEI ingredient media share this lookup so every feature
// can reference resources owned by another mod.
func (s *Server) resolveExportResources(ctx context.Context, keys []exportResourceKey) (map[exportResourceKey]exportResourceSource, error) {
	return s.resolveExportResourceNames(ctx, keys, nil)
}
func (s *Server) resolveExportResourceNames(ctx context.Context, keys []exportResourceKey, locales []string) (map[exportResourceKey]exportResourceSource, error) {
	unique := make([]exportResourceKey, 0, len(keys))
	seen := make(map[exportResourceKey]struct{}, len(keys))
	for _, key := range keys {
		key.RevisionID = strings.TrimSpace(key.RevisionID)
		key.ResourceID = strings.TrimSpace(key.ResourceID)
		key.Kind = normalizeExportResourceKind(key.Kind)
		// Manually-created resources have no import revision. Keep those keys
		// so the second-stage canonical-ID resolver can still turn them into
		// links after the referenced resource is collected by the site.
		if key.ResourceID == "" {
			continue
		}
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		unique = append(unique, key)
	}
	resolved := make(map[exportResourceKey]exportResourceSource, len(unique))
	if len(unique) == 0 {
		return resolved, nil
	}

	revisionIDs := make([]string, len(unique))
	resourceIDs := make([]string, len(unique))
	kinds := make([]string, len(unique))
	for index, key := range unique {
		revisionIDs[index] = key.RevisionID
		resourceIDs[index] = key.ResourceID
		kinds[index] = key.Kind
	}
	previewAll, previewAllowed, previewDenied := resourceReferencePreviewScope(ctx)

	rows, err := s.db.Query(ctx, `with requested as (
		select distinct request.preferred_revision_id,request.resource_id,request.resource_kind,
			preferred.minecraft_version,preferred.loader,preferred.mod_id preferred_mod_id
		from unnest($1::text[],$2::text[],$3::text[]) request(preferred_revision_id,resource_id,resource_kind)
		join catalog_import_revisions preferred on preferred.id::text=request.preferred_revision_id
	)
	select requested.preferred_revision_id,requested.resource_id,requested.resource_kind,
		coalesce(source.public_id,''),coalesce(source.revision_id,''),
		coalesce(source.site_id,''),coalesce(source.version_public_id,''),coalesce(source.kind_code,''),coalesce(source.registry,''),
		coalesce(source.object_id,''),coalesce(source.icon_path,''),coalesce(source.preview_path,''),case when $7::text[] is null then coalesce(source.names,'{}'::jsonb)
 else coalesce((select jsonb_object_agg(k,source.names->k) from unnest($7::text[]) k where source.names ? k),'{}'::jsonb) end
	from requested left join lateral (
		select candidate.entity_id,candidate.public_id,candidate.revision_id,candidate.site_id,candidate.version_public_id,candidate.kind_code,candidate.registry,candidate.object_id,
			candidate.icon_path,candidate.preview_path,candidate.names
		from (
			select resource.entity_id,entity.public_id,snapshot.revision_id,mod.slug site_id,version.public_id version_public_id,
				resource.kind_code,snapshot.registry,resource.canonical_id object_id,
				`+snapshotRasterColumns+`,snapshot.names,kind.family resource_kind,
				revision.minecraft_version,revision.loader,(`+publicImportRevisionSQL+`) public_source,
				coalesce(revision.activated_at,revision.created_at) source_time,resource.namespace
			from game_resources resource
			join resource_kinds kind on kind.code=resource.kind_code
			join catalog_entities entity on entity.id=resource.entity_id and entity.status='active' and entity.archived_at is null
			join resource_import_snapshots snapshot on snapshot.resource_id=resource.entity_id
			join catalog_import_revisions revision on revision.id=snapshot.revision_id
			join mods mod on mod.id=revision.mod_id and (mod.review_status='approved'
				or (mod.id=requested.preferred_mod_id and (
					($4 and not(mod.project_code=any($6::text[]))) or mod.project_code=any($5::text[]))))
			left join mod_content_versions version on version.id=revision.target_version_id
			where resource.canonical_id=requested.resource_id
		) candidate
		where (requested.resource_kind='' or candidate.resource_kind=requested.resource_kind
            or (requested.resource_kind='chemical' and candidate.kind_code in ('mekanism.gas','mekanism.infusion','mekanism.pigment','mekanism.slurry','mekanism.chemical'))
            or (requested.resource_kind in ('gas','infusion','pigment','slurry')
                and candidate.kind_code in ('mekanism.'||requested.resource_kind,'mekanism.chemical')))
			and (candidate.revision_id=requested.preferred_revision_id
				or candidate.public_source)
		order by (candidate.revision_id=requested.preferred_revision_id) desc,
            (candidate.kind_code='mekanism.'||requested.resource_kind) desc,
 (requested.resource_kind='chemical' and candidate.kind_code='mekanism.gas') desc,
			(candidate.resource_kind=requested.resource_kind) desc,
			(candidate.minecraft_version=requested.minecraft_version) desc,
			(candidate.loader=requested.loader) desc,
			(candidate.namespace=split_part(requested.resource_id,':',1)) desc,
			case when requested.resource_kind='' or candidate.resource_kind=requested.resource_kind then 0 else 1 end,
			candidate.source_time desc,candidate.entity_id limit 1
	) source on true`, revisionIDs, resourceIDs, kinds, previewAll, previewAllowed, previewDenied, locales)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var key exportResourceKey
		var source exportResourceSource
		var names []byte
		if err = rows.Scan(&key.RevisionID, &key.ResourceID, &key.Kind, &source.PublicID,
			&source.RevisionID, &source.ModSiteID, &source.VersionPublicID, &source.KindCode, &source.Registry, &source.ObjectID,
			&source.IconPath, &source.PreviewPath, &names); err != nil {
			return nil, err
		}
		if err = decodeModExportJSON(names, &source.Names, "resolved resource names "+key.ResourceID); err != nil || source.Names == nil {
			if err == nil {
				err = fmt.Errorf("resolved resource names %s must be a JSON object", key.ResourceID)
			}
			return nil, err
		}
		if source.RevisionID != "" {
			resolved[key] = source
		}
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	missing := make([]exportResourceKey, 0)
	for _, key := range unique {
		if _, exists := resolved[key]; !exists {
			missing = append(missing, key)
		}
	}
	manual, err := s.resolveManualModContentResources(ctx, missing, locales...)
	if err != nil {
		return nil, err
	}
	for key, source := range manual {
		resolved[key] = source
	}
	return resolved, nil
}

func (s *Server) resolveManualModContentResources(ctx context.Context, keys []exportResourceKey, locales ...string) (map[exportResourceKey]exportResourceSource, error) {
	result := make(map[exportResourceKey]exportResourceSource)
	if len(keys) == 0 {
		return result, nil
	}
	revisions := make([]string, len(keys))
	resourceIDs := make([]string, len(keys))
	kinds := make([]string, len(keys))
	for index, key := range keys {
		revisions[index], resourceIDs[index], kinds[index] = key.RevisionID, key.ResourceID, key.Kind
	}
	previewAll, previewAllowed, previewDenied := resourceReferencePreviewScope(ctx)
	rows, err := s.db.Query(ctx, `with requested as (
		select request.preferred_revision_id,request.resource_id,request.resource_kind,coalesce(preferred.mod_id,manual.mod_id) preferred_mod_id,
 coalesce(preferred.target_version_id,manual.id) target_id,manual.minecraft_versions,manual.loaders,preferred.minecraft_version,preferred.loader
		from unnest($1::text[],$2::text[],$3::text[]) request(preferred_revision_id,resource_id,resource_kind)
		left join catalog_import_revisions preferred on preferred.id::text=request.preferred_revision_id
 left join mod_content_versions manual on manual.public_id=substr(request.preferred_revision_id,9) and starts_with(request.preferred_revision_id,'version:')
	)
	select requested.preferred_revision_id,requested.resource_id,requested.resource_kind,
		coalesce(source.public_id,''),coalesce(source.site_id,''),coalesce(source.version_public_id,''),
		coalesce(source.kind_code,''),coalesce(source.object_id,''),coalesce(source.has_icon,false),case when $7::text[] is null then coalesce(source.names,'{}'::jsonb)
 else coalesce((select jsonb_object_agg(k,source.names->k) from unnest($7::text[]) k where source.names ? k),'{}'::jsonb) end
	from requested left join lateral (
		select entity.public_id,mod.slug site_id,version.public_id version_public_id,
			resource.kind_code,resource.canonical_id object_id,
            exists(select from oss_files file where file.id=detail.icon_file_id and `+trustedRasterFileSQL+`) has_icon,
			coalesce((select jsonb_object_agg(localization.locale,localization.name)
			 from mod_resource_version_detail_localizations localization
			 where localization.resource_id=resource.entity_id and localization.version_id=version.id),'{}'::jsonb) names
		from game_resources resource
		join catalog_entities entity on entity.id=resource.entity_id and entity.status='active' and entity.archived_at is null
        join resource_kinds kind on kind.code=resource.kind_code
		join mod_resource_bindings binding on binding.resource_id=resource.entity_id
		join mods mod on mod.id=binding.mod_id and (mod.review_status='approved'
			or (mod.id=requested.preferred_mod_id and (
				($4 and not(mod.project_code=any($6::text[]))) or mod.project_code=any($5::text[]))))
		join mod_resource_version_details detail on detail.resource_id=resource.entity_id and detail.status='active'
		join mod_content_versions version on version.id=detail.version_id and version.status='active' and version.mod_id=binding.mod_id
		where lower(resource.canonical_id)=lower(requested.resource_id)
			and (requested.resource_kind='' or lower(kind.family)=lower(requested.resource_kind)
                or (requested.resource_kind='chemical' and resource.kind_code in ('mekanism.gas','mekanism.infusion','mekanism.pigment','mekanism.slurry','mekanism.chemical'))
                or (requested.resource_kind in ('gas','infusion','pigment','slurry')
                    and resource.kind_code in ('mekanism.'||requested.resource_kind,'mekanism.chemical')))
		and (requested.target_id is null or version.id=requested.target_id or (mod.id<>requested.preferred_mod_id
 and version.minecraft_versions && coalesce(requested.minecraft_versions,array[requested.minecraft_version])
 and exists(select from unnest(version.loaders) l, unnest(coalesce(requested.loaders,array[requested.loader])) t where lower(l)=lower(t))))
 order by (version.id=requested.target_id) desc,(resource.kind_code='mekanism.'||requested.resource_kind) desc,
            (requested.resource_kind='chemical' and resource.kind_code='mekanism.gas') desc,
 (lower(resource.kind_code)=lower('minecraft.'||requested.resource_kind)) desc,
			version.updated_at desc,resource.entity_id limit 1
	) source on true`, revisions, resourceIDs, kinds, previewAll, previewAllowed, previewDenied, locales)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var key exportResourceKey
		var source exportResourceSource
		var names []byte
		if err = rows.Scan(&key.RevisionID, &key.ResourceID, &key.Kind, &source.PublicID, &source.ModSiteID,
			&source.VersionPublicID, &source.KindCode, &source.ObjectID, &source.HasVersionIcon, &names); err != nil {
			return nil, err
		}
		if err = decodeModExportJSON(names, &source.Names, "manual resource names "+key.ResourceID); err != nil || source.Names == nil {
			if err == nil {
				err = fmt.Errorf("manual resource names %s must be a JSON object", key.ResourceID)
			}
			return nil, err
		}
		if source.PublicID != "" {
			result[key] = source
		}
	}
	return result, rows.Err()
}

func normalizeExportResourceKind(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	if separator := strings.LastIndex(value, ":"); separator >= 0 {
		value = value[separator+1:]
	}
	// Resource-kind codes use a dotted namespace (minecraft.loot_table),
	// while exporter registries and reference declarations use the family
	// name (loot_table). Normalize both representations before comparing.
	if namespace, family, found := strings.Cut(value, "."); found && family != "" {
		switch namespace {
		case "minecraft", "mod", "mekanism":
			value = family
		}
	}
	switch {
	case strings.Contains(value, "fluid"):
		return "fluid"
	case strings.Contains(value, "gas"):
		return "gas"
	case strings.Contains(value, "infuse"), strings.Contains(value, "infusion"):
		return "infusion"
	case strings.Contains(value, "pigment"):
		return "pigment"
	case strings.Contains(value, "slurry"):
		return "slurry"
	case value == "chemical", value == "chemicals", value == "chemical_stack", value == "mekanism_chemical", strings.HasSuffix(value, "chemicalstack"):
		return "chemical"
	case strings.Contains(value, "block"):
		return "block"
	case strings.Contains(value, "entity"):
		return "entity"
	case strings.Contains(value, "effect"):
		return "effect"
	case strings.Contains(value, "item"):
		return "item"
	default:
		return value
	}
}

func localizedExportResourceNames(names map[string]string, locales ...string) map[string]string {
	result := make(map[string]string, len(locales)+2)
	for _, locale := range append(locales, "zh-CN", "en-US") {
		locale = normalizeContentLocale(locale)
		if locale == "" {
			continue
		}
		value := names[locale]
		if value == "" {
			value = names[strings.ToLower(locale)]
		}
		if value == "" {
			value = names[strings.ToLower(strings.ReplaceAll(locale, "-", "_"))]
		}
		if value != "" {
			result[locale] = value
		}
	}
	return result
}

func (s *Server) decorateLootTableResources(ctx context.Context, revisionID string, items []map[string]any, locales ...string) error {
	revisionIDs := make([]string, len(items))
	for index := range revisionIDs {
		revisionIDs[index] = revisionID
	}
	return s.decorateLootTableResourcesByRevision(ctx, revisionIDs, items, locales...)
}

func (s *Server) decorateLootTableResourcesByRevision(ctx context.Context, revisionIDs []string, items []map[string]any, locales ...string) error {
	keys := make([]exportResourceKey, 0, len(items)*8)
	itemIDsByIndex := make([][]string, len(items))
	for index, item := range items {
		data, _ := item["data"].(map[string]any)
		itemIDs := lootTableItemIDs(data)
		itemIDsByIndex[index] = itemIDs
		revisionID := ""
		if index < len(revisionIDs) {
			revisionID = revisionIDs[index]
		}
		for _, itemID := range itemIDs {
			keys = append(keys, exportResourceKey{RevisionID: revisionID, ResourceID: itemID, Kind: "item"})
		}
	}
	resolved, err := s.resolveExportResources(ctx, keys)
	if err != nil {
		return err
	}
	for index, item := range items {
		data, _ := item["data"].(map[string]any)
		if data == nil {
			data = make(map[string]any)
			item["data"] = data
		}
		revisionID := ""
		if index < len(revisionIDs) {
			revisionID = revisionIDs[index]
		}
		sources := exportResourceSourceMap(data)
		previews := make([]any, 0, min(len(itemIDsByIndex[index]), 12))
		for _, itemID := range itemIDsByIndex[index] {
			source, exists := resolved[exportResourceKey{RevisionID: revisionID, ResourceID: itemID, Kind: "item"}]
			if !exists {
				continue
			}
			value := exportResourceSourceValue(itemID, source, locales...)
			putExportSource(data, sources, "item", itemID, value)
			if len(previews) < 12 && source.IconPath != "" {
				previews = append(previews, value)
			}
		}
		data["resourceSources"] = sources
		data["previewResources"] = previews
	}
	return nil
}

func (s *Server) decorateLootTableReferences(ctx context.Context, revisionID string, items []map[string]any, locales ...string) error {
	return s.decorateReferencedResources(ctx, revisionID, "loot_table", items, lootTableReferenceIDs, locales...)
}

func (s *Server) decorateCompatibleEnchantmentResources(ctx context.Context, revisionID string, items []map[string]any, locales ...string) error {
	return s.decorateReferencedResources(ctx, revisionID, "enchantment", items, compatibleEnchantmentIDs, locales...)
}

func (s *Server) decorateCanonicalDefinitionReferences(ctx context.Context, revisionID string, items []map[string]any, locales ...string) error {
	sources := make([]string, len(items))
	for i := range sources {
		sources[i] = revisionID
	}
	return s.decorateCanonicalDefinitionsByRevision(ctx, sources, items, locales...)
}
func (s *Server) decorateCanonicalDefinitionsByRevision(ctx context.Context, sourcesByItem []string, items []map[string]any, locales ...string) error {
	type reference struct {
		ID   string
		Kind string
	}
	referencesByIndex := make([][]reference, len(items))
	keys := make([]exportResourceKey, 0, len(items)*12)
	fields := map[string][]string{
		"enchantment":        {"compatibleEnchantments", "exclusiveWith"},
		"loot_table":         {"lootTable", "defaultLootTable", "referencedLootTables"},
		"item":               {"repairItems", "spawnEggs", "breedingMaterials", "possibleItemIds", "supportedItems", "bucketItemId", "iconItemId"},
		"biome":              {"biomeIds", "resolvedBiomeIds"},
		"dimension":          {"dimensionIds"},
		"entity":             {"spawnedEntityIds"},
		"natural_generation": {"featureIds", "carverIds"},
		"advancement":        {"parentId", "childrenIds"},
	}
	for index, item := range items {
		data, _ := item["data"].(map[string]any)
		seen := make(map[string]struct{})
		for kind, fieldNames := range fields {
			for _, fieldName := range fieldNames {
				for _, identifier := range canonicalReferenceValues(data[fieldName]) {
					key := kind + "\x00" + identifier
					if _, exists := seen[key]; exists {
						continue
					}
					seen[key] = struct{}{}
					referencesByIndex[index] = append(referencesByIndex[index], reference{ID: identifier, Kind: kind})
					keys = append(keys, exportResourceKey{RevisionID: sourcesByItem[index], ResourceID: identifier, Kind: kind})
				}
			}
		}
	}
	resolved, err := s.resolveExportResources(ctx, keys)
	if err != nil {
		return err
	}
	for index, item := range items {
		data, _ := item["data"].(map[string]any)
		if data == nil {
			data = make(map[string]any)
			item["data"] = data
		}
		sources := exportResourceSourceMap(data)
		for _, itemReference := range referencesByIndex[index] {
			key := exportResourceKey{RevisionID: sourcesByItem[index], ResourceID: itemReference.ID, Kind: normalizeExportResourceKind(itemReference.Kind)}
			if source, exists := resolved[key]; exists && normalizeExportResourceKind(source.KindCode) == key.Kind {
				putExportSource(data, sources, key.Kind, itemReference.ID, exportResourceSourceValue(itemReference.ID, source, locales...))
			}
		}
	}
	return nil
}

func canonicalReferenceValues(value any) []string {
	switch typed := value.(type) {
	case string:
		return uniqueTrimmed([]string{typed}, 1)
	case []any:
		result := make([]string, 0, len(typed))
		for _, item := range typed {
			if identifier, ok := item.(string); ok {
				result = append(result, identifier)
			}
		}
		return uniqueTrimmed(result, 4096)
	default:
		return nil
	}
}

func (s *Server) decorateReferencedResources(
	ctx context.Context,
	revisionID string,
	kind string,
	items []map[string]any,
	resourceIDs func(map[string]any) []string,
	locales ...string,
) error {
	kind = normalizeExportResourceKind(kind)
	keys := make([]exportResourceKey, 0, len(items)*4)
	resourceIDsByIndex := make([][]string, len(items))
	for index, item := range items {
		data, _ := item["data"].(map[string]any)
		ids := resourceIDs(data)
		resourceIDsByIndex[index] = ids
		for _, resourceID := range ids {
			keys = append(keys, exportResourceKey{RevisionID: revisionID, ResourceID: resourceID, Kind: kind})
		}
	}
	resolved, err := s.resolveExportResources(ctx, keys)
	if err != nil {
		return err
	}
	for index, item := range items {
		data, _ := item["data"].(map[string]any)
		if data == nil {
			data = make(map[string]any)
			item["data"] = data
		}
		sources := exportResourceSourceMap(data)
		for _, resourceID := range resourceIDsByIndex[index] {
			source, exists := resolved[exportResourceKey{RevisionID: revisionID, ResourceID: resourceID, Kind: kind}]
			if !exists {
				continue
			}
			putExportSource(data, sources, kind, resourceID, exportResourceSourceValue(resourceID, source, locales...))
		}
		data["resourceSources"] = sources
	}
	return nil
}

// This in-process type distinguishes authorized response decorations from
// identically named fields in untrusted imported JSON. Multiple decorators
// may extend the same response, but imported presentation is never authority.
type resolvedExportResourceSources map[string]any

func exportResourceSourceMap(data map[string]any) resolvedExportResourceSources {
	if sources, ok := data["resourceSources"].(resolvedExportResourceSources); ok {
		return sources
	}
	sources := make(resolvedExportResourceSources)
	data["resourceSources"] = sources
	return sources
}

func exportResourceSourceValue(id string, source exportResourceSource, locales ...string) map[string]any {
	return map[string]any{
		"id": id, "publicId": source.PublicID,
		"sourceRevisionId": source.RevisionID, "sourceModSiteId": source.ModSiteID,
		"sourceVersionPublicId": source.VersionPublicID,
		"detailUrl":             canonicalResourceDetailURL(source),
		"kindCode":              source.KindCode,
		"sourceRegistry":        source.Registry, "sourceObjectId": source.ObjectID,
		"names":    localizedExportResourceNames(source.Names, locales...),
		"iconPath": source.IconPath, "previewPath": source.PreviewPath,
	}
}

func canonicalResourceDetailURL(source exportResourceSource) string {
	if source.ModSiteID == "" || source.PublicID == "" || source.VersionPublicID == "" {
		return ""
	}
	return "/mods/" + source.ModSiteID + "/resources/" + source.PublicID + "?version=" + source.VersionPublicID
}

func lootTableItemIDs(data map[string]any) []string {
	result := make([]string, 0, 16)
	seen := make(map[string]struct{})
	add := func(value string) {
		value = strings.TrimSpace(value)
		if value == "" {
			return
		}
		if _, exists := seen[value]; exists {
			return
		}
		seen[value] = struct{}{}
		result = append(result, value)
	}
	for _, key := range []string{"possible_item_ids", "possibleItemIds"} {
		if values, ok := data[key].([]any); ok {
			for _, value := range values {
				if itemID, ok := value.(string); ok {
					add(itemID)
				}
			}
		}
	}
	walkLootTableDefinition(data, func(entry map[string]any) {
		entryType, _ := entry["type"].(string)
		if entryType == "minecraft:item" || entryType == "item" {
			if itemID, ok := entry["name"].(string); ok {
				add(itemID)
			} else if itemID, ok := entry["value"].(string); ok {
				add(itemID)
			}
		}
	})
	return result
}

func walkLootTableDefinition(data map[string]any, visit func(map[string]any)) {
	var walk func(any)
	walk = func(value any) {
		switch typed := value.(type) {
		case map[string]any:
			visit(typed)
			for _, nested := range typed {
				walk(nested)
			}
		case []any:
			for _, nested := range typed {
				walk(nested)
			}
		}
	}
	// `definition` is the legacy exporter envelope; canonical website documents
	// store the same pools at the top level.
	walk(data["definition"])
	walk(data["pools"])
}

func lootTableIconPreviews(data map[string]any) []map[string]string {
	sources, ok := data["resourceSources"].(resolvedExportResourceSources)
	if !ok {
		// Accept the plain map for callers working on a decoded, already
		// decorated response; authorization is performed by the decorators.
		plain, _ := data["resourceSources"].(map[string]any)
		sources = resolvedExportResourceSources(plain)
	}
	previews := make([]map[string]string, 0, len(sources))
	for _, itemID := range lootTableItemIDs(data) {
		source, _ := sources[itemID].(map[string]any)
		revisionID, _ := source["sourceRevisionId"].(string)
		iconPath, _ := source["iconPath"].(string)
		if revisionID == "" || iconPath == "" {
			continue
		}
		previews = append(previews, map[string]string{
			"sourceRevisionId": revisionID,
			"iconPath":         iconPath,
		})
	}
	return previews
}

func compatibleEnchantmentIDs(data map[string]any) []string {
	enchanting, _ := data["enchanting"].(map[string]any)
	values, _ := enchanting["compatible_enchantments"].([]any)
	if len(values) == 0 {
		values, _ = data["compatible_enchantments"].([]any)
	}
	result := make([]string, 0, len(values))
	seen := make(map[string]struct{}, len(values))
	for _, value := range values {
		enchantmentID, _ := value.(string)
		enchantmentID = strings.TrimSpace(enchantmentID)
		if enchantmentID == "" {
			continue
		}
		if _, exists := seen[enchantmentID]; exists {
			continue
		}
		seen[enchantmentID] = struct{}{}
		result = append(result, enchantmentID)
	}
	return result
}

func lootTableReferenceIDs(data map[string]any) []string {
	result := make([]string, 0, 4)
	seen := make(map[string]struct{})
	add := func(value string) {
		value = strings.TrimSpace(strings.TrimPrefix(value, "#"))
		if value == "" {
			return
		}
		if _, exists := seen[value]; exists {
			return
		}
		seen[value] = struct{}{}
		result = append(result, value)
	}
	for _, key := range []string{"loot_table", "default_loot_table"} {
		if value, ok := data[key].(string); ok {
			add(value)
		}
	}
	for _, key := range []string{"referenced_loot_tables", "referencedLootTables"} {
		if values, ok := data[key].([]any); ok {
			for _, value := range values {
				if referenceID, ok := value.(string); ok {
					add(referenceID)
				}
			}
		}
	}
	walkLootTableDefinition(data, func(entry map[string]any) {
		entryType, _ := entry["type"].(string)
		entryKind, _ := entry["entry_kind"].(string)
		if strings.Contains(entryType, "loot_table") || strings.Contains(entryKind, "loot_table") {
			for _, key := range []string{"name", "value", "loot_table", "loot_table_id"} {
				if referenceID, ok := entry[key].(string); ok {
					add(referenceID)
				}
			}
		}
	})
	return result
}

// A flat lookup is safe only while a canonical ID has a single kind.
type exportSourcesByKind map[string]resolvedExportResourceSources

func putExportSource(data map[string]any, flat resolvedExportResourceSources, kind, id string, value map[string]any) {
	byKind, _ := data["resourceSourcesByKind"].(exportSourcesByKind)
	if byKind == nil {
		byKind = exportSourcesByKind{}
		data["resourceSourcesByKind"] = byKind
	}
	if byKind[kind] == nil {
		byKind[kind] = resolvedExportResourceSources{}
	}
	byKind[kind][id] = value
	for other, items := range byKind {
		if other != kind && items[id] != nil {
			delete(flat, id)
			return
		}
	}
	flat[id] = value
}
