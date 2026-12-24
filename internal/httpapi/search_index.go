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
	IDs     []int64
	Total   int
	HasMore bool
	Used    bool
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
	}, liveIndexFilters{kind: projectType, viewer: claims.Subject, category: category, version: version, loader: loader, exact: true}, limit, offset)
}

func (s *Server) searchResourcePage(ctx context.Context, query, kindCode, namespace string, limit, offset int, includeTotal ...bool) indexedSearchPage {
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
	}, liveIndexFilters{kind: "resource", resourceKind: kindCode, namespace: namespace, exact: len(includeTotal) == 0 || includeTotal[0]}, limit, offset)
}

type indexedServerPage struct {
	Items   []minecraftServerListItem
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
	page := indexedServerPage{Used: true, Items: []minecraftServerListItem{}}
	if s.db == nil {
		return indexedServerPage{}
	}
	chunk := request.Limit + 1
	seen := map[int64]bool{}
	for scanned := 0; scanned < maximumVisibilitySearchCandidates; scanned += chunk {
		result, err := s.search.Search(ctx, searchindex.SearchRequest{
			Collection: "servers", Query: query, QueryBy: []string{"name", "text", "mods", "public_id"},
			Infix: []string{"fallback", "off", "fallback", "always"}, FilterBy: serverCatalogIndexFilter(request), SortBy: serverCatalogIndexSort(request), Page: 1, PerPage: chunk})
		if err != nil {
			return indexedServerPage{}
		}
		if len(result.Hits) == 0 {
			return page
		}
		ids := make([]int64, 0, len(result.Hits))
		byID := map[int64]searchindex.SearchHit{}
		for _, hit := range result.Hits {
			if seen[hit.InternalID] {
				return indexedServerPage{}
			}
			seen[hit.InternalID] = true
			ids = append(ids, hit.InternalID)
			byID[hit.InternalID] = hit
		}
		rows, _, err := s.loadServerPage(ctx, request, ids)
		if err != nil {
			return indexedServerPage{}
		}
		for _, row := range rows {
			if len(page.Items) == request.Limit {
				page.HasMore = true
				return page
			}
			page.Items = append(page.Items, row.Item)
			page.Hits = append(page.Hits, byID[row.InternalID])
		}
		if len(result.Hits) < chunk || len(result.Hits) >= result.Found {
			return page
		}
		request.Cursor, err = decodeServerCatalogPageCursor(serverCatalogNextCursor(request, result.Hits[len(result.Hits)-1]), request)
		if err != nil {
			return indexedServerPage{}
		}
	}
	return indexedServerPage{}
}

func searchPageSupported(client *searchindex.Client, limit, offset int) bool {
	return client != nil && client.Ready() && limit > 0 && offset >= 0 && offset%limit == 0
}

func typesenseFilterValue(value string) string {
	return "`" + strings.ReplaceAll(strings.TrimSpace(value), "`", "\\`") + "`"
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
