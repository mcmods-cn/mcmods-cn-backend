package httpapi

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/jackc/pgx/v5"
)

// These six aggregates require the global content grant, including when a
// localization belongs to a project with a delegated reviewer.
func (s *Server) catalogRevisionPreview(w http.ResponseWriter, r *http.Request, id string) {
	w.Header().Set("Cache-Control", "private, no-store")
	if !canReviewAllContent(currentClaims(r)) {
		writeError(w, 403, "permission denied")
		return
	}
	var aggregate, key, kind string
	var proposed, base, localized []byte
	var baseID, published *int64
	err := s.db.QueryRow(r.Context(), `select v.aggregate_type,v.aggregate_key,v.entity_type,
    v.snapshot,q.base_revision_id,prior.snapshot,
    case when v.aggregate_type='catalog_localization' then loc.published_revision_id else e.published_revision_id end,
    case when loc.subject_id is not null then jsonb_build_object('subjectPublicId',v.snapshot->>'subjectPublicId',
        'subjectType',loc.subject_type,'locale',loc.locale,'name',loc.name,'summary',loc.summary,
        'contentMarkdown',loc.content_markdown,'editable',loc.editable,'sourceLocale',loc.source_locale,'provenance',loc.provenance) end
    from content_revisions v join change_requests q on q.proposed_revision_id=v.id and q.status='pending'
      and (q.entity_type,q.entity_id,q.aggregate_type,q.aggregate_key)=(v.entity_type,v.entity_id,v.aggregate_type,v.aggregate_key)
      and q.base_revision_id is not distinct from v.base_revision_id
    left join content_revisions prior on prior.id=q.base_revision_id
      and (prior.entity_type,prior.entity_id,prior.aggregate_type,prior.aggregate_key)=(v.entity_type,v.entity_id,v.aggregate_type,v.aggregate_key)
    left join catalog_entities e on e.id=v.entity_id and e.entity_type=v.entity_type and e.public_id=v.aggregate_key
    left join content_localizations loc on v.aggregate_type='catalog_localization' and loc.subject_type=v.entity_type
      and loc.subject_id=v.entity_id and loc.locale=v.snapshot->>'locale' and loc.review_status='approved'
    where v.public_id=$1 and (v.aggregate_type='catalog_localization' or
      (e.id is not null and v.aggregate_type in ('catalog_editor_resource','catalog_editor_tag','catalog_editor_recipe_type',
         'catalog_editor_recipe_template','catalog_editor_recipe')))`, id).Scan(&aggregate, &key, &kind, &proposed, &baseID, &base, &published, &localized)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, 404, "pending proposal not found")
		return
	}
	if err != nil {
		writeError(w, 503, "proposal unavailable")
		return
	}
	if !sameRevision(baseID, published) {
		writeError(w, 409, "proposal baseline changed")
		return
	}
	var before, after any
	target := key
	invalid := func() { writeError(w, 409, "proposal target or snapshot changed") }
	if aggregate == catalogAggregateLocalization {
		var change catalogLocalizationSnapshot
		if json.Unmarshal(proposed, &change) != nil || change.SubjectType != kind || !validCatalogPublicID(change.SubjectPublicID) || change.Locale == "" ||
			contentLocalizationAggregateKey(change.SubjectPublicID, kind, change.Locale) != key {
			invalid()
			return
		}
		target = change.SubjectPublicID
		after = change
		if len(localized) > 0 {
			before = json.RawMessage(localized)
		}
	} else {
		decode := func(raw []byte) (catalogEditorSnapshot, bool) {
			var data catalogEditorSnapshot
			ok := json.Unmarshal(raw, &data) == nil && data.Kind == kind && data.PublicID == key && catalogAggregateForKind(kind) == aggregate
			data.AllowForeignFiles = false
			return data, ok
		}
		change, ok := decode(proposed)
		if !ok {
			invalid()
			return
		}
		after = change
		if baseID != nil {
			prev, ok := decode(base)
			if !ok {
				invalid()
				return
			}
			before = prev
		}
	}
	writeJSON(w, 200, map[string]any{"id": id, "aggregateType": aggregate, "targetId": target, "status": "pending", "before": before, "after": after})
}
