package httpapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

const simpleProjectParentFacetCursorVersion = 1

type simpleProjectParentFacetRequest struct {
	ProjectType string
	ViewerID    int64
	Limit       int
	Scope       string
	Selected    []string
	Cursor      *simpleProjectParentFacetCursor
}

type simpleProjectParentFacetCursor struct {
	Version int    `json:"v"`
	Scope   string `json:"s"`
	Label   string `json:"label"`
	Key     string `json:"key"`
}

type simpleProjectParentFacetItem struct {
	Key   string `json:"key"`
	Label string `json:"label"`
}

type simpleProjectParentFacetPage struct {
	Items         []simpleProjectParentFacetItem `json:"items"`
	SelectedItems []simpleProjectParentFacetItem `json:"selectedItems"`
	HasMore       bool                           `json:"hasMore"`
	NextCursor    string                         `json:"nextCursor"`
}

func parseSimpleProjectParentFacetRequest(values url.Values, projectType string, viewerID int64) (simpleProjectParentFacetRequest, error) {
	limit := 50
	if rawLimit := strings.TrimSpace(values.Get("limit")); rawLimit != "" {
		parsed, err := strconv.Atoi(rawLimit)
		if err != nil || parsed < 1 || parsed > 100 {
			return simpleProjectParentFacetRequest{}, errors.New("parent facet page size is invalid")
		}
		limit = parsed
	}
	selected, validSelected := parseCatalogList(strings.Join(values["selected"], ","), 20)
	if !validSelected {
		return simpleProjectParentFacetRequest{}, errors.New("selected parent facets are invalid")
	}
	scope := simpleProjectParentFacetScope(projectType, viewerID, limit)
	cursor, err := decodeSimpleProjectParentFacetCursor(values.Get("cursor"), scope)
	if err != nil {
		return simpleProjectParentFacetRequest{}, err
	}
	return simpleProjectParentFacetRequest{
		ProjectType: projectType,
		ViewerID:    viewerID,
		Limit:       limit,
		Scope:       scope,
		Selected:    selected,
		Cursor:      cursor,
	}, nil
}

func simpleProjectParentFacetScope(projectType string, viewerID int64, limit int) string {
	material, _ := json.Marshal(struct {
		Version     int    `json:"version"`
		ProjectType string `json:"projectType"`
		ViewerID    int64  `json:"viewerId"`
		Limit       int    `json:"limit"`
	}{simpleProjectParentFacetCursorVersion, projectType, viewerID, limit})
	digest := sha256.Sum256(material)
	return hex.EncodeToString(digest[:16])
}

func encodeSimpleProjectParentFacetCursor(cursor simpleProjectParentFacetCursor) string {
	raw, _ := json.Marshal(cursor)
	return base64.RawURLEncoding.EncodeToString(raw)
}

func decodeSimpleProjectParentFacetCursor(raw, scope string) (*simpleProjectParentFacetCursor, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	if len(raw) > 4096 {
		return nil, errors.New("parent facet cursor is invalid")
	}
	decoded, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return nil, errors.New("parent facet cursor is invalid")
	}
	decoder := json.NewDecoder(bytes.NewReader(decoded))
	decoder.DisallowUnknownFields()
	var cursor simpleProjectParentFacetCursor
	if err = decoder.Decode(&cursor); err != nil {
		return nil, errors.New("parent facet cursor is invalid")
	}
	if ensureJSONEOF(decoder) != nil ||
		cursor.Version != simpleProjectParentFacetCursorVersion || cursor.Scope != scope ||
		strings.TrimSpace(cursor.Label) == "" || strings.TrimSpace(cursor.Key) == "" {
		return nil, errors.New("parent facet cursor is invalid")
	}
	return &cursor, nil
}

