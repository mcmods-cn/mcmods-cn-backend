package httpapi

import (
	"context"
	"net/http"
	"strings"
)

type catalogSearchFilter struct {
	tag                                                              bool
	q, kind, namespace, status, bindings, canonical, registry, match string
}

func (f catalogSearchFilter) predicate(column string) string {
	switch f.match {
	case "exact":
		return "lower(" + column + ")=lower($1)"
	case "prefix":
		return "lower(" + column + `) like replace(replace(replace(lower($1),'!','!!'),'%','!%'),'_','!_')||'%' escape '!'`
	default:
		return "catalog_search_grams(" + column + ") @> catalog_search_grams($1) and strpos(lower(" + column + "),lower($1))>0"
	}
}

func (f catalogSearchFilter) candidates() string {
	if f.q == "" {
		return ""
	}
	table := "game_resources"
	if f.tag {
		table = "catalog_tags"
	}
	ids := []string{
		"select id from catalog_entities where public_id=$1",
		"select entity_id from " + table + " where " + f.predicate("canonical_id"),
		"select catalog_entity_id from content_localizations where catalog_entity_id is not null and review_status='approved' and " + f.predicate("name"),
	}
	if !f.tag {
		ids = append(ids, "select resource_id from game_resource_aliases where "+f.predicate("alias_id"),
			`select snapshot.resource_id from resource_import_snapshots snapshot join catalog_import_revisions revision on revision.id=snapshot.revision_id
 where `+f.predicate("catalog_import_names(snapshot.names)")+" and "+publicImportRevisionSQL)
	}
	return " join (" + strings.Join(ids, " union ") + ") matched_id on matched_id.id=entity.id "
}

// Materialize narrow visible keys only for explicit totals. In the normal
// path LIMIT can stop the ordered scan before hydration of names and media.
func (s *Server) catalogSearchPage(ctx context.Context, f catalogSearchFilter, limit, offset int, total bool) (indexedSearchPage, error) {
	source := `select entity.id,resource.kind_code a,resource.canonical_id b from game_resources resource join catalog_entities entity on entity.id=resource.entity_id ` + f.candidates() + `
 where entity.status=$6 and ($6<>'active' or entity.archived_at is null) and ($2='' or resource.kind_code=$2) and ($3='' or resource.namespace=$3) and ` + publicCatalogEntitySQL("entity", "resource")
	args := []any{f.q, f.kind, f.namespace, limit + 1, offset, f.status}
	if f.bindings != "" {
		source += " and "
		if f.bindings == "false" {
			source += "not "
		}
		source += "exists(select from mod_resource_version_details detail where detail.resource_id=entity.id)"
	}
	if f.tag {
		source = `select entity.id,tag.registry a,tag.canonical_id b from catalog_tags tag join catalog_entities entity on entity.id=tag.entity_id ` + f.candidates() + `
 where entity.status='active' and entity.archived_at is null and ($2='' or tag.canonical_id=$2) and ($3='' or tag.registry=$3) and ` + publicCatalogEntitySQL("entity", "tag")
		args = []any{f.q, f.canonical, f.registry, limit + 1, offset}
	}
	if f.q == "" {
		source += " and $1::text=''"
	}
	count := "-1"
	if total {
		count = "(select count(*) from matched)"
	}
	var page indexedSearchPage
	err := s.db.QueryRow(ctx, "with matched as ("+source+") select array(select id from matched order by a,b,id limit $4 offset $5),"+count, args...).Scan(&page.IDs, &page.Total)
	if err != nil {
		return page, err
	}
	page.HasMore = len(page.IDs) > limit
	if page.HasMore {
		page.IDs = page.IDs[:limit]
	} else if offset == 0 || len(page.IDs) > 0 {
		page.Total = offset + len(page.IDs)
	}
	return page, nil
}

func writeCatalogSearchPage(w http.ResponseWriter, items []map[string]any, page indexedSearchPage, limit, offset int) {
	result := map[string]any{"items": items, "limit": limit, "offset": offset, "hasMore": page.HasMore}
	if page.Total >= 0 {
		result["total"] = page.Total
	}
	writeJSON(w, 200, result)
}
