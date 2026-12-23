package httpapi

import (
	"context"
	"errors"
	"net/http"
	"strings"
)

const maxCatalogPresentationBatchItems = 1000

type catalogPresentationBatchReference struct {
	InputIndex int    `json:"-"`
	PublicID   string `json:"publicId"`
	ID         string `json:"id"`
	Kind       string `json:"kind"`
	Registry   string `json:"registry"`
}

type catalogPresentationBatchRequest struct {
	Locale string                              `json:"locale"`
	Items  []catalogPresentationBatchReference `json:"items"`
}

type catalogPresentationSource struct {
	PublicID string `json:"publicId,omitempty"`
	SiteID   string `json:"siteId,omitempty"`
	Name     string `json:"name,omitempty"`
	Type     string `json:"type,omitempty"`
}

type catalogPresentationBatchItem struct {
	ambiguous      bool
	InputIndex     int                       `json:"inputIndex"`
	PublicID       string                    `json:"publicId"`
	ID             string                    `json:"id"`
	Registry       string                    `json:"registry"`
	Namespace      string                    `json:"namespace,omitempty"`
	Kind           string                    `json:"kind"`
	Names          map[string]string         `json:"names"`
	ResolvedName   string                    `json:"resolvedName,omitempty"`
	ResolvedLocale string                    `json:"resolvedLocale,omitempty"`
	IconURL        string                    `json:"iconUrl,omitempty"`
	Source         catalogPresentationSource `json:"source,omitempty"`
}

var catalogPresentationProjectKinds = stringSet(
	"mod", "modpack", "minecraft_server", "plugin", "map", "resource_pack", "shader_pack", "datapack", "addon",
)

func normalizeCatalogPresentationBatchRequest(request catalogPresentationBatchRequest) (string, string, []catalogPresentationBatchReference, error) {
	if len(request.Items) == 0 || len(request.Items) > maxCatalogPresentationBatchItems {
		return "", "", nil, errors.New("resource presentation batch size must be between 1 and 1000")
	}
	primary := strings.TrimSpace(request.Locale)
	if primary == "" {
		primary = "zh-CN"
	}
	var err error
	primary, err = normalizeCatalogLocale(primary)
	if err != nil {
		return "", "", nil, errors.New("invalid resource presentation locale")
	}
	secondary := "en-US"
	if primary == "zh-CN" {
		secondary = "zh-TW"
	} else if primary == "zh-TW" {
		secondary = "zh-CN"
	}
	items := make([]catalogPresentationBatchReference, 0, len(request.Items))
	for index, item := range request.Items {
		item.InputIndex = index
		item.PublicID = strings.ToLower(strings.TrimSpace(item.PublicID))
		item.ID = strings.ToLower(strings.TrimSpace(item.ID))
		item.Kind = strings.ToLower(strings.TrimSpace(item.Kind))
		item.Registry = strings.ToLower(strings.TrimSpace(item.Registry))
		if (item.PublicID == "" && item.ID == "") || len(item.PublicID) > 180 || len(item.ID) > 255 ||
			len(item.Kind) > 64 || len(item.Registry) > 128 {
			return "", "", nil, errors.New("invalid resource presentation reference")
		}
		if item.Registry != "" && (item.Kind == "" || item.Kind == "resource") {
			for kind, family := range catalogRegistryFamilies {
				if family == item.Registry {
					item.Kind = kind
					break
				}
			}
		}
		items = append(items, item)
	}
	return primary, secondary, items, nil
}

