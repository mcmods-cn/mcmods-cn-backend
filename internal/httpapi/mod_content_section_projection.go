package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"mcmods-cn-backend/internal/database"
)

type contentSectionMeta struct {
	ID, VersionID                                                                                                                                 int64
	PublicID, VersionPublicID, VersionLabel, TemplatePublicID, TemplateCode, TemplateKey, ParentID, SystemKey, DefaultLocale, DisplayMode, Status string
	Builtin                                                                                                                                       bool
	Depth                                                                                                                                         int
	Ordinal                                                                                                                                       int
	RevisionID                                                                                                                                    *string
	Generation                                                                                                                                    int64
	Localizations                                                                                                                                 json.RawMessage
}

const contentSectionColumns = `section.id,section.version_id,section.public_id,version.public_id,version.label,
 template.public_id,template.code,template.builtin,template.i18n_key,coalesce(parent.public_id,''),section.system_key,section.default_locale,
 section.display_mode,section.ordinal,section.status,revision.public_id,section.layout_generation`
const contentSectionNames = `coalesce((select jsonb_agg(jsonb_build_object('locale',names.locale,'name',names.name,
 'summary',names.description,'contentMarkdown','') order by names.locale) from (
 select distinct on (locale) locale,name,description from (
 select locale,name,description,0 priority from mod_content_section_localizations where section_id=section.id and btrim(name)<>''
 union all select locale,name,description,1 from mod_content_template_localizations where template_id=section.template_id and btrim(name)<>''
  ) options order by locale,priority) names),
 jsonb_build_array(jsonb_build_object('locale','en-US','name',initcap(replace(template.code,'_',' ')),'summary','','contentMarkdown','')))`
const contentSectionFrom = ` from mod_content_sections section
 join mod_content_versions version on version.id=section.version_id
 join mod_content_templates template on template.id=section.template_id
 left join mod_content_sections parent on parent.id=section.parent_id
 left join content_revisions revision on revision.id=section.published_revision_id `

func (m *contentSectionMeta) targets(extra ...any) []any {
	return append([]any{&m.ID, &m.VersionID, &m.PublicID, &m.VersionPublicID, &m.VersionLabel, &m.TemplatePublicID, &m.TemplateCode, &m.Builtin, &m.TemplateKey, &m.ParentID, &m.SystemKey, &m.DefaultLocale, &m.DisplayMode, &m.Ordinal, &m.Status, &m.RevisionID, &m.Generation, &m.Localizations}, extra...)
}
func (s *Server) readSectionMeta(ctx context.Context, modID int64, id string, root bool) (m contentSectionMeta, err error) {
	err = s.db.QueryRow(ctx, "select "+contentSectionColumns+","+contentSectionNames+`,(with recursive ancestors(id,parent_id) as (
 select section.id,section.parent_id union select p.id,p.parent_id from mod_content_sections p
 join ancestors a on a.parent_id=p.id where p.mod_id=section.mod_id and p.version_id=section.version_id
 ) select count(*)-1 from ancestors)`+contentSectionFrom+`where section.mod_id=$1 and section.public_id=$2 and (not $3 or section.parent_id is null)
 and section.status='active' and version.status='active'`, modID, id, root).Scan(m.targets(&m.Depth)...)
	return
}
func (m contentSectionMeta) cursorRevision() string {
	base := ""
	if m.RevisionID != nil {
		base = *m.RevisionID
	}
	return base + "@" + strconv.FormatInt(m.Generation, 10)
}
func (m contentSectionMeta) response(count int, locales ...string) map[string]any {
	locs, name := m.resolvedNames(locales)
	return map[string]any{"code": m.TemplateCode, "displayName": name, "publicId": m.PublicID, "versionPublicId": m.VersionPublicID, "templatePublicId": m.TemplatePublicID,
		"templateCode": m.TemplateCode, "templateBuiltin": m.Builtin, "templateI18nKey": m.TemplateKey, "parentPublicId": m.ParentID, "parentId": m.ParentID, "depth": m.Depth,
		"systemKey": m.SystemKey, "defaultLocale": m.DefaultLocale, "displayMode": m.DisplayMode, "ordinal": m.Ordinal, "status": m.Status,
		"publishedRevisionId": m.RevisionID, "layoutGeneration": m.Generation, "localizations": locs, "resourceCount": count}
}

