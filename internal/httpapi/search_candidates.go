package httpapi

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"time"

	"mcmods-cn-backend/internal/flight"

	"mcmods-cn-backend/internal/searchindex"
)

const maximumVisibilitySearchCandidates = 5000
const searchChunkSize = 250

// Only raw ranking is shared. Permissions, counts and business filters always
// come from the current database, even on a cache hit.
type searchCandidateChunk struct {
	ids     []int64
	found   int
	expires time.Time
}

type searchCandidateCache struct {
	mu      sync.Mutex
	entries map[[32]byte]searchCandidateChunk
	group   flight.Group
}

func (s *Server) candidateChunk(ctx context.Context, r searchindex.SearchRequest, generation string) (searchCandidateChunk, bool) {
	keyJSON, err := json.Marshal(struct {
		Generation string
		Request    searchindex.SearchRequest
	}{generation, r})
	if err != nil {
		return searchCandidateChunk{}, false
	}
	key := sha256.Sum256(keyJSON)
	if s.search.KindUnavailable(r.Collection) {
		return searchCandidateChunk{}, false
	}
	c := &s.searchCandidates
	value, err := c.group.Do(ctx, string(key[:]), 1500*time.Millisecond, func(ctx context.Context) (any, error) {
		c.mu.Lock()
		old, ok := c.entries[key]
		c.mu.Unlock()
		if ok && time.Now().Before(old.expires) {
			return old, nil
		}
		result, err := s.search.Search(ctx, r)
		if err != nil {
			return nil, err
		}
		if result.Found < 0 || len(result.IDs) != min(searchChunkSize, max(0, result.Found-(r.Page-1)*searchChunkSize)) {
			return nil, errors.New("inconsistent search page")
		}
		chunk := searchCandidateChunk{result.IDs, result.Found, time.Now().Add(5 * time.Second)}
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.entries == nil {
			c.entries = make(map[[32]byte]searchCandidateChunk)
		}
		if len(c.entries) >= 128 {
			var oldest [32]byte
			var expiry time.Time
			for k, v := range c.entries {
				if expiry.IsZero() || v.expires.Before(expiry) {
					oldest, expiry = k, v.expires
				}
			}
			delete(c.entries, oldest)
		}
		c.entries[key] = chunk
		return chunk, nil
	})
	chunk, ok := value.(searchCandidateChunk)
	return chunk, ok && err == nil
}

// The callback may stop after a lookahead row. An unstable index or exhausted
// work budget triggers SQL fallback instead of publishing a truncated total.
func (s *Server) walkSearchCandidates(ctx context.Context, r searchindex.SearchRequest, visit func([]int64) (bool, error)) (complete, ok bool) {
	if s.db == nil {
		return false, false
	}
	var generation string
	if err := s.db.QueryRow(ctx, `select coalesce((select collection_name from search_index_state where collection_kind=$1),'')`, r.Collection).Scan(&generation); err != nil {
		return false, false
	}
	seen := map[int64]bool{}
	expected := -1
	for page := 1; page <= maximumVisibilitySearchCandidates/searchChunkSize; page++ {
		r.Page, r.PerPage = page, searchChunkSize
		chunk, ok := s.candidateChunk(ctx, r, generation)
		if !ok || expected >= 0 && expected != chunk.found {
			return false, false
		}
		expected = chunk.found
		for _, id := range chunk.ids {
			if id <= 0 || seen[id] {
				return false, false
			}
			seen[id] = true
		}
		stop, err := visit(chunk.ids)
		if err != nil {
			return false, false
		}
		if len(seen) == expected {
			return true, true
		}
		if stop {
			return false, true
		}
		if expected > maximumVisibilitySearchCandidates {
			return false, false
		}
	}
	return false, false
}

func (s *Server) boundedSearchCandidateIDs(ctx context.Context, r searchindex.SearchRequest) ([]int64, bool) {
	ids := []int64{}
	_, ok := s.walkSearchCandidates(ctx, r, func(block []int64) (bool, error) { ids = append(ids, block...); return false, nil })
	if !ok {
		return nil, false
	}
	return ids, true
}

type liveIndexFilters struct {
	kind, resourceKind, namespace, category, version, loader string
	viewer                                                   int64
	exact                                                    bool
}

func (s *Server) recheckCandidates(ctx context.Context, ids []int64, f liveIndexFilters) ([]int64, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	var query string
	args := []any{ids}
	switch f.kind {
	case "resource":
		query = `select entity.id from catalog_entities entity join game_resources resource on resource.entity_id=entity.id
 where entity.id=any($1::bigint[]) and ($2='' or resource.kind_code=$2) and ($3='' or resource.namespace=$3) and ` + visibleResourceSQL("entity")
		args = append(args, f.resourceKind, f.namespace)
	case "mod", "modpack":
		query = strings.ReplaceAll(`select p.id from @kinds p where p.id=any($1::bigint[]) and (p.review_status='approved' or p.submitted_by=$2)
 and ($3='' or exists(select from @kind_tags t where t.@kind_id=p.id and t.tag=$3))
 and (($4='' and $5='') or exists(select from @kind_loader_compatibilities c where c.@kind_id=p.id and ($4='' or c.minecraft_version=$4) and ($5='' or lower(c.loader)=lower($5))))`, "@kind", f.kind)
		args = append(args, f.viewer, f.category, f.version, f.loader)
	case "plugin", "map", "resource_pack", "shader_pack", "datapack", "addon":
		query = `select id from simple_projects where id=any($1::bigint[]) and (review_status='approved' or submitted_by=$2) and project_type=$3
 and ($4='' or categories @> array[$4]::text[]) and ($5='' or minecraft_versions @> array[$5]::text[]) and ($6='' or loaders @> array[$6]::text[])`
		args = append(args, f.viewer, f.kind, f.category, f.version, f.loader)
	default:
		return nil, errors.New("unsupported search kind")
	}
	var ordered []int64
	err := s.db.QueryRow(ctx, `select array(select hit.id from unnest($1::bigint[]) with ordinality hit(id,pos) join (`+query+`) live using(id) order by hit.pos)`, args...).Scan(&ordered)
	return ordered, err
}

func (s *Server) currentVisibleIndexPage(ctx context.Context, r searchindex.SearchRequest, f liveIndexFilters, limit, offset int) indexedSearchPage {
	ctx, cancel := context.WithTimeout(ctx, 1800*time.Millisecond)
	defer cancel()
	ordered := []int64{}
	var all []int64
	complete, ok := s.walkSearchCandidates(ctx, r, func(ids []int64) (bool, error) {
		if f.exact {
			all = append(all, ids...)
			return false, nil
		}
		current, err := s.recheckCandidates(ctx, ids, f)
		ordered = append(ordered, current...)
		return !f.exact && len(ordered) > offset+limit, err
	})
	if !ok {
		return indexedSearchPage{}
	}
	if f.exact {
		if !complete {
			return indexedSearchPage{}
		}
		var err error
		ordered, err = s.recheckCandidates(ctx, all, f)
		if err != nil {
			return indexedSearchPage{}
		}
	}
	total := len(ordered)
	start := min(offset, total)
	end := min(start+limit, total)
	hasMore := end < total
	if !complete {
		total = -1
	}
	return indexedSearchPage{IDs: ordered[start:end], Total: total, HasMore: hasMore, Used: true}
}