func (s *Server) catalogResourcePresentations(w http.ResponseWriter, r *http.Request) {
	var request catalogPresentationBatchRequest
	if decodeJSON(r, &request) != nil {
		writeError(w, http.StatusBadRequest, "invalid resource presentation batch")
		return
	}
	primary, secondary, references, err := normalizeCatalogPresentationBatchRequest(request)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	resources := make([]catalogPresentationBatchReference, 0, len(references))
	tags := make([]catalogPresentationBatchReference, 0, len(references))
	projects := make([]catalogPresentationBatchReference, 0, len(references))
	unique := map[catalogPresentationBatchReference]int{}
	indices := make([]int, len(references))
	for i, reference := range references {
		key := reference
		key.InputIndex = 0
		if first, ok := unique[key]; ok {
			indices[i] = first
			continue
		}
		indices[i] = reference.InputIndex
		unique[key] = reference.InputIndex
		switch {
		case reference.Kind == "tag":
			tags = append(tags, reference)
		case catalogPresentationProjectKinds[reference.Kind]:
			projects = append(projects, reference)
		default:
			resources = append(resources, reference)
		}
	}
	byIndex := make(map[int]catalogPresentationBatchItem, len(unique))
	groups := []struct {
		items []catalogPresentationBatchReference
		load  func(context.Context, []catalogPresentationBatchReference, string, string) ([]catalogPresentationBatchItem, error)
	}{
		{resources, s.loadCatalogResourcePresentations},
		{tags, s.loadCatalogTagPresentations},
		{projects, s.loadProjectPresentations},
	}
	for _, group := range groups {
		if len(group.items) == 0 {
			continue
		}
		loaded, loadErr := group.load(r.Context(), group.items, primary, secondary)
		if loadErr != nil {
			writeError(w, http.StatusInternalServerError, "failed to resolve resource presentations")
			return
		}
		for _, item := range loaded {
			if item.ambiguous {
				continue
			}
			item.ResolvedName = truncateUTF8(item.ResolvedName, 512)
			item.Names = presentationName(item.ResolvedLocale, item.ResolvedName)
			byIndex[item.InputIndex] = item
		}
	}
	items := make([]catalogPresentationBatchItem, 0, len(references))
	unresolved := []int{}
	for i, index := range indices {
		item, ok := byIndex[index]
		if !ok {
			unresolved = append(unresolved, references[i].InputIndex)
			continue
		}
		item.InputIndex = references[i].InputIndex
		items = append(items, item)
	}
	writeBoundedCatalogJSON(w, map[string]any{"items": items, "unresolvedInputIndices": unresolved})
}

func catalogPresentationInputs(items []catalogPresentationBatchReference) ([]string, []string, []string, []string) {
	publicIDs := make([]string, len(items))
	identifiers := make([]string, len(items))
	kinds := make([]string, len(items))
	registries := make([]string, len(items))
	for index, item := range items {
		publicIDs[index], identifiers[index], kinds[index], registries[index] = item.PublicID, strings.TrimPrefix(item.ID, "#"), item.Kind, item.Registry
	}
	return publicIDs, identifiers, kinds, registries
}

func (s *Server) loadCatalogResourcePresentations(ctx context.Context, items []catalogPresentationBatchReference, primary, secondary string) ([]catalogPresentationBatchItem, error) {
	publicIDs, identifiers, kinds, registries := catalogPresentationInputs(items)
	rows, err := s.db.Query(ctx, `with input as (
		select * from unnest($1::text[],$2::text[],$3::text[],$4::text[]) with ordinality input(public_id,identifier,kind,registry,input_index)
	), matched as (
		select input.input_index,(array_agg(match.entity_id order by match.exact desc))[1] as entity_id,count(*)>1 and not bool_or(match.exact) ambiguous
		from input join lateral (
			select resource.entity_id,entity.public_id=input.public_id as exact from (
 select id from catalog_entities where public_id=input.public_id and input.public_id<>''
 union select entity_id from game_resources where (input.kind in ('','resource') or kind_code=input.kind) and lower(canonical_id)=input.identifier and input.identifier<>''
 union select resource_id from game_resource_aliases where lower(alias_id)=input.identifier and input.identifier<>'' and (input.kind in ('','resource') or kind_code=input.kind)
 ) ids join game_resources resource on resource.entity_id=ids.id join catalog_entities entity on entity.id=ids.id
 where `+visibleResourceSQL("entity")+` and (input.kind in ('','resource') or resource.kind_code=input.kind)
 order by exact desc limit 2
		) match on true group by input.input_index
 ), selected as materialized(select entity_id,ambiguous,array_agg(input_index) indices from matched group by entity_id,ambiguous), `+latestGlobalExportScopeCTE+`
	select selected.indices,selected.ambiguous,entity.public_id,resource.canonical_id,resource.namespace,coalesce(imported.registry,''),resource.kind_code,entity.default_locale,
 coalesce(imported.names,'{}'::jsonb)||coalesce((select jsonb_object_agg(locale,name) from content_localizations
 where catalog_entity_id=entity.id and review_status='approved' and name<>''),'{}'::jsonb),
		coalesce((select public_id from oss_files where id=definition.icon_file_id and status='active' and scan_status in ('clean','trusted_generated')),''),coalesce(imported.icon_path,''),
		coalesce(owner.project_code,''),coalesce(owner.slug,''),coalesce(owner.primary_name,'')
	from selected join game_resources resource on resource.entity_id=selected.entity_id
	join catalog_entities entity on entity.id=resource.entity_id
	left join catalog_resource_definitions definition on definition.resource_id=resource.entity_id
	left join lateral(select snapshot.registry,snapshot.names,snapshot.icon_path from resource_import_snapshots snapshot join latest_revisions r on r.id=snapshot.revision_id
 where snapshot.resource_id=resource.entity_id order by coalesce(r.activated_at,r.created_at) desc,r.created_at desc,snapshot.id desc limit 1) imported on true
	left join mods owner on owner.id=resource.owner_mod_id and owner.review_status='approved'
	order by resource.kind_code,resource.canonical_id`, publicIDs, identifiers, kinds, registries)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]catalogPresentationBatchItem, 0, len(items))
	for rows.Next() {
		var item catalogPresentationBatchItem
		var positions []int64
		var defaultLocale, iconFileID, importedIconPath string
		var names []byte

		if err = rows.Scan(&positions, &item.ambiguous, &item.PublicID, &item.ID, &item.Namespace, &item.Registry, &item.Kind, &defaultLocale, &names,
			&iconFileID, &importedIconPath, &item.Source.PublicID, &item.Source.SiteID, &item.Source.Name); err != nil {
			return nil, err
		}
		item.Registry = catalogResourceRegistry(item.Kind, item.Registry)

		item.ResolvedLocale, item.ResolvedName = catalogResolvedName(names, primary, secondary, defaultLocale)
		item.IconURL = catalogRecipeResourceIconURL(item.PublicID, iconFileID, "", importedIconPath)
		if item.Source.PublicID != "" || item.Source.SiteID != "" || item.Source.Name != "" {
			item.Source.Type = "mod"
		}
		for _, pos := range positions {
			if pos < 1 || pos > int64(len(items)) {
				return nil, errors.New("invalid presentation input mapping")
			}
			item.InputIndex = items[pos-1].InputIndex
			result = append(result, item)
		}
	}
	return result, rows.Err()
}

