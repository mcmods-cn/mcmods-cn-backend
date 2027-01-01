package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"strings"
)

var errLayoutResourceLimit = errors.New("layout exceeds the 20000 active resource limit")

const modContentLayoutPatchRoute = "PATCH /api/v1/mods/{siteId}/content-sections/{sectionId}/layout"

// The reason for a reversible setting or placement change is audit metadata.
// Category names/descriptions are user content and still use duplicate checks.
func layoutSettingsOnly(body []byte) bool {
	var patch modContentLayoutPatch
	if json.Unmarshal(body, &patch) != nil || patch.DisplayMode == "" || len(patch.CategoryChanges) != 0 {
		return false
	}
	return patch.Categories == nil || len(*patch.Categories) == 0
}

const maxModContentLayoutPatchResources = 1000

type modContentLayoutPatch struct {
	Generation          *int64                          `json:"baseLayoutGeneration,omitempty"`
	VersionPublicID     string                          `json:"versionPublicId"`
	RootSectionPublicID string                          `json:"rootSectionPublicId"`
	DisplayMode         string                          `json:"displayMode"`
	CategoryChanges     []modContentLayoutCategoryEdit  `json:"categoryChanges,omitempty"`
	RemovedCategories   []string                        `json:"removedCategories,omitempty"`
	Categories          *[]modContentLayoutCategoryEdit `json:"categories,omitempty"`
	Resources           []modContentLayoutResourceEdit  `json:"resources"`
	Reason              string                          `json:"reason"`
	BaseRevisionID      *string                         `json:"baseRevisionId,omitempty"`
}

type currentModContentLayoutResource struct {
	Edit        modContentLayoutResourceEdit
	KindCode    string
	CanonicalID string
	Definition  []byte
}

func normalizeModContentLayoutPatch(patch *modContentLayoutPatch) error {
	patch.VersionPublicID = strings.ToLower(strings.TrimSpace(patch.VersionPublicID))
	patch.RootSectionPublicID = strings.ToLower(strings.TrimSpace(patch.RootSectionPublicID))
	patch.DisplayMode = strings.ToLower(strings.TrimSpace(patch.DisplayMode))
	patch.Reason = strings.TrimSpace(patch.Reason)
	if patch.VersionPublicID == "" || !modContentPublicIDPattern.MatchString(patch.RootSectionPublicID) ||
		(patch.DisplayMode != "compact" && patch.DisplayMode != "large") || len(patch.Reason) > 500 ||
		len(patch.Resources) > maxModContentLayoutPatchResources ||
		(patch.Categories != nil && len(*patch.Categories) > maxModContentCategories) {
		return errCatalogEditorInvalid
	}
	if patch.Categories != nil {
		if patch.CategoryChanges != nil || patch.RemovedCategories != nil {
			return errCatalogEditorInvalid
		}
		return normalizeLayoutEntries(*patch.Categories, patch.Resources)
	}
	if len(patch.CategoryChanges)+len(patch.RemovedCategories) > maxModContentCategories ||
		(len(patch.CategoryChanges)+len(patch.RemovedCategories) > 0 && patch.Generation == nil) {
		return errCatalogEditorInvalid
	}
	if err := normalizeLayoutEntries(patch.CategoryChanges, patch.Resources); err != nil {
		return err
	}
	seen := make(map[string]bool)
	for _, c := range patch.CategoryChanges {
		seen[c.PublicID] = true
	}
	for i, raw := range patch.RemovedCategories {
		id := strings.ToLower(strings.TrimSpace(raw))
		if !modContentPublicIDPattern.MatchString(id) || seen[id] {
			return fieldError("removedCategories["+id+"]", "invalid or duplicate category")
		}
		seen[id] = true
		patch.RemovedCategories[i] = id
	}
	return nil
}

