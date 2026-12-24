package httpapi

import (
	"encoding/json"
	"errors"
	"github.com/jackc/pgx/v5"
	"net/http"
	"reflect"
	"slices"
)

func (s *Server) seedRunDetail(w http.ResponseWriter, r *http.Request) {
	var result json.RawMessage
	err := s.db.QueryRow(r.Context(), `select jsonb_build_object('id',public_id,'status',status,'dryRun',dry_run,'stats',stats,'preview',preview,'typeResults',type_results,'lastError',last_error)
 from seed_crawler_runs where public_id=$1`, r.PathValue("id")).Scan(&result)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, 404, "爬虫任务不存在")
		return
	}
	if err != nil {
		writeError(w, 500, "读取爬虫任务失败")
		return
	}
	writeBoundedCatalogJSON(w, result)
}

type seedReview struct {
	State     string          `json:"state"`
	Baseline  *int64          `json:"baselineRevision"`
	Current   *int64          `json:"currentRevision"`
	Locales   []string        `json:"locales"`
	Diff      json.RawMessage `json:"diff,omitempty"`
	CanSubmit bool            `json:"canSubmit"`
}

func (s *Server) loadSeedReview(r *http.Request, item *seedCrawlerCandidateDetailResponse) error {
	locale := r.URL.Query().Get("reviewLocale")
	var v seedReview
	err := s.db.QueryRow(r.Context(), `select c.review_state,c.review_baseline,cur.id,
 array(select jsonb_object_keys(coalesce(c.generated_translations,'{}')) order by 1),
 case when c.review_state='revision_changed' and c.generated_translations ? $2 then jsonb_build_object(
 'locale',$2::text,'proposed',c.generated_translations->$2::text,
 'baselineSource',(select l from jsonb_array_elements(c.review_snapshot->'localizations') l where l->>'locale'=c.generated_source_locale limit 1),
 'currentSource',(select l from jsonb_array_elements(cur.snapshot->'localizations') l where l->>'locale'=c.generated_source_locale limit 1),
 'current',(select l from jsonb_array_elements(cur.snapshot->'localizations') l where l->>'locale'=$2 limit 1)) end
 from seed_crawler_candidates c left join user_drafts d on d.public_id=c.bound_draft_id
 left join change_requests cr on cr.id=d.change_request_id and cr.submitted_by=d.user_id
 left join mods m on c.project_type='mod' and m.id=cr.entity_id
 left join simple_projects p on p.project_type=c.project_type and p.id=cr.entity_id
 left join content_revisions cur on cur.id=coalesce(m.published_revision_id,p.published_revision_id)
 where c.external_project_id=$1 and c.review_state<>''`, item.ExternalProjectID, locale).Scan(&v.State, &v.Baseline, &v.Current, &v.Locales, &v.Diff)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	v.CanSubmit = v.State == "revision_changed" && v.Current != nil && claimsAllow(currentClaims(r), "seed_crawler.run")
	item.Review = &v
	return nil
}