func (s *Server) loadCatalogTagPresentations(ctx context.Context, items []catalogPresentationBatchReference, primary, secondary string) ([]catalogPresentationBatchItem, error) {
	publicIDs, identifiers, _, registries := catalogPresentationInputs(items)
	rows, err := s.db.Query(ctx, `with input as (
		select * from unnest($1::text[],$2::text[],$3::text[]) with ordinality input(public_id,identifier,registry,input_index)
	), matched as (
		select input.input_index,(array_agg(match.entity_id order by match.exact desc))[1] as entity_id
		from input join lateral (
			select tag.entity_id,entity.public_id=input.public_id as exact from (
 select id from catalog_entities where public_id=input.public_id and input.public_id<>''
 union select entity_id from catalog_tags where lower(canonical_id)=input.identifier and input.identifier<>''
 union select entity_id from catalog_tags where lower(registry||':'||canonical_id)=input.identifier and input.identifier<>''
 ) ids join catalog_tags tag on tag.entity_id=ids.id join catalog_entities entity on entity.id=ids.id
 where entity.status='active' and entity.archived_at is null and `+publicCatalogEntitySQL("entity", "tag")+` and (input.registry='' or lower(tag.registry)=input.registry)
 order by exact desc limit 2
		) match on true group by input.input_index having count(*)=1 or bool_or(match.exact)
	), selected as materialized(select entity_id,array_agg(input_index) indices from matched group by entity_id)
 select selected.indices,entity.public_id,tag.canonical_id,tag.registry,coalesce(localization.locale,''),coalesce(localization.name,'')
	from selected join catalog_tags tag on tag.entity_id=selected.entity_id
	join catalog_entities entity on entity.id=tag.entity_id
	left join lateral (select locale,name from (
 select locale,name,0 priority from content_localizations where catalog_entity_id=entity.id and review_status='approved' and name<>''
 ) choices order by case locale when $4 then 0 when $5 then 1 when entity.default_locale then 2 when 'en-US' then 3 else 4 end,locale,priority limit 1) localization on true
 order by tag.registry,tag.canonical_id`, publicIDs, identifiers, registries, primary, secondary)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]catalogPresentationBatchItem, 0, len(items))
	for rows.Next() {
		var item catalogPresentationBatchItem
		var positions []int64
		var locale, name string

		if err = rows.Scan(&positions, &item.PublicID, &item.ID, &item.Registry, &locale, &name); err != nil {
			return nil, err
		}

		item.Kind = "tag"
		item.ResolvedLocale, item.ResolvedName = normalizeContentLocale(locale), name
		for _, pos := range positions {
			if pos < 1 || pos > int64(len(items)) {
				return nil, errors.New("invalid presentation input mapping")
			}
			item.InputIndex = items[pos-1].InputIndex
			result = append(result, item)
		}
	}
	return result, rows.Err()
}

