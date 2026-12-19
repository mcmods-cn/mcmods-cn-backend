package httpapi

import (
	"context"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"mcmods-cn-backend/internal/searchindex"
	"mcmods-cn-backend/internal/security"
)

type indexedSearchPage struct {
	IDs   []int64
	Total int
	Used  bool
}

func (s *Server) searchProjectPage(ctx context.Context, query, projectType, category, version, loader string,
	claims security.Claims, limit, offset int) indexedSearchPage {
	if strings.TrimSpace(query) == "" || !searchPageSupported(s.search, limit, offset) {
		return indexedSearchPage{}
	}
	filters := []string{"entity_type:=" + typesenseFilterValue(projectType)}
	if category != "" {
		filters = append(filters, "categories:="+typesenseFilterValue(category))
	}
	if version != "" {
		filters = append(filters, "minecraft_versions:="+typesenseFilterValue(version))
	}
	if loader != "" {
		filters = append(filters, "loaders:="+typesenseFilterValue(loader))
	}
	return s.currentVisibleIndexPage(ctx, searchindex.SearchRequest{
		Collection: "projects", Query: query,
		QueryBy:  []string{"names", "identifiers", "slug", "public_id", "creators", "keywords", "text"},
		Infix:    []string{"fallback", "always", "always", "always", "fallback", "fallback", "off"},
		FilterBy: strings.Join(filters, " && "), SortBy: "_text_match:desc,updated_at:desc",
		Page: 1, PerPage: 250,
	}, projectType, claims.Subject, limit, offset)
}

func (s *Server) searchResourcePage(ctx context.Context, query, kindCode, namespace string, limit, offset int) indexedSearchPage {
	if strings.TrimSpace(query) == "" || !searchPageSupported(s.search, limit, offset) {
		return indexedSearchPage{}
	}
	filters := []string{}
	if kindCode != "" {
		filters = append(filters, "kind_code:="+typesenseFilterValue(kindCode))
	}
	if namespace != "" {
		filters = append(filters, "namespace:="+typesenseFilterValue(namespace))
	}
	return s.currentVisibleIndexPage(ctx, searchindex.SearchRequest{
		Collection: "resources", Query: query, QueryBy: []string{"canonical_id", "names", "public_id"},
		Infix:    []string{"always", "fallback", "always"},
		FilterBy: strings.Join(filters, " && "), SortBy: "_text_match:desc,updated_at:desc",
		Page: 1, PerPage: 250,
	}, "resource", 0, limit, offset)
}

type indexedServerPage struct {
	Hits    []searchindex.SearchHit
	HasMore bool
	Used    bool
}

func (s *Server) searchServerPage(ctx context.Context, request serverCatalogPageRequest) indexedServerPage {
	if request.Sort == catalogSortName || request.Cursor != nil && request.Cursor.Mode == serverCatalogCursorSQL {
		return indexedServerPage{}
	}
	if !searchPageSupported(s.search, request.Limit, 0) {
		return indexedServerPage{}
	}
	query := request.Query
	if strings.TrimSpace(query) == "" {
		query = "*"
	}
	result, err := s.search.Search(ctx, searchindex.SearchRequest{
		Collection: "servers", Query: query, QueryBy: []string{"name", "text", "mods", "public_id"},
		Infix: []string{"fallback", "off", "fallback", "always"}, FilterBy: serverCatalogIndexFilter(request),
		SortBy: serverCatalogIndexSort(request), Page: 1, PerPage: request.Limit + 1,
	})
	if err != nil {
		return indexedServerPage{}
	}
	hits := result.Hits
	hasMore := false
	if len(hits) > request.Limit {
		hasMore = true
		hits = hits[:request.Limit]
	}
	return indexedServerPage{Hits: hits, HasMore: hasMore, Used: true}
}

func searchPageSupported(client *searchindex.Client, limit, offset int) bool {
	return client != nil && client.Ready() && limit > 0 && offset >= 0 && offset%limit == 0
}

func typesenseFilterValue(value string) string {
	return "`" + strings.ReplaceAll(strings.TrimSpace(value), "`", "\\`") + "`"
}

