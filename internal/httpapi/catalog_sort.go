package httpapi

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"unicode/utf8"

	"mcmods-cn-backend/internal/catalogpolicy"
)

// Catalog counts come from the site's route projection used for sorting.
type projectCatalogStats struct {
	Downloads   int64    `json:"downloads"`
	Views       int64    `json:"views"`
	Favorites   int64    `json:"favorites"`
	Comments    int64    `json:"comments"`
	RatingCount int64    `json:"ratingCount"`
	Rating      *float64 `json:"rating"`
}

const projectCatalogStatsSQL = `case when popularity.object_route_id is not null then jsonb_build_object(
	'downloads',popularity.download_count,'views',popularity.view_count,'favorites',popularity.favorite_count,
	'comments',popularity.comment_count,'ratingCount',popularity.rating_count,
	'rating',case when popularity.rating_count>0 then popularity.rating_average end) end`

type catalogSort string
type catalogSortDirection string

const (
	catalogSortRelevance catalogSort = "relevance"
	catalogSortPublished catalogSort = "published"
	catalogSortHeat      catalogSort = "heat"
	catalogSortUpdated   catalogSort = "updated"
	catalogSortCollected catalogSort = "collected"
	catalogSortDownloads catalogSort = "downloads"
	catalogSortFavorites catalogSort = "favorites"
	catalogSortRating    catalogSort = "rating"
	catalogSortViews     catalogSort = "views"
	catalogSortComments  catalogSort = "comments"
	catalogSortName      catalogSort = "name"

	catalogSortAscending  catalogSortDirection = "asc"
	catalogSortDescending catalogSortDirection = "desc"
)

func parseCatalogSort(value string) (catalogSort, bool) {
	if strings.TrimSpace(value) == "" {
		return catalogSortRelevance, true
	}
	sort := catalogSort(strings.TrimSpace(value))
	switch sort {
	case catalogSortRelevance, catalogSortPublished, catalogSortHeat, catalogSortUpdated, catalogSortCollected,
		catalogSortDownloads, catalogSortFavorites, catalogSortRating, catalogSortViews,
		catalogSortComments, catalogSortName:
		return sort, true
	default:
		return "", false
	}
}

func parseCatalogSortDirection(value string, sort catalogSort) (catalogSortDirection, bool) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "", "default":
		if sort == catalogSortName {
			return catalogSortAscending, true
		}
		return catalogSortDescending, true
	case string(catalogSortAscending):
		return catalogSortAscending, true
	case string(catalogSortDescending):
		return catalogSortDescending, true
	default:
		return "", false
	}
}

func parseCatalogList(value string, maximum int) ([]string, bool) {
	parts := strings.Split(value, ",")
	result := make([]string, 0, min(len(parts), maximum))
	seen := make(map[string]struct{}, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if len(part) > 80 {
			return nil, false
		}
		if _, exists := seen[part]; exists {
			continue
		}
		if len(result) >= maximum {
			return nil, false
		}
		seen[part] = struct{}{}
		result = append(result, part)
	}
	return result, true
}

func parseCatalogModFilters(value string) ([]string, bool) {
	if value == "" {
		return []string{}, true
	}
	seen := map[string]bool{}
	var result []string
	for candidate := range strings.SplitSeq(value, ",") {
		normalized := catalogpolicy.NormalizeModIdentifier(candidate)
		if normalized == "" {
			return nil, false
		}
		if !seen[normalized] {
			if len(result) >= 32 {
				return nil, false
			}
			seen[normalized] = true
			result = append(result, normalized)
		}
	}
	return result, true
}

func parseCatalogQuery(value string) (string, bool) {
	value = strings.TrimSpace(value)
	return value, utf8.ValidString(value) && utf8.RuneCountInString(value) <= 200
}

func parseCatalogScalar(value string) (string, bool) {
	value = strings.TrimSpace(value)
	return value, utf8.ValidString(value) && len(value) <= 80 && !strings.Contains(value, ",")
}

func parseCatalogBoolean(value string) (string, bool) {
	value = strings.TrimSpace(value)
	return value, value == "" || value == "true" || value == "false"
}

func parseCatalogVersionMode(value string) (string, bool) {
	switch strings.TrimSpace(value) {
	case "", "any":
		return "any", true
	case "all":
		return "all", true
	default:
		return "", false
	}
}

