package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"

	"github.com/jackc/pgx/v5"

	"mcmods-cn-backend/internal/security"
)

// Before results were persisted per language, a partially translated candidate
// could already have an editable draft or a published project. The migration
// flags only candidates with evidence of actual translation work.
func (worker *SeedCrawlerWorker) recoverLegacySeedTranslations(ctx context.Context, actor security.Claims, cfg seedCrawlerRuntimeConfig, stats map[string]int) error {
	if cfg.AIDailyTokenBudget <= 0 {
		return nil
	}
	var ids []int64
	err := worker.withOwnedRun(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `with due as (select id from seed_crawler_candidates
		where drafted_at is not null and translation_source is not null and project_type=any($1::text[])
			and translation_retry_at<=now() order by translation_retry_at,id limit $2 for update skip locked)
		update seed_crawler_candidates c set translation_retry_at=now()+interval '15 minutes'
		from due where c.id=due.id returning c.id`, cfg.ProjectTypes, cfg.BatchSize)
		if err != nil {
			return err
		}
		ids, err = pgx.CollectRows(rows, pgx.RowTo[int64])
		return err
	})
	if err != nil {
		return err
	}
	for _, id := range ids {
		if err = worker.repairLegacySeedDraft(ctx, id, actor, cfg.AIDailyTokenBudget); err == nil {
			continue
		}
		if errors.Is(err, errSeedCrawlerLeaseOwnershipLost) {
			return err
		}
		stats["failed"]++
		if saveErr := worker.withOwnedRun(ctx, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `update seed_crawler_candidates set last_error=$2,
			translation_retry_at=`+seedNextLanguageSQL+` where id=$1 and translation_source is not null`, id, truncateRunes(err.Error(), 1000))
			return err
		}); saveErr != nil {
			return errors.Join(err, saveErr)
		}
	}
	return nil
}

func (worker *SeedCrawlerWorker) repairLegacySeedDraft(ctx context.Context, id int64, actor security.Claims, budget int64) error {
	var draftID, projectType string
	var original []byte
	var raw []byte
	var submitted bool
	var requestID *int64
	err := worker.server.db.QueryRow(ctx, `select d.public_id,c.project_type,d.payload,c.translation_source,d.submitted_at is not null,d.change_request_id
		from seed_crawler_candidates c join user_drafts d on d.public_id=c.bound_draft_id and d.draft_key='seed-crawler:'||c.external_project_id
		where c.id=$1 and c.translation_source is not null and d.kind='seed_crawler_import' and d.user_id=$2
		  and (d.submitted_at is not null)=(c.status='submitted') and (d.submitted_at is not null or d.expires_at>now())
		`, id, actor.Subject).
		Scan(&draftID, &projectType, &raw, &original, &submitted, &requestID)
	if errors.Is(err, pgx.ErrNoRows) {
		return worker.finishMissingLegacySeedDraft(ctx, id, actor)
	}
	if err != nil {
		return err
	}
	draftSnapshot := raw
	var publicID, aggregate, status string
	var entityID, baseRevision int64
	if submitted {
		if requestID == nil {
			return errors.New("submitted seed draft has no review record")
		}
		if err = worker.server.db.QueryRow(ctx, `select req.aggregate_key,req.aggregate_type,req.entity_id,req.proposed_revision_id,req.status,rev.snapshot
			from change_requests req join content_revisions rev on rev.id=req.proposed_revision_id
			where req.id=$1 and req.entity_type=$2 and req.submitted_by=$3`, requestID, projectType, actor.Subject).
			Scan(&publicID, &aggregate, &entityID, &baseRevision, &status, &raw); err != nil {
			return err
		}
		if status == "pending" {
			return errReviewInProgress
		}
		if status != "approved" {
			return worker.finishMissingLegacySeedDraft(ctx, id, actor)
		}
		if _, err = authorizeAutomationProject(ctx, worker.server.db, actor.Subject, publicID, false, false); err != nil {
			return err
		}
	}
	originalLocale, originalItems, err := seedDraftTranslationSource(original)
	if err != nil {
		return err
	}
	currentLocale, currentItems, err := seedDraftTranslationSource(raw)
	if err != nil {
		return err
	}
	if originalLocale != currentLocale || !reflect.DeepEqual(originalItems, currentItems) {
		return worker.finishMissingLegacySeedDraft(ctx, id, actor)
	}
	sourceFields := make(map[string]string, len(originalItems))
	for _, item := range originalItems {
		sourceFields[item["key"]] = item["text"]
	}
	ctx = context.WithValue(ctx, seedRecoveryBindingKey{}, seedRecoveryBinding{draftID: draftID, original: original, draftSnapshot: draftSnapshot, revision: baseRevision, entityID: entityID, aggregate: aggregate, projectType: projectType, sourceLocale: originalLocale, sourceFields: sourceFields})
	translations, err := worker.translateSeedDraft(ctx, id, raw, budget)
	if err != nil {
		return err
	}
	generated := generatedSeedTranslations(translations)
	tx, err := worker.server.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err = authorizeSeedDraftStageTx(ctx, tx, actor.Subject); err != nil {
		return err
	}
	var open bool
	if err = tx.QueryRow(ctx, `select translation_source=$2::jsonb and bound_draft_id=$3 from seed_crawler_candidates where id=$1 for update`, id, original, draftID).Scan(&open); err != nil || !open {
		return err
	}
	message := ""
	if len(generated) > 0 {
		if _, err = tx.Exec(ctx, `update seed_crawler_candidates set generated_source_locale=$2,generated_translations=coalesce(generated_translations,'{}'::jsonb)||$3::jsonb where id=$1`, id, originalLocale, generated); err != nil {
			return err
		}
		localized, err := applySeedDraftTranslations(projectType, raw, translations)
		if err != nil {
			return err
		}
		var data struct {
			Localizations json.RawMessage `json:"localizations"`
		}
		if err = json.Unmarshal(localized, &data); err != nil {
			return err
		}
		if !submitted {
			cmd, err := tx.Exec(ctx, `update user_drafts set payload=jsonb_set(payload,'{localizations}',$4),updated_at=now()
				where public_id=$1 and user_id=$2 and payload=$3::jsonb and submitted_at is null and expires_at>now()`,
				draftID, actor.Subject, raw, data.Localizations)
			if err != nil {
				return err
			}
			if cmd.RowsAffected() != 1 {
				return errors.New("seed draft changed during translation; retry using its current text")
			}
		} else {
			target, err := lockProjectRevisionTargetTx(ctx, tx, aggregate, entityID)
			if err != nil {
				return err
			}
			if target.publicID != publicID || target.projectType != projectType || !sameRevision(target.publishedRevisionID, &baseRevision) || target.reviewStatus != "approved" {
				if _, err = tx.Exec(ctx, `update seed_crawler_candidates set review_state='revision_changed',review_baseline=$2,review_snapshot=$3 where id=$1`, id, baseRevision, raw); err != nil {
					return err
				}
				message = "Original project revision changed; recovered translations retained for manual review."
			} else {
				if _, err = authorizeAutomationProject(ctx, tx, actor.Subject, publicID, false, false); err != nil {
					return err
				}
				var snapshot []byte
				if err = tx.QueryRow(ctx, `select jsonb_set(snapshot,'{localizations}',$2) from content_revisions where id=$1`, baseRevision, data.Localizations).Scan(&snapshot); err != nil {
					return err
				}
				created, err := createContentRevisionTx(ctx, tx, createContentRevisionParams{EntityType: projectType, EntityID: entityID,
					AggregateType: aggregate, AggregateKey: publicID, BaseRevision: &baseRevision, Snapshot: snapshot,
					ActorID: actor.Subject, Source: "seed_crawler_import", Status: "pending", Reason: "Complete previously interrupted seed translations",
					Metadata: map[string]any{"seedCandidateId": id}})
				if err != nil {
					return err
				}
				if projectType == "mod" {
					if err = recordSeedTranslationsTx(ctx, tx, created.RevisionID, id, draftID); err != nil {
						return err
					}
				}
			}
		}
	}
	return completeLegacySeedRecovery(ctx, tx, id, message)
}

