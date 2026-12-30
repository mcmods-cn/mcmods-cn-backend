package httpapi

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

type projectCatalogPage struct {
	query, excludeSiteID, afterProject string
	modFilters                         []string
	limit, offset                      int
	sort                               catalogSort
	direction                          catalogSortDirection
	filters                            []any
	filtered                           bool
	requiresDownloads                  bool
	indexTag                           string
	indexable                          bool
}

func parseProjectCatalogPage(w http.ResponseWriter, r *http.Request, kind string) *projectCatalogPage {
	query, validQuery := parseCatalogQuery(r.URL.Query().Get("q"))
	excludeSiteID, exclusionErr := parseCatalogSlugExclusion(r.URL.Query())
	versions, validVersions := parseCatalogList(r.URL.Query().Get("version"), 20)
	loaders, validLoaders := parseCatalogList(r.URL.Query().Get("loader"), 20)
	primaryCategories, validPrimary := parseCatalogList(r.URL.Query().Get("primary"), 1)
	tags, validTags := parseCatalogList(r.URL.Query().Get("tag"), 20)
	environments, validEnvironments := parseCatalogList(r.URL.Query().Get("environment"), 10)
	statuses, validStatuses := parseCatalogList(r.URL.Query().Get("status"), 10)
	sources, validSources := parseCatalogList(r.URL.Query().Get("source"), 10)
	licenses, validLicenses := parseCatalogList(r.URL.Query().Get("license"), 20)
	features, validFeatures := parseCatalogList(strings.Join(r.URL.Query()["feature"], ","), 20)
	categories, allowedTags, allowedEnvironments := allowedModCategories, allowedModTags, allowedModEnvironments
	var modFilters []string
	if kind == "modpack" {
		categories, allowedTags, allowedEnvironments = allowedModpackCategories, allowedModpackCategories, stringSet("clientOnly", "serverOnly", "bothRequired")
		var ok bool
		modFilters, ok = parseCatalogModFilters(strings.Join(r.URL.Query()["mods"], ","))
		if !ok {
			writeAPIError(w, 400, "INVALID_MOD_FILTER", "expected at most 32 distinct valid mod identifiers", 0, map[string]string{"field": "mods"})
			return nil
		}
	}
	updatedDays, validUpdated := parseCatalogUpdatedRange(r.URL.Query().Get("updated"))
	if !validQuery || exclusionErr != nil || !validVersions || !validLoaders || !validPrimary || !validTags || !validEnvironments ||
		!validStatuses || !validSources || !validLicenses || !validFeatures || !validCatalogFeatures(features, kind) || !validUpdated ||
		!everyCatalogValueAllowed(primaryCategories, categories) || !everyCatalogValueAllowed(tags, allowedTags) ||
		!everyCatalogValueAllowed(environments, allowedEnvironments) ||
		!everyCatalogValueAllowed(statuses, allowedModStatuses) || !everyCatalogValueAllowed(sources, allowedModSourceStatuses) ||
		!everyCatalogValueAllowed(licenses, allowedModLicenses) {
		writeError(w, http.StatusBadRequest, "invalid catalog filter")
		return nil
	}
	versionMode, validVersionMode := parseCatalogVersionMode(r.URL.Query().Get("versionMode"))
	if !validVersionMode {
		writeError(w, http.StatusBadRequest, "invalid version mode")
		return nil
	}
	rawSort := r.URL.Query().Get("sort")
	sort, validSort := parseCatalogSort(rawSort)
	direction, validDirection := parseCatalogSortDirection(r.URL.Query().Get("order"), sort)
	if !validSort || !validDirection || sort == catalogSortRelevance && direction == catalogSortAscending && query != "" {
		writeError(w, http.StatusBadRequest, "invalid catalog sort")
		return nil
	}
	limit := boundedLimit(r.URL.Query().Get("limit"), 24, 100)
	offset := boundedOffset(r.URL.Query().Get("offset"))

	page := &projectCatalogPage{query: strings.Join(strings.Fields(query), " "), excludeSiteID: excludeSiteID, modFilters: modFilters, limit: limit, offset: offset, sort: sort, direction: direction,
		filters:  []any{versions, loaders, primaryCategories, tags, versionMode, environments, statuses, sources, licenses, features, updatedDays},
		filtered: len(versions)+len(loaders)+len(primaryCategories)+len(tags)+len(environments)+len(statuses)+len(sources)+len(licenses)+len(features)+len(modFilters) > 0 || updatedDays != 0}
	// The index truncates distinct loaders and versions at 64 and has no
	// pair information. Only a tag can be pushed down without losing results.
	page.requiresDownloads = slices.Contains(features, "downloads")
	page.indexable = !page.filtered
	if updatedDays == 0 && len(primaryCategories)+len(environments)+len(statuses)+len(sources)+len(licenses)+len(features)+len(modFilters)+len(versions)+len(loaders) == 0 && len(tags) == 1 {
		page.indexTag = tags[0]
		page.indexable = true
	}
	if after := strings.TrimSpace(r.URL.Query().Get("afterProject")); after != "" {
		if kind != "mod" || !validCatalogPublicID(after) || page.filtered || page.query != "" || page.excludeSiteID != "" || offset != 0 ||
			!(sort == catalogSortHeat || sort == catalogSortRelevance) || direction != catalogSortDescending {
			writeError(w, 400, "invalid mod heat continuation")
			return nil
		}
		page.afterProject = after
	}
	return page
}

