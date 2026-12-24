package httpapi

import (
	"encoding/json"
	"net/http"
	"strings"
)

// The picker only needs public identities and reviewed display names. It has
// no dependency on recipe counts, templates, render assets or catalysts.
func (s *Server) recipeTypeOptions(w http.ResponseWriter, r *http.Request) {
	args := r.URL.Query()
	q := strings.TrimSpace(args.Get("q"))
	canonical := strings.TrimSpace(args.Get("canonicalId"))
	id := strings.TrimSpace(args.Get("publicId"))
	limit := boundedLimit(args.Get("limit"), 24, 60)
	primary, secondary := requestedContentLocales(r)
	cur, err := catalogPageKey(r, "recipe-options", primary, secondary, q, canonical, id, limit)
	if err != nil || len(q) > 512 || len(canonical) > 512 || (id != "" && !validCatalogPublicID(id)) || args.Has("offset") {
		writeError(w, 400, "invalid recipe option query")
		return
	}
	rows, err := s.db.Query(r.Context(), `with `+latestGlobalExportScopeCTE+latestRecipeTitlesCTE+`
        select recipe_type.entity_id,entity.public_id,recipe_type.canonical_id,display.names
        from recipe_types recipe_type join catalog_entities entity on entity.id=recipe_type.entity_id
        left join imported on imported.recipe_type_id=recipe_type.entity_id
        `+publicRecipeTypeNameProjectionSQL+`
        where recipe_type.entity_id>$1 and entity.status='active' and entity.archived_at is null
        and `+publicCatalogEntitySQL("entity", "recipe_type")+`
        and ($2='' or entity.public_id=$2) and ($3='' or recipe_type.canonical_id=$3)
        and ($4='' or recipe_type.canonical_id ilike '%'||$4||'%'
            or exists(select 1 from jsonb_each_text(display.names) term where term.value ilike '%'||$4||'%'))
        order by recipe_type.entity_id limit $5`, cur.ID, id, canonical, q, limit+1)
	if err != nil {
		writeError(w, 500, "recipe options unavailable")
		return
	}
	defer rows.Close()
	items := make([]map[string]any, 0, limit)
	next := ""
	for rows.Next() {
		if len(items) == limit {
			next = encodeTimeCursor(cur)
			break
		}
		var publicID, name string
		var names []byte
		if err = rows.Scan(&cur.ID, &publicID, &name, &names); err != nil {
			writeError(w, 500, "recipe options unavailable")
			return
		}
		items = append(items, map[string]any{"publicId": publicID, "canonicalId": name, "names": json.RawMessage(names)})
	}
	if rows.Err() != nil {
		writeError(w, 500, "recipe options unavailable")
		return
	}
	writeJSON(w, 200, map[string]any{"items": items, "hasMore": next != "", "nextCursor": next})
}