func (worker *SeedCrawlerWorker) finishMissingLegacySeedDraft(ctx context.Context, id int64, actor security.Claims) error {
	tx, err := worker.server.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err = authorizeSeedDraftStageTx(ctx, tx, actor.Subject); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `update seed_crawler_candidates set review_state='binding_required',translation_retry_at='infinity',
 last_error='Original seed draft or its approved review is unavailable.' where id=$1 and translation_source is not null`, id); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

type seedRecoveryBindingKey struct{}
type seedRecoveryBinding struct {
	draftID, aggregate, projectType, sourceLocale string
	sourceFields                                  map[string]string
	original, draftSnapshot                       []byte
	revision, entityID                            int64
}

func verifySeedSourceForSpendTx(ctx context.Context, tx pgx.Tx, candidateID, actorID int64, locale string) error {
	lease, _ := ctx.Value(seedCrawlerRunLeaseContextKey{}).(seedCrawlerRunLease)
	var found bool
	binding, legacy := ctx.Value(seedRecoveryBindingKey{}).(seedRecoveryBinding)
	if !legacy {
		err := tx.QueryRow(ctx, `select coalesce(processing_day=current_date and processing_run_id=$2 and processing_owner=$3,false) from seed_crawler_candidates
		where id=$1 and drafted_at is null for share`, candidateID, lease.ID, lease.Owner).Scan(&found)
		if errors.Is(err, pgx.ErrNoRows) || err == nil && !found {
			return errSeedCrawlerLeaseOwnershipLost
		}
		return err
	}
	err := tx.QueryRow(ctx, `select true from seed_crawler_candidates c join user_drafts d on d.public_id=c.bound_draft_id
		where c.id=$1 and d.public_id=$2 and c.translation_source=$3::jsonb and d.payload=$4::jsonb and d.user_id=$5
		and d.kind='seed_crawler_import' and (d.submitted_at is not null or d.expires_at>clock_timestamp()) for share of c,d`,
		candidateID, binding.draftID, binding.original, binding.draftSnapshot, actorID).Scan(&found)
	if errors.Is(err, pgx.ErrNoRows) {
		return errAIExecutionPolicy
	}
	if err != nil {
		return err
	}
	if binding.revision != 0 {
		target, err := lockProjectRevisionTargetTx(ctx, tx, binding.aggregate, binding.entityID)
		if err != nil {
			return err
		}
		if target.reviewStatus != "approved" || !sameRevision(target.publishedRevisionID, &binding.revision) {
			return errAIExecutionPolicy
		}
		if binding.projectType == "mod" {
			var matches bool
			err = tx.QueryRow(ctx, `select name=$3 and summary=$4 and content_markdown=$5 and review_status='approved' and not exists(
				select 1 from content_localizations target where target.subject_type='mod' and target.subject_id=$1 and target.locale=$6)
				from content_localizations where subject_type='mod' and subject_id=$1 and locale=$2 for share`, binding.entityID, binding.sourceLocale,
				binding.sourceFields["name"], binding.sourceFields["summary"], binding.sourceFields["bodyMarkdown"], locale).Scan(&matches)
			if errors.Is(err, pgx.ErrNoRows) || err == nil && !matches {
				return errAIExecutionPolicy
			}
			if err != nil {
				return err
			}
		}
		_, err = authorizeAutomationProject(ctx, tx, actorID, target.publicID, false, false)
		return err
	}
	return nil
}