func (s *Server) loadProjectPresentations(ctx context.Context, items []catalogPresentationBatchReference, primary, secondary string) ([]catalogPresentationBatchItem, error) {
	publicIDs, identifiers, kinds, _ := catalogPresentationInputs(items)
	rows, err := s.db.Query(ctx, `with input as (
		select * from unnest($1::text[],$2::text[],$3::text[]) with ordinality input(public_id,identifier,kind,input_index)
	)
	select input.input_index,match.public_id,match.identifier,match.registry,match.kind,coalesce(tr.name,match.name),coalesce(tr.locale,match.default_locale),match.icon_url,
		match.source_public_id,match.source_site_id,match.source_name
	from input join lateral (
		select candidate.* from (
			select mod.project_code public_id,coalesce((select identifier from mod_identifiers where mod_id=mod.id order by is_primary desc,display_order,id limit 1),mod.slug) identifier,
				'mods' registry,'mod' kind,mod.primary_name name,mod.icon_url,
				mod.project_code source_public_id,mod.slug source_site_id,mod.primary_name source_name,
				case when mod.project_code=input.public_id then 0 else 1 end priority,mod.id,coalesce((select default_locale from content_subjects where subject_type='mod' and subject_id=mod.id),'en-US') default_locale
 from mods mod where input.kind='mod' and mod.review_status='approved' and
				(mod.project_code=input.public_id or lower(mod.slug)=input.identifier or exists(
					select 1 from mod_identifiers identifier where identifier.mod_id=mod.id and lower(identifier.identifier)=input.identifier))
			union all
			select pack.public_id,pack.slug,'modpacks','modpack',pack.primary_name,pack.icon_url,
				pack.public_id,pack.slug,pack.primary_name,case when pack.public_id=input.public_id then 0 else 1 end,pack.id,pack.default_locale
 from modpacks pack where input.kind='modpack' and pack.review_status='approved' and
				(pack.public_id=input.public_id or lower(pack.slug)=input.identifier)
			union all
			select project.public_id,project.slug,project.project_type,project.project_type,project.primary_name,project.icon_url,
				project.public_id,project.slug,project.primary_name,case when project.public_id=input.public_id then 0 else 1 end,project.id,project.default_locale
 from simple_projects project where input.kind=project.project_type and project.review_status='approved' and
				(project.public_id=input.public_id or lower(project.slug)=input.identifier)
			union all
			select server.public_id,server.public_id,'minecraft_server','minecraft_server',server.name,'',
				server.public_id,server.public_id,server.name,case when server.public_id=input.public_id then 0 else 1 end,server.id,''
 from minecraft_servers server where input.kind='minecraft_server' and server.review_status='approved' and
				(server.public_id=input.public_id or lower(server.slug)=input.identifier)
		) candidate order by candidate.priority limit 1
	) match on true
 left join lateral (select locale,name from (
 select locale,name from content_localizations where match.kind in ('mod','modpack') and subject_type=match.kind and subject_id=match.id and review_status='approved'
 union all select locale,name from simple_project_localizations where match.kind not in ('mod','modpack','minecraft_server') and project_id=match.id
 ) candidates where name<>'' and locale in ($4,$5,match.default_locale) order by case locale when $4 then 0 when $5 then 1 else 2 end limit 1) tr on true
 `, publicIDs, identifiers, kinds, primary, secondary)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]catalogPresentationBatchItem, 0, len(items))
	for rows.Next() {
		var item catalogPresentationBatchItem
		var inputIndex int
		if err = rows.Scan(&inputIndex, &item.PublicID, &item.ID, &item.Registry, &item.Kind, &item.ResolvedName, &item.ResolvedLocale, &item.IconURL,
			&item.Source.PublicID, &item.Source.SiteID, &item.Source.Name); err != nil {
			return nil, err
		}

		item.Source.Type = item.Kind
		if inputIndex < 1 || inputIndex > len(items) {
			return nil, errors.New("invalid presentation input mapping")
		}
		item.InputIndex = items[inputIndex-1].InputIndex
		result = append(result, item)
	}
	return result, rows.Err()
}

func presentationName(locale, name string) map[string]string {
	if locale == "" || name == "" {
		return map[string]string{}
	}
	return map[string]string{locale: name}
}

func truncateUTF8(value string, maximumRunes int) string {
	value = strings.TrimSpace(value)
	runes := []rune(value)
	if len(runes) > maximumRunes {
		return string(runes[:maximumRunes])
	}
	return value
}