func (s *Server) catalogRows(w http.ResponseWriter, r *http.Request, c *projectCatalogPage, kind, alias, projection, filter string, allowIndex bool, args []any) (pgx.Rows, int, func()) {
	claims := currentClaims(r)
	end := func() {}
	if c.query != "" {
		var ctx context.Context
		ctx, end = context.WithTimeout(r.Context(), 3500*time.Millisecond)
		r = r.WithContext(ctx)
	}
	indexed := indexedSearchPage{}
	if c.afterProject == "" && allowIndex && catalogSortUsesSearchIndex(c.sort) && c.indexable {
		indexed = s.searchProjectPage(r.Context(), c.query, kind, c.indexTag, "", "", claims, c.limit, c.offset, r.URL.Query().Get("includeTotal") != "false")
	}
	release := end
	if !indexed.Used && c.query != "" {
		var done func()
		r, done = searchSQLBudget(w, r)
		release = func() { done(); end() }
		if done == nil {
			end()
			return nil, 0, nil
		}
	}
	offset, total := c.offset, indexed.Total
	table := kind + "s " + alias
	// Apply the same provider exclusion before both the count and page
	// queries. A listed internal release still qualifies as a download.
	if c.requiresDownloads && len(s.cfg.LinkOnlyProjectIDs) > 0 {
		column := "public_id"
		if kind == "mod" {
			column = "project_code"
		}
		args = append(args, s.cfg.LinkOnlyProjectIDs)
		filter += fmt.Sprintf(" and (%s.%s<>all($%d::text[]) or %s)", alias, column, len(args), catalogInternalDownloadSQL(kind, alias))
	}
	order := catalogOrderSQL(c.sort, c.direction, indexed.Used, 4, "coalesce("+alias+".published_at,"+alias+".created_at)", alias+".updated_at", alias+".id", alias+".primary_name")
	if c.sort == catalogSortRelevance && !indexed.Used && c.query != "" {
		idColumn := "public_id"
		if kind == "mod" {
			idColumn = "project_code"
		}
		order = catalogRelevanceOrder(alias, idColumn, "$2")
	}
	fail := func() (pgx.Rows, int, func()) {
		writeSearchError(w, r, "failed to load "+kind+" catalog")
		release()
		return nil, 0, nil
	}
	if indexed.Used {
		args[2], args[3] = true, indexed.IDs
		offset = 0
	} else if r.URL.Query().Get("includeTotal") == "false" {
		total = -1
	} else if err := s.db.QueryRow(r.Context(), "select count(*) from "+table+" "+filter, args...).Scan(&total); err != nil {
		return fail()
	}
	from := " from " + table + " left join public_routes popularity_route on popularity_route.entity_type='" + kind + "' and popularity_route.internal_id=" + alias + ".id left join content_popularity_stats popularity on popularity.object_route_id=popularity_route.id "
	sql := "select " + projection + from + filter + " order by " + order + fmt.Sprintf(" limit $%d offset $%d", len(args)+1, len(args)+2)
	args = append(args, c.limit, offset)
	if kind == "mod" && !c.filtered && c.query == "" && c.excludeSiteID == "" && (c.sort == catalogSortRelevance || c.sort == catalogSortHeat) && c.direction == catalogSortDescending {
		// The catalog includes approved projects without a statistics row.
		// Merge only the viewer's drafts with the indexed public candidates.
		sql = `with candidates as not materialized (
    (select project_internal_id id,heat_score,updated_at from admin_project_catalog
      where entity_type='mod' and review_status='approved'
      order by heat_score desc,updated_at desc,project_internal_id desc limit ($2::bigint+$3::bigint))
    union all
    (select m.id,coalesce(popularity.heat_score,0),m.updated_at ` + from + `
      where $1::bigint>0 and m.submitted_by=$1 and m.review_status<>'approved'
      order by 2 desc,3 desc,1 desc limit ($2+$3))
  ), chosen as materialized (
    select * from candidates order by heat_score desc,updated_at desc,id desc limit $2 offset $3
  ) select ` + projection + from + `join chosen on chosen.id=m.id where m.review_status='approved' or m.submitted_by=$1
    order by chosen.heat_score desc,chosen.updated_at desc,chosen.id desc`
		args = []any{claims.Subject, c.limit, offset}
		if c.afterProject != "" {
			// Bind the continuation to a currently visible row, never to another
			// viewer's draft. Both branches use the same strict three-key order.
			boundary := `with anchor as materialized (
 select heat_score,updated_at,project_internal_id from admin_project_catalog p
 where p.entity_type='mod' and p.public_id=$4 and (p.review_status='approved'
 or exists(select from mods where id=p.project_internal_id and submitted_by=$1))
 ), candidates`
			sql = strings.Replace(sql, "with candidates", boundary, 1)
			sql = strings.Replace(sql, "review_status='approved'\n      order", "review_status='approved' and (heat_score,updated_at,project_internal_id)<(select * from anchor)\n      order", 1)
			sql = strings.Replace(sql, "m.review_status<>'approved'", "m.review_status<>'approved' and (coalesce(popularity.heat_score,0),m.updated_at,m.id)<(select * from anchor)", 1)
			args = append(args, c.afterProject)
		}
	}
	rows, err := s.db.Query(r.Context(), sql, args...)
	if err != nil {
		return fail()
	}
	return rows, total, release
}