func applyModContentLayoutPatch(current *modContentLayoutEdit, patch modContentLayoutPatch) error {
	categories := current.Categories
	if patch.Categories != nil {
		categories = append([]modContentLayoutCategoryEdit(nil), (*patch.Categories)...)
	} else if len(patch.CategoryChanges)+len(patch.RemovedCategories) > 0 {
		removed := map[string]bool{}
		for _, id := range patch.RemovedCategories {
			removed[id] = true
		}
		updates := map[string]modContentLayoutCategoryEdit{}
		for _, c := range patch.CategoryChanges {
			updates[c.PublicID] = c
		}
		categories = make([]modContentLayoutCategoryEdit, 0, len(current.Categories))
		for _, c := range current.Categories {
			if removed[c.PublicID] {
				delete(removed, c.PublicID)
				continue
			}
			if updated, ok := updates[c.PublicID]; ok {
				c = updated
				delete(updates, c.PublicID)
			}
			categories = append(categories, c)
		}
		if len(removed) > 0 {
			return errCatalogEditorInvalid
		}
		for _, c := range patch.CategoryChanges {
			if _, ok := updates[c.PublicID]; ok {
				categories = append(categories, c)
			}
		}
	}
	allowedSections := map[string]struct{}{current.RootSectionPublicID: {}}
	for _, category := range categories {
		allowedSections[category.PublicID] = struct{}{}
	}
	resourceIndexes := make(map[string]int, len(current.Resources))
	for index := range current.Resources {
		resourceIndexes[current.Resources[index].ResourcePublicID] = index
	}
	for _, resource := range patch.Resources {
		_, exists := resourceIndexes[resource.ResourcePublicID]
		if !exists {
			return errCatalogEditorInvalid
		}
		if _, allowed := allowedSections[resource.SectionPublicID]; !allowed {
			return errCatalogEditorInvalid
		}
	}
	// Validate every explicit move before mutating the merged state. Only
	// unchanged resources displaced by category deletion may fall back to root.
	current.Categories = categories
	for _, resource := range patch.Resources {
		index := resourceIndexes[resource.ResourcePublicID]
		if resource.Advancement == nil {
			resource.Advancement = current.Resources[index].Advancement
		}
		current.Resources[index] = resource
	}
	for index := range current.Resources {
		if _, exists := allowedSections[current.Resources[index].SectionPublicID]; !exists {
			current.Resources[index].SectionPublicID = current.RootSectionPublicID
			current.Resources[index].Ordinal = 1_000_000_000
			current.Resources[index].SimilarGroupID = ""
		}
	}
	current.DisplayMode = patch.DisplayMode
	current.Reason = patch.Reason
	current.BaseRevisionID = patch.BaseRevisionID
	return nil
}