// A stale index ranks candidates; it never supplies an authorization count.
// Revalidate the complete bounded match set before counting and paging. If the
// set exceeds the fixed work budget, use the existing SQL search fallback.
const maximumVisibilitySearchCandidates = 5000

func (s *Server) boundedSearchCandidateIDs(ctx context.Context, request searchindex.SearchRequest) ([]int64, bool) {
	ids := make([]int64, 0)
	seen := map[int64]bool{}
	expected := -1
	for page := 1; page <= maximumVisibilitySearchCandidates/250; page++ {
		request.Page, request.PerPage = page, 250
		result, err := s.search.Search(ctx, request)
		if err != nil || result.Found > maximumVisibilitySearchCandidates {
			return nil, false
		}
		if expected < 0 {
			expected = result.Found
		} else if expected != result.Found {
			return nil, false
		}
		for _, id := range result.IDs {
			if !seen[id] {
				ids = append(ids, id)
				seen[id] = true
			}
		}
		if len(ids) >= expected {
			break
		}
		if len(result.IDs) == 0 {
			return nil, false
		}
	}
	if len(ids) != expected {
		return nil, false
	}
	return ids, true
}

func (s *Server) currentVisibleIndexPage(ctx context.Context, request searchindex.SearchRequest, entityType string, viewerID int64, limit, offset int) indexedSearchPage {
	if s.db == nil {
		return indexedSearchPage{}
	}
	ids, ok := s.boundedSearchCandidateIDs(ctx, request)
	if !ok {
		return indexedSearchPage{}
	}
	var query string
	args := []any{ids, viewerID}
	switch entityType {
	case "mod":
		query = `select id from mods where id=any($1::bigint[]) and (review_status='approved' or submitted_by=$2)`
	case "modpack":
		query = `select id from modpacks where id=any($1::bigint[]) and (review_status='approved' or submitted_by=$2)`
	case "plugin", "map", "resource_pack", "shader_pack", "datapack", "addon":
		query = `select id from simple_projects where id=any($1::bigint[]) and (review_status='approved' or submitted_by=$2) and project_type=$3`
		args = append(args, entityType)
	case "resource":
		query = `select entity.id from catalog_entities entity where entity.id=any($1::bigint[]) and entity.status='active' and entity.archived_at is null and ` + publicCatalogEntitySQL("entity", "resource") + ` and $2::bigint>=0`
	default:
		return indexedSearchPage{}
	}
	rows, err := s.db.Query(ctx, query, args...)
	if err != nil {
		return indexedSearchPage{}
	}
	visible := map[int64]bool{}
	for rows.Next() {
		var id int64
		if err = rows.Scan(&id); err != nil {
			rows.Close()
			return indexedSearchPage{}
		}
		visible[id] = true
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return indexedSearchPage{}
	}
	ordered := make([]int64, 0, len(visible))
	for _, id := range ids {
		if visible[id] {
			ordered = append(ordered, id)
		}
	}
	total := len(ordered)
	start := min(offset, total)
	end := min(start+limit, total)
	return indexedSearchPage{IDs: ordered[start:end], Total: total, Used: true}
}

// One budget covers every catalogue and includes pool waits, count, page and
// visibility lookups. A canceled pgx operation cannot leak session settings.
var searchSQLSlots = make(chan struct{}, 4)
var searchFallbacks, searchRejected, searchTimeouts atomic.Uint64

func searchSQLBudget(w http.ResponseWriter, r *http.Request) (*http.Request, func()) {
	select {
	case searchSQLSlots <- struct{}{}:
		searchFallbacks.Add(1)
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		return r.WithContext(ctx), func() {
			if ctx.Err() == context.DeadlineExceeded {
				searchTimeouts.Add(1)
			}
			cancel()
			<-searchSQLSlots
		}
	default:
		searchRejected.Add(1)
		writeAPIError(w, 503, "search_busy", "search is temporarily busy", 1, nil)
		return r, nil
	}
}

func writeSearchError(w http.ResponseWriter, r *http.Request, message string) {
	if r.Context().Err() == context.DeadlineExceeded {
		writeAPIError(w, 503, "search_timeout", "search deadline exceeded", 1, nil)
		return
	}
	writeError(w, http.StatusInternalServerError, message)
}