func simpleParentKeySQL(alias string) string {
	value := alias + `.target_type||':'||coalesce(nullif(parent_mod.slug,''),nullif(parent_pack.slug,''),nullif(parent_project.slug,''),` + alias + `.raw_identifier)`
	return `(case when octet_length(` + value + `)<=80 and strpos(` + value + `,',')=0 then ` + value + ` else 'ref:'||encode(sha256(convert_to(` + value + `,'UTF8')),'hex') end)`
}

// At write time project.review_status='approved' or project.submitted_by=$2
// becomes the public audience or one private audience. Compare each option
// with at most one competing label, including on direct selected-key lookup.
const simpleProjectParentFacetOptionsSQL = `with options as not materialized (
 select o.facet_key,o.facet_label from parent_facet_options o
 where o.project_type=$1 and o.audience in (0,$2::bigint)
 and not exists(select from parent_facet_options b where b.project_type=o.project_type
 and b.facet_key=o.facet_key and b.audience=case when o.audience=0 then $2 else 0 end
 and (not b.resolved,b.facet_label,b.audience)<(not o.resolved,o.facet_label,o.audience))
), page as (
 select * from options where ($3='' or (lower(facet_label),facet_key)>(lower($3),$4))
 order by lower(facet_label),facet_key limit $5
), results as (
 select false selected,* from page union all select true,* from options where facet_key=any($6::text[])
)
select selected,facet_key,facet_label from results order by selected,lower(facet_label),facet_key`

func simpleProjectParentFacetPageSQL(request simpleProjectParentFacetRequest) (string, []any) {
	var label, key string
	if request.Cursor != nil {
		label, key = request.Cursor.Label, request.Cursor.Key
	}
	return simpleProjectParentFacetOptionsSQL, []any{request.ProjectType, request.ViewerID, label, key, request.Limit + 1, request.Selected}
}

func (s *Server) simpleProjectParentFacets(w http.ResponseWriter, r *http.Request) {
	projectType := normalizeSimpleProjectType(r.PathValue("projectType"))
	if projectType == "" {
		writeError(w, http.StatusNotFound, "project type not found")
		return
	}
	claims := currentClaims(r)
	request, err := parseSimpleProjectParentFacetRequest(r.URL.Query(), projectType, claims.Subject)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	page, err := s.loadSimpleProjectParentFacetPage(r.Context(), request)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load parent project facets")
		return
	}
	setPrivateProjectHeaders(w)
	writeJSON(w, http.StatusOK, page)
}

func setPrivateProjectHeaders(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Add("Vary", "Authorization")
	w.Header().Add("Vary", "Cookie")
}

func (s *Server) loadSimpleProjectParentFacetPage(ctx context.Context, request simpleProjectParentFacetRequest) (simpleProjectParentFacetPage, error) {
	query, arguments := simpleProjectParentFacetPageSQL(request)
	rows, err := s.db.Query(ctx, query, arguments...)
	if err != nil {
		return simpleProjectParentFacetPage{}, err
	}
	selected := []simpleProjectParentFacetItem{}
	items := make([]simpleProjectParentFacetItem, 0, request.Limit+1)
	for rows.Next() {
		var item simpleProjectParentFacetItem
		var chosen bool
		if err = rows.Scan(&chosen, &item.Key, &item.Label); err != nil {
			rows.Close()
			return simpleProjectParentFacetPage{}, err
		}
		if chosen {
			selected = append(selected, item)
		} else {
			items = append(items, item)
		}
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return simpleProjectParentFacetPage{}, err
	}
	hasMore := len(items) > request.Limit
	if hasMore {
		items = items[:request.Limit]
	}
	page := simpleProjectParentFacetPage{Items: items, SelectedItems: selected, HasMore: hasMore}
	if hasMore {
		last := items[len(items)-1]
		page.NextCursor = encodeSimpleProjectParentFacetCursor(simpleProjectParentFacetCursor{
			Version: simpleProjectParentFacetCursorVersion,
			Scope:   request.Scope,
			Label:   last.Label,
			Key:     last.Key,
		})
	}
	return page, nil
}