// Only expose filters with a predicate for the selected project table.
func projectFeaturePredicates(kind string) map[string]string {
	alias := "m"
	if kind == "modpack" {
		alias = "pack"
	} else if kind != "mod" {
		return nil
	}
	return map[string]string{
		"gallery":   "exists(select 1 from " + kind + "_gallery_images gallery where gallery." + kind + "_id=" + alias + ".id)",
		"downloads": catalogDownloadSourceSQL(kind, alias),
		"reviewed":  alias + ".review_status='approved'",
	}
}
func projectFeatureSQL(kind string) string {
	p := projectFeaturePredicates(kind)
	var sql strings.Builder
	for _, key := range slices.Sorted(maps.Keys(p)) {
		sql.WriteString(" when '" + key + "' then " + p[key])
	}
	return sql.String()
}
func validCatalogFeatures(values []string, kinds ...string) bool {
	kind := "mod"
	if len(kinds) > 0 {
		kind = kinds[0]
	}
	predicates := projectFeaturePredicates(kind)
	for _, value := range values {
		if predicates[value] == "" {
			return false
		}
	}
	return true
}

func everyCatalogValueAllowed(values []string, allowed map[string]bool) bool {
	for _, value := range values {
		if !allowed[value] {
			return false
		}
	}
	return true
}

func firstCatalogValue(values []string) string {
	if len(values) == 0 {
		return ""
	}
	return values[0]
}

// parseCatalogUpdatedRange returns a day count. A negative count means older
// than the absolute value; zero means no time filter. Keeping this conversion
// here gives every catalog the same whitelist and boundary semantics.
func parseCatalogUpdatedRange(value string) (int, bool) {
	switch strings.TrimSpace(value) {
	case "", "all":
		return 0, true
	case "week":
		return 7, true
	case "month":
		return 30, true
	case "quarter":
		return 90, true
	case "year":
		return 365, true
	case "stale":
		return -365, true
	default:
		return 0, false
	}
}

func catalogSortUsesSearchIndex(sort catalogSort) bool {
	return sort == catalogSortRelevance
}

// catalogOrderSQL only receives server-owned SQL identifiers. User input is
// first reduced to catalogSort by parseCatalogSort, so no request text is ever
// interpolated into a query.
func catalogOrderSQL(sort catalogSort, direction catalogSortDirection, indexed bool, indexedPosition int, published, updated, id, name string) string {
	if indexed {
		return fmt.Sprintf("array_position($%d::bigint[],%s),%s desc,%s desc", indexedPosition, id, updated, id)
	}
	directionSQL := string(direction)
	if directionSQL != string(catalogSortAscending) {
		directionSQL = string(catalogSortDescending)
	}
	stable := fmt.Sprintf("%s %s,%s %s", updated, directionSQL, id, directionSQL)
	withStable := func(expression string) string {
		return fmt.Sprintf("%s %s,%s", expression, directionSQL, stable)
	}
	switch sort {
	case catalogSortPublished:
		return withStable(published)
	case catalogSortUpdated, catalogSortCollected:
		return stable
	case catalogSortDownloads:
		return withStable("coalesce(popularity.download_count,0)")
	case catalogSortFavorites:
		return withStable("coalesce(popularity.favorite_count,0)")
	case catalogSortRating:
		return fmt.Sprintf("coalesce(popularity.bayesian_rating,0) %s,coalesce(popularity.rating_count,0) %s,%s", directionSQL, directionSQL, stable)
	case catalogSortViews:
		return withStable("coalesce(popularity.view_count,0)")
	case catalogSortComments:
		return withStable("coalesce(popularity.comment_count,0)")
	case catalogSortName:
		return fmt.Sprintf("lower(%s) %s,%s %s", name, directionSQL, id, directionSQL)
	default:
		return withStable("coalesce(popularity.heat_score,0)")
	}
}

func catalogRelevanceOrder(alias, idColumn, queryParameter string) string {
	return strings.NewReplacer("@root", alias, "@code", idColumn, "@q", queryParameter).Replace(`case
 when lower(@root.@code)=lower(@q) then 0
 when lower(@root.primary_name)=lower(@q) or lower(@root.slug)=lower(@q) then 1
 when starts_with(lower(@root.primary_name),lower(@q)) then 2
 when strpos(lower(@root.primary_name),lower(@q))>0 then 3 else 4 end,@root.updated_at desc,@root.id desc`)
}