// A reviewer can propose a single missing locale against the exact snapshot
// they inspected. Authorization, source equality and the publication checks
// apply again even if the review dialog has been open for a long time.
func (s *Server) reviewSeedTranslation(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var q struct {
		Current  int64 `json:"currentRevision"`
		Baseline int64 `json:"baselineRevision"`
	}
	locale := r.PathValue("locale")
	if decodeJSON(r, &q) != nil || q.Current <= 0 || q.Baseline <= 0 || !slices.Contains(supportedContentLocaleList(), locale) {
		writeError(w, 400, "复核版本或语言不正确")
		return
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		writeError(w, 503, "复核暂不可用")
		return
	}
	defer tx.Rollback(ctx)
	actor, ok := requireCurrentWriteActor(w, r, tx)
	if !ok {
		return
	}
	if !claimsAllow(actor, "seed_crawler.run") {
		writeError(w, 403, "缺少复核权限")
		return
	}
	var id, bot, entity int64
	var draft, kind, aggregate, publicID string
	var original, current []byte
	var proposed map[string]string
	conflict := func() {
		writeAPIError(w, 409, "SEED_REVIEW_CHANGED", "项目版本、原文或译文已变化，请刷新后复核", 0, nil)
	}
	err = tx.QueryRow(ctx, `select c.id,d.user_id,c.bound_draft_id,c.project_type,cr.aggregate_type,cr.aggregate_key,cr.entity_id,c.review_snapshot,c.generated_translations->$2::text
 from seed_crawler_candidates c join user_drafts d on d.public_id=c.bound_draft_id and d.kind='seed_crawler_import'
 join change_requests cr on cr.id=d.change_request_id and cr.submitted_by=d.user_id and cr.status='approved' and cr.entity_type=c.project_type
 where c.external_project_id=$1 and c.review_state='revision_changed' and c.review_baseline=$3 and cr.proposed_revision_id=$3 and c.generated_translations ? $2 for update of c,d`, r.PathValue("id"), locale, q.Baseline).Scan(&id, &bot, &draft, &kind, &aggregate, &publicID, &entity, &original, &proposed)
	if errors.Is(err, pgx.ErrNoRows) {
		conflict()
		return
	}
	if err != nil {
		writeError(w, 500, "读取复核数据失败")
		return
	}
	target, err := lockProjectRevisionTargetTx(ctx, tx, aggregate, entity)
	if err != nil || target.publicID != publicID || target.projectType != kind || target.reviewStatus != "approved" || !sameRevision(target.publishedRevisionID, &q.Current) {
		conflict()
		return
	}
	if _, err = authorizeAutomationProject(ctx, tx, bot, publicID, false, false); err != nil {
		writeError(w, 403, "项目授权已变更")
		return
	}
	if err = tx.QueryRow(ctx, `select snapshot from content_revisions where id=$1`, q.Current).Scan(&current); err != nil {
		conflict()
		return
	}
	source, fields, err := seedDraftTranslationSource(original)
	now, currentFields, currentErr := seedDraftTranslationSource(current)
	if err != nil || currentErr != nil || source != now || !reflect.DeepEqual(fields, currentFields) || source == locale {
		conflict()
		return
	}
	var exists bool
	if err = tx.QueryRow(ctx, `select exists(select from jsonb_array_elements($1::jsonb->'localizations') l where l->>'locale'=$2)
 or ($3='mod' and exists(select from content_localizations where subject_type='mod' and subject_id=$4 and locale=$2))`, current, locale, kind, entity).Scan(&exists); err != nil || exists {
		conflict()
		return
	}
	localized, err := applySeedDraftTranslations(kind, current, map[string]any{locale: proposed})
	if err != nil {
		conflict()
		return
	}
	var snapshot []byte
	if err = tx.QueryRow(ctx, `select jsonb_set($1::jsonb,'{localizations}',$2::jsonb->'localizations')`, current, localized).Scan(&snapshot); err != nil {
		writeError(w, 500, "合并译文失败")
		return
	}
	created, err := createContentRevisionTx(ctx, tx, createContentRevisionParams{EntityType: kind, EntityID: entity, AggregateType: aggregate, AggregateKey: publicID, BaseRevision: &q.Current, Snapshot: snapshot, ActorID: bot, Source: "seed_crawler_import", Status: "pending", Reason: "Review recovered seed translation", Metadata: map[string]any{"seedCandidateId": id, "reviewedBy": actor.Subject, "locale": locale}})
	if errors.Is(err, errReviewInProgress) {
		conflict()
		return
	}
	if err == nil && kind == "mod" {
		err = recordSeedTranslationsTx(ctx, tx, created.RevisionID, id, draft, locale)
	}
	if err == nil {
		_, err = tx.Exec(ctx, `update seed_crawler_candidates set generated_translations=generated_translations-$2::text,
 review_state=case when generated_translations-$2::text='{}' then 'submitted' else review_state end where id=$1`, id, locale)
	}
	if err == nil {
		err = recordAdminOperation(r, tx, "seed_crawler.review", publicID, 202, map[string]any{"locale": locale, "revision": created.RevisionID})
	}
	if err != nil || tx.Commit(ctx) != nil {
		writeError(w, 500, "提交复核失败")
		return
	}
	writeJSON(w, 202, map[string]any{"revisionId": created.RevisionID, "status": "pending"})
}
