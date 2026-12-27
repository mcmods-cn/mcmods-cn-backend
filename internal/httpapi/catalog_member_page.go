package httpapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/jackc/pgx/v5"
)

type catalogKeyCursor struct {
	Scope string `json:"scope"`
	First int64  `json:"first"`
	ID    int64  `json:"id"`
}

func catalogPageKey(r *http.Request, scope ...any) (catalogKeyCursor, error) {
	key := sha256Hex(catalogJSON(scope))
	raw := r.URL.Query().Get("cursor")
	if raw == "" {
		return catalogKeyCursor{Scope: key}, nil
	}
	var c catalogKeyCursor
	invalid := errors.New("invalid catalog cursor")
	if len(raw) > 512 {
		return c, invalid
	}
	data, err := base64.RawURLEncoding.Strict().DecodeString(raw)
	if err != nil {
		return c, invalid
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&c) != nil || ensureJSONEOF(decoder) != nil || c.Scope != key || c.First < 0 || c.ID <= 0 || encodeTimeCursor(c) != raw {
		return c, invalid
	}
	return c, nil
}

// Import fallback is decided for the whole tag, never from an empty page.
func tagMemberKeysSQL() string {
	return `with manual as (
 select m.ordinal,m.resource_id,null::text revision_id from catalog_tag_members m join catalog_entities e on e.id=m.resource_id
 where m.tag_id=$1 and ` + visibleResourceSQL("e") + `),
 members as (
 select * from manual union all
 (select distinct on(m.resource_id) m.ordinal,m.resource_id,t.revision_id
 from tag_import_snapshots t join catalog_import_revisions revision on revision.id=t.revision_id
 join tag_import_members m on m.tag_snapshot_id=t.id join catalog_entities e on e.id=m.resource_id
 where $2 and not exists(select from manual) and t.tag_id=$1 and ` + publicImportRevisionSQL + ` and ` + visibleResourceSQL("e") + `
 order by m.resource_id,m.ordinal,t.revision_id)) `
}

type tagMemberPage struct {
	items []map[string]any
	count int
	next  string
}

func (s *Server) tagMembersPage(ctx context.Context, id int64, primary, secondary string, fallback bool, cursor catalogKeyCursor, limit int) (tagMemberPage, error) {
	var page tagMemberPage
	rows, err := s.db.Query(ctx, tagMemberKeysSQL()+`, page as materialized (
 select * from members where (ordinal,resource_id)>($3::bigint,$4::bigint) order by ordinal,resource_id limit $5)
 select e.id,e.public_id,r.kind_code,r.canonical_id,r.namespace,coalesce(i.registry,''),m.ordinal,e.default_locale,
 (select public_id from oss_files where id=d.icon_file_id and status='active' and scan_status in ('clean','trusted_generated')),
 coalesce(i.revision_id,''),coalesce(i.icon_path,''),coalesce(i.slug,''),
 coalesce((select jsonb_object_agg(locale,name) from content_localizations where catalog_entity_id=e.id and review_status='approved' and name<>''),i.names,'{}'::jsonb),
 m.revision_id is not null,(select count(*) from members)
 from page m join game_resources r on r.entity_id=m.resource_id join catalog_entities e on e.id=r.entity_id
 left join catalog_resource_definitions d on d.resource_id=e.id
 left join lateral(select s.registry,s.names,s.revision_id,s.icon_path,mod.slug from resource_import_snapshots s
 join catalog_import_revisions revision on revision.id=s.revision_id join mods mod on mod.id=revision.mod_id
 where s.resource_id=e.id and `+publicImportRevisionSQL+`
 order by (s.revision_id=m.revision_id) desc,(s.icon_path<>'') desc,coalesce(revision.activated_at,revision.created_at) desc,s.id desc limit 1)i on true
 order by m.ordinal,m.resource_id`, id, fallback, cursor.First, cursor.ID, limit+1)
	if err != nil {
		return page, err
	}
	page.items, err = collectCatalogTagMembers(rows, primary, secondary, &page.count)
	if err != nil {
		return page, err
	}
	if len(page.items) > limit {
		page.items = page.items[:limit]
		last := page.items[limit-1]
		cursor.First = int64(last["ordinal"].(int))
		cursor.ID = last["_entityID"].(int64)
		page.next = encodeTimeCursor(cursor)
	}
	for _, m := range page.items {
		delete(m, "_entityID")
	}
	err = s.decorateVersionRows(ctx, page.items, primary, secondary, true)
	return page, err
}

// Reserve half the envelope for localizations and other fields and allow up
// to 32 bytes per compact, quoted public ID including its separator.
const maxEditableTagMembers = int(maxJSONRequestBodyBytes / 2 / 32)

var errTagEditLimit = fmt.Errorf("%w: tag exceeds editable membership limit", errCatalogEditorInvalid)

func tagEditIDs(ctx context.Context, db interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}, id int64, fallback bool) ([]string, error) {
	rows, err := db.Query(ctx, tagMemberKeysSQL()+`select e.public_id from members m join catalog_entities e on e.id=m.resource_id order by m.ordinal,m.resource_id limit $3`, id, fallback, maxEditableTagMembers+1)
	if err != nil {
		return nil, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, err
	}
	if len(ids) > maxEditableTagMembers {
		return nil, errTagEditLimit
	}
	if ids == nil {
		ids = []string{}
	}
	return ids, nil
}

func tagMembersBaseline(public string, ids []string) string {
	return sha256Hex(catalogJSON([]any{public, ids}))
}

func (s *Server) catalogTagEditMembers(w http.ResponseWriter, r *http.Request) {
	e, err := s.catalogEditorEntityByPublicID(r.Context(), r.PathValue("publicId"), "tag")
	if errors.Is(err, errCatalogEditorNotFound) {
		writeError(w, 404, "tag not found")
		return
	}
	if err != nil {
		writeError(w, 500, "failed to read tag")
		return
	}
	if !s.requirePublicCatalogEntity(w, r, e) {
		return
	}
	ids, err := tagEditIDs(r.Context(), s.db, e.ID, e.PublishedRevisionID == nil)
	if errors.Is(err, errTagEditLimit) {
		writeAPIError(w, 422, "TAG_EDIT_LIMIT", "tag is too large for whole-set editing", 0, map[string]any{"maxMembers": maxEditableTagMembers})
		return
	}
	if err != nil {
		writeError(w, 500, "failed to read tag members")
		return
	}
	writeJSON(w, 200, map[string]any{"maxMembers": maxEditableTagMembers, "memberResourcePublicIds": ids, "membersBaseline": tagMembersBaseline(e.PublicID, ids)})
}

func (s *Server) catalogResourceVersions(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("publicId")
	e, err := s.catalogEditorEntityByPublicID(r.Context(), id, "resource")
	if errors.Is(err, errCatalogEditorNotFound) {
		writeError(w, 404, "resource not found")
		return
	}
	if err != nil {
		writeError(w, 500, "failed to read resource")
		return
	}
	if !s.requirePublicCatalogEntity(w, r, e) {
		return
	}
	item := map[string]any{"publicId": id}
	primary, secondary := s.catalogRequestedLocales(r)
	if err = s.decorateResourceVersionRows(r.Context(), []map[string]any{item}, primary, secondary); err != nil {
		writeError(w, 500, "failed to read resource versions")
		return
	}
	writeJSON(w, 200, item)
}