// Accumulate leaves first. A cycle is a corrupt tree, never return partial counts.
func rollupSectionCounts(items []map[string]any) bool {
	byID := make(map[string]map[string]any, len(items))
	children := map[string]int{}
	for _, m := range items {
		byID[m["publicId"].(string)] = m
		children[m["parentPublicId"].(string)]++
		m["subtreeCount"] = m["directCount"]
	}
	leaves := make([]string, 0, len(items))
	for id := range byID {
		if children[id] == 0 {
			leaves = append(leaves, id)
		}
	}
	for i := 0; i < len(leaves); i++ {
		m := byID[leaves[i]]
		m["resourceCount"] = m["subtreeCount"]
		pid := m["parentPublicId"].(string)
		if parent := byID[pid]; parent != nil {
			parent["subtreeCount"] = parent["subtreeCount"].(int) + m["subtreeCount"].(int)
			children[pid]--
			if children[pid] == 0 {
				leaves = append(leaves, pid)
			}
		}
	}
	if len(leaves) != len(items) {
		return false
	}
	// Reverse the leaf order so every parent is known before its children.
	for i := len(leaves) - 1; i >= 0; i-- {
		item := byID[leaves[i]]
		item["depth"] = 0
		if parent := byID[item["parentPublicId"].(string)]; parent != nil {
			item["depth"] = parent["depth"].(int) + 1
		}
	}
	return true
}

func validSectionSearch(q string) bool {
	n := utf8.RuneCountInString(q)
	return n == 0 || n <= 100 && (n >= 3 || strings.IndexFunc(q, func(r rune) bool { return unicode.Is(unicode.Han, r) }) >= 0)
}

// alias and param are fixed SQL fragments supplied by the two callers.
func sectionSearch(alias, param string) string {
	return strings.NewReplacer("@entry", alias, "@q", param).Replace(`(@q='' or
 (length(@q)>=3 and @entry.search_document@@websearch_to_tsquery('simple',@q)) or
 (length(@q)<3 and (
 exists(select from game_resources g where g.entity_id=@entry.resource_id and @q in (g.canonical_id,g.resource_path))
 or exists(select from game_resource_aliases a where a.resource_id=@entry.resource_id and a.alias_id=@q)
 or exists(select from mod_resource_version_detail_localizations l join mod_resource_version_details d using(version_id,resource_id)
 where l.version_id=@entry.version_id and l.resource_id=@entry.resource_id and d.status='active' and l.name=@q)
 or exists(select from resource_import_snapshots snap join catalog_import_revisions r on r.id=snap.revision_id
 where snap.resource_id=@entry.resource_id and r.target_version_id=@entry.version_id and r.is_active and r.status in ('ready','partial')
 and exists(select from jsonb_each_text(snap.names) n where n.value=@q))
 )))`)
}