func projectCompatibilityPredicate(kind, alias string) string {
	return strings.NewReplacer("@table", kind+"_loader_compatibilities", "@id", kind+"_id", "@root", alias+".id").Replace(`
 and (cardinality($5::text[])=0 and (cardinality($6::text[])=0 or exists(
     select 1 from @table c where c.@id=@root and lower(c.loader)=any(array(select lower(v) from unnest($6::text[]) v))))
   or cardinality($5)>0 and (
    $9='all' and not exists(select from unnest($5) requested(version) where not exists(
      select from @table c where c.@id=@root and c.minecraft_version=requested.version and (cardinality($6)=0 or lower(c.loader)=any(array(select lower(v) from unnest($6::text[]) v)))))
    or $9<>'all' and exists(select from @table c where c.@id=@root and c.minecraft_version=any($5)
       and (cardinality($6)=0 or lower(c.loader)=any(array(select lower(v) from unnest($6::text[]) v))))))`)
}

// Match each whitespace-separated search term in any of the indexed project
// fields. Bound excerpt lengths before matching document text.
// strpos treats SQL wildcard characters in a project name literally.
func projectTextPredicate(kind, alias, publicID string) string {
	identifiers := ""
	if kind == "mod" {
		identifiers = `or exists(select from mod_identifiers i where i.mod_id=m.id and strpos(lower(i.identifier),word)>0)`
	}
	return strings.NewReplacer("@kind", kind, "@root", alias, "@code", publicID, "@identifiers", identifiers).Replace(`
 and (($3 and @root.id=any($4::bigint[])) or (not $3 and ($2::text='' or not exists(
 select from unnest(string_to_array(lower($2),' ')) t(word) where not (
  strpos(lower(@root.slug),word)>0 or strpos(lower(@root.@code),word)>0
  or strpos(lower(@root.primary_name),word)>0 or strpos(lower(@root.secondary_name),word)>0
  or strpos(lower(@root.abbreviation),word)>0 or strpos(lower(@root.search_excerpt),word)>0
  or exists(select from content_localizations tr where tr.subject_type='@kind' and tr.subject_id=@root.id
   and strpos(lower(tr.project_search_excerpt),word)>0)
  or exists(select from unnest(@root.search_keywords) k where strpos(lower(k),word)>0)
  @identifiers
  or exists(select from content_creator_bindings b join creators c on c.id=b.creator_id and c.review_status='approved'
   where b.subject_type='@kind' and b.subject_id=@root.id and b.status='approved' and strpos(lower(c.name),word)>0)
 )))))`)
}