func generatedSeedTranslations(translations map[string]any) map[string]map[string]string {
	generated := map[string]map[string]string{}
	for locale, value := range translations {
		if translated, ok := value.(map[string]string); ok {
			generated[locale] = translated
		}
	}
	return generated
}

func recordSeedTranslationsTx(ctx context.Context, tx pgx.Tx, revisionID, candidateID int64, draftID string, locales ...string) error {
	_, err := tx.Exec(ctx, `insert into seed_translation_receipts(revision_id,locale,candidate_id,source_locale,source_hash,attempt,translated)
			select $1,t.locale,c.id,c.generated_source_locale,t.source_hash,t.attempts,t.translation_result from seed_crawler_candidates c
			join seed_crawler_translation_tasks t on t.candidate_id=c.id and t.status='completed' and t.translation_result=c.generated_translations->t.locale
			where c.id=$2 and c.bound_draft_id=$3 and c.generated_source_locale<>t.locale and t.source_hash<>'' and ($4::text[] is null or t.locale=any($4)) on conflict do nothing`, revisionID, candidateID, draftID, locales)
	return err
}

var errSeedTranslationSourceChanged = errors.New("seed translation source has changed")

// Recovery proposes only missing translations. Independent human edits made after
// the proposal must survive approval even when the parent revision is unchanged.
func publishRecoveredModTranslationsTx(ctx context.Context, tx pgx.Tx, modID, revisionID, actorID int64, snapshot createModRequest) error {
	for _, source := range snapshot.Localizations {
		if source.Locale != snapshot.DefaultLocale {
			continue
		}
		var current bool
		err := tx.QueryRow(ctx, `select name=$3 and summary=$4 and content_markdown=$5 and review_status='approved'
     from content_localizations where subject_type='mod' and subject_id=$1 and locale=$2 for share`, modID, source.Locale, source.Name, source.Summary, source.ContentMarkdown).Scan(&current)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && !current) {
			return errSeedTranslationSourceChanged
		}
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `insert into content_localizations(subject_type,subject_id,locale,name,summary,content_markdown,provenance,source_locale,revision_no,editable,review_status,published_revision_id,updated_by)
   select 'mod',$1,r.locale,r.translated->>'name',coalesce(r.translated->>'summary',''),coalesce(r.translated->>'bodyMarkdown',''),'ai',r.source_locale,1,true,'approved',$2,$3
   from seed_translation_receipts r where r.revision_id=$2 and r.source_locale=$4 order by r.locale
   on conflict(subject_type,subject_id,locale) do nothing`, modID, revisionID, actorID, source.Locale)
		return err
	}
	return errSeedTranslationSourceChanged
}

func markPublishedSeedTranslationsTx(ctx context.Context, tx pgx.Tx, modID, revisionID int64) error {
	_, err := tx.Exec(ctx, `update content_localizations l set provenance='ai',source_locale=r.source_locale
		from seed_translation_receipts r where r.revision_id=$2 and l.published_revision_id=r.revision_id
		and l.subject_type='mod' and l.subject_id=$1 and l.locale=r.locale and l.revision_no=1 and l.provenance='human'
		and l.name=r.translated->>'name' and l.summary=coalesce(r.translated->>'summary','') and l.content_markdown=coalesce(r.translated->>'bodyMarkdown','')`, modID, revisionID)
	return err
}

func completeLegacySeedRecovery(ctx context.Context, tx pgx.Tx, id int64, message string) error {
	if _, err := tx.Exec(ctx, `update seed_crawler_candidates set translation_source=null,translation_retry_at='infinity',
		last_error=$2 where id=$1 and translation_source is not null`, id, message); err != nil {
		return fmt.Errorf("finish seed translation recovery: %w", err)
	}
	return tx.Commit(ctx)
}