// The editor loads one category's complete translations by categoryId. Summary
// pages never read descriptions and remain independent of the resource cursor.
func (s *Server) addCategoryPage(w http.ResponseWriter, r *http.Request, data map[string]any, modID int64, m contentSectionMeta, mode string, locales []string, first bool) bool {
	q := r.URL.Query()
	limit := boundedLimit(q.Get("categoryLimit"), 50, 100)
	id := strings.ToLower(strings.TrimSpace(q.Get("categoryId")))
	scope := modContentSectionCursorScope(modID, m.ID, m.VersionID, m.cursorRevision(), strings.Join(locales, ","), limit, mode+"-categories")
	c, err := decodeModContentSectionCursor(q.Get("categoryCursor"), scope)
	if err != nil || id != "" && c != nil {
		writeAPIError(w, 400, "MOD_CONTENT_CATEGORY_CURSOR_INVALID", "invalid category cursor", 0, nil)
		return false
	}
	items := make([]map[string]any, 0, limit)
	data["categories"] = items
	data["categoryLimit"] = limit
	data["categoryHasMore"] = false
	data["nextCategoryCursor"] = ""
	if !first && c == nil && id == "" {
		return true
	}
	after := []int64{}
	if c != nil {
		after = c.SortPath
	}
	rows, err := s.db.Query(r.Context(), `with recursive subtree as (
 select id,array[]::bigint[] sort_path from mod_content_sections where id=$1 and mod_id=$2 and status='active'
 union all select child.id,parent.sort_path||array[child.ordinal::bigint,child.id] from mod_content_sections child join subtree parent on child.parent_id=parent.id
 where child.status='active' and child.mod_id=$2 and child.version_id=$7
 ), page as materialized (
 select t.* from subtree t join mod_content_sections s using(id)
 where t.sort_path>$3::bigint[] and ($4='' or s.public_id=$4) order by t.sort_path limit $5
 )
 select `+contentSectionColumns+`,case when $4<>'' then `+contentSectionNames+` else
 coalesce((select jsonb_build_array(jsonb_build_object('locale',l.locale,'name',left(l.name,256),'summary','','contentMarkdown',''))
 from mod_content_section_localizations l where l.section_id=section.id and btrim(l.name)<>''
 order by array_position($6::text[],replace(lower(l.locale),'_','-')) nulls last,(l.locale=section.default_locale) desc,l.locale limit 1),'[]'::jsonb) end,
 (select count(*)::int from mod_content_section_resources p join catalog_entities e on e.id=p.resource_id and e.status='active' and e.archived_at is null where p.section_id=section.id),page.sort_path
 `+contentSectionFrom+`join page on page.id=section.id order by page.sort_path`, m.ID, modID, after, id, limit+1, locales, m.VersionID)
	if err != nil {
		writeError(w, 500, "failed to read content categories")
		return false
	}
	defer rows.Close()
	var last modContentSectionPageCursor
	for rows.Next() {
		var child contentSectionMeta
		var count int
		var path []int64
		if err = rows.Scan(child.targets(&count, &path)...); err != nil {
			writeError(w, 500, "failed to decode content categories")
			return false
		}
		if len(items) == limit {
			data["categoryHasMore"] = true
			data["nextCategoryCursor"] = encodeModContentSectionCursor(last)
			continue
		}
		last = modContentSectionPageCursor{Version: modContentSectionCursorVersion, Scope: scope, SortPath: path, ResourceID: child.ID}
		child.Depth = m.Depth + len(path)/2 // each sort step stores (ordinal, internal ID)
		item := child.response(count, locales...)
		item["directCount"] = count
		item["translationsComplete"] = id != ""
		items = append(items, item)
	}
	if err = finishRows(rows); err != nil {
		writeError(w, 500, "failed to read content categories")
		return false
	}
	if id != "" && len(items) == 0 {
		writeError(w, 404, "category not found in this section")
		return false
	}
	data["categories"] = items
	return true
}

func (m contentSectionMeta) resolvedNames(locales []string) (json.RawMessage, string) {
	var rows []map[string]any
	if json.Unmarshal(m.Localizations, &rows) != nil {
		return m.Localizations, ""
	}
	var defaults map[string]string
	if m.Builtin && m.ParentID == "" {
		defaults = database.BuiltinSectionTitles(m.TemplateCode)
	}
	// Older exports used initcap(template code) even for non-English locales.
	// Keep every custom label, description and nested category intact.
	legacy := strings.ReplaceAll(m.TemplateCode, "_", " ")
	names := map[string]string{}
	for _, row := range rows {
		l, _ := row["locale"].(string)
		n, _ := row["name"].(string)
		if v := defaults[l]; v != "" && (strings.TrimSpace(n) == "" || strings.EqualFold(n, legacy) || n == defaults["en-US"]) {
			n = v
			row["name"] = n
		}
		names[l] = n
	}
	for _, l := range []string{"zh-CN", "zh-TW", "en-US", "ja-JP", "fr-FR", "de-DE", "es-ES", "ru-RU"} {
		if v := defaults[l]; v != "" && names[l] == "" {
			rows = append(rows, map[string]any{"locale": l, "name": v, "summary": "", "contentMarkdown": ""})
			names[l] = v
		}
	}
	if len(defaults) > 0 {
		if raw, err := json.Marshal(rows); err == nil {
			m.Localizations = raw
		}
	}
	for _, locale := range append(append([]string{}, locales...), m.DefaultLocale, "zh-CN", "en-US") {
		if name := names[normalizeContentLocale(locale)]; name != "" {
			return m.Localizations, name
		}
	}
	if len(rows) > 0 {
		name, _ := rows[0]["name"].(string)
		return m.Localizations, name
	}
	return m.Localizations, ""
}