func loadCurrentModContentLayout(
	ctx context.Context,
	db modContentQuerier,
	modID, rootSectionID, versionID int64,
	rootPublicID, versionPublicID, displayMode string, patch modContentLayoutPatch,
) (modContentLayoutEdit, error) {
	result := modContentLayoutEdit{
		VersionPublicID: versionPublicID, RootSectionPublicID: rootPublicID, DisplayMode: displayMode,
		Categories: []modContentLayoutCategoryEdit{}, Resources: []modContentLayoutResourceEdit{},
	}
	var oversized bool
	if err := db.QueryRow(ctx, `with recursive tree as (
 select id from mod_content_sections where id=$1 and mod_id=$2 and status='active'
 union all select c.id from mod_content_sections c join tree t on t.id=c.parent_id where c.status='active')
 select exists(select from tree t join mod_content_section_resources p on p.section_id=t.id and p.version_id=$3
 join catalog_entities e on e.id=p.resource_id and e.status='active' and e.archived_at is null
 join mod_resource_version_details d on d.resource_id=p.resource_id and d.version_id=p.version_id and d.status='active'
 offset $4 limit 1)`, rootSectionID, modID, versionID, maxModContentResources).Scan(&oversized); err != nil {
		return result, err
	}
	if oversized {
		return result, errLayoutResourceLimit
	}
	// The graph needs IDs and positions. Read translation bodies only for
	// categories explicitly edited, to compare them against the submitted edit.
	changed := make([]string, 0, len(patch.CategoryChanges))
	for _, c := range patch.CategoryChanges {
		changed = append(changed, c.PublicID)
	}
	categoryRows, err := db.Query(ctx, `with recursive subtree as (
		select id from mod_content_sections where id=$1 and mod_id=$2 and status='active'
		union all select child.id from mod_content_sections child join subtree parent on child.parent_id=parent.id
		where child.status='active'
	)
	select section.public_id,coalesce(parent.public_id,''),section.default_locale,section.ordinal,
		case when $3 or section.public_id=any($4::text[]) then coalesce((select jsonb_agg(jsonb_build_object('locale',localization.locale,'name',localization.name,
		 'summary',localization.description,'contentMarkdown','') order by localization.locale)
		 from mod_content_section_localizations localization where localization.section_id=section.id),'[]'::jsonb) end
	from subtree join mod_content_sections section on section.id=subtree.id
	left join mod_content_sections parent on parent.id=section.parent_id
	where section.id<>$1 order by section.id`, rootSectionID, modID, patch.Categories != nil, changed)
	if err != nil {
		return result, err
	}
	for categoryRows.Next() {
		var category modContentLayoutCategoryEdit
		var localizations []byte
		if err = categoryRows.Scan(&category.PublicID, &category.ParentPublicID, &category.DefaultLocale, &category.Ordinal, &localizations); err != nil {
			categoryRows.Close()
			return result, err
		}
		if len(localizations) > 0 {
			if err = json.Unmarshal(localizations, &category.Localizations); err != nil {
				categoryRows.Close()
				return result, err
			}
		}
		result.Categories = append(result.Categories, category)
	}
	if err = categoryRows.Err(); err != nil {
		categoryRows.Close()
		return result, err
	}
	categoryRows.Close()

	resourceRows, err := db.Query(ctx, `with recursive `+disabledSectionFieldsCTE+`, subtree as (
		select id,public_id from mod_content_sections where id=$1 and mod_id=$2 and status='active'
		union all select child.id,child.public_id from mod_content_sections child join subtree parent on child.parent_id=parent.id
		where child.status='active'
	)
	select entity.public_id,resource.kind_code,resource.canonical_id,subtree.public_id,placement.ordinal,
		placement.similar_group_id,case when resource.kind_code='minecraft.advancement' then jsonb_build_object(
 'parentId',coalesce(effective.data->>'parentId',effective.data->>'parent'),
 'layoutGroupId',effective.data->>'layoutGroupId','display',jsonb_build_object('x',effective.data#>'{display,x}','y',effective.data#>'{display,y}')) else '{}'::jsonb end
	from subtree join mod_content_section_resources placement on placement.section_id=subtree.id and placement.version_id=$3
	join catalog_entities entity on entity.id=placement.resource_id and entity.status='active' and entity.archived_at is null
	join game_resources resource on resource.entity_id=placement.resource_id
	join mod_resource_version_details detail on detail.resource_id=placement.resource_id and detail.version_id=$3 and detail.status='active'
	left join lateral (select snapshot.data,snapshot.entry_type_code from resource_import_snapshots snapshot
	 join catalog_import_revisions revision on revision.id=snapshot.revision_id
	 where resource.kind_code='minecraft.advancement' and snapshot.resource_id=placement.resource_id
	  and revision.target_version_id=$3 and revision.is_active and revision.status in ('ready','partial')
	 order by coalesce(revision.activated_at,revision.created_at) desc limit 1) imported on true`+visibleSectionDefinitionJoin+`
	order by subtree.id,placement.ordinal,placement.resource_id limit $4`, rootSectionID, modID, versionID, maxModContentResources+1)
	if err != nil {
		return result, err
	}
	currentResources := make([]currentModContentLayoutResource, 0)
	for resourceRows.Next() {
		var resource currentModContentLayoutResource
		if err = resourceRows.Scan(&resource.Edit.ResourcePublicID, &resource.KindCode, &resource.CanonicalID,
			&resource.Edit.SectionPublicID, &resource.Edit.Ordinal, &resource.Edit.SimilarGroupID, &resource.Definition); err != nil {
			resourceRows.Close()
			return result, err
		}
		currentResources = append(currentResources, resource)
	}
	if err = resourceRows.Err(); err != nil {
		resourceRows.Close()
		return result, err
	}
	resourceRows.Close()
	if len(currentResources) > maxModContentResources {
		return result, errLayoutResourceLimit
	}

	advancementPublicIDByCanonicalID := make(map[string]string, len(currentResources))
	importRows := make([]catalogResourceImportRow, 0)
	for _, resource := range currentResources {
		if resource.KindCode == "minecraft.advancement" {
			advancementPublicIDByCanonicalID[strings.ToLower(strings.TrimSpace(resource.CanonicalID))] = resource.Edit.ResourcePublicID
			importRows = append(importRows, catalogResourceImportRow{KindCode: resource.KindCode, CanonicalID: resource.CanonicalID, Data: string(resource.Definition)})
		}
	}
	derivedGroups := importedAdvancementLayoutGroups(importRows)
	for _, resource := range currentResources {
		if resource.KindCode == "minecraft.advancement" {
			var definition map[string]any
			if len(resource.Definition) > 0 && json.Unmarshal(resource.Definition, &definition) != nil {
				return result, errors.New("invalid stored advancement layout")
			}
			parentCanonicalID := strings.ToLower(strings.TrimSpace(stringValue(definition["parentId"])))
			if parentCanonicalID == "" {
				parentCanonicalID = strings.ToLower(strings.TrimSpace(stringValue(definition["parent"])))
			}
			display, _ := definition["display"].(map[string]any)
			groupID := strings.TrimSpace(stringValue(definition["layoutGroupId"]))
			if groupID == "" {
				groupID = derivedGroups[strings.ToLower(strings.TrimSpace(resource.CanonicalID))]
			}
			defaultX, defaultY := defaultAdvancementLayoutPosition(resource.Edit.Ordinal)
			resource.Edit.Advancement = &modContentAdvancementLayoutEdit{
				ParentResourcePublicID: advancementPublicIDByCanonicalID[parentCanonicalID],
				GroupID:                groupID,
				X:                      numericLayoutValue(display["x"], defaultX),
				Y:                      numericLayoutValue(display["y"], defaultY),
			}
		}
		result.Resources = append(result.Resources, resource.Edit)
	}
	return result, nil
}

func numericLayoutValue(value any, fallback float64) float64 {
	if number, ok := value.(float64); ok && !math.IsNaN(number) && !math.IsInf(number, 0) {
		return number
	}
	return fallback
}

// Keep the original five-column layout until the coordinate limit is reached,
// then start the next five columns to the right.
func defaultAdvancementLayoutPosition(index int) (float64, float64) {
	const columns = 5
	const rows = maxModContentLayoutCoordinate + 1
	return float64(index%columns + index/(rows*columns)*columns), float64(index / columns % rows)
}
