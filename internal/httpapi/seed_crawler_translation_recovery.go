package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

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
	rows, err := worker.server.db.Query(ctx, `with due as (select id from seed_crawler_candidates
		where drafted_at is not null and translation_source is not null and project_type=any($1::text[])
			and translation_retry_at<=now() order by translation_retry_at,id limit $2 for update skip locked)
		update seed_crawler_candidates c set translation_retry_at=now()+interval '15 minutes'
		from due where c.id=due.id returning c.id`, cfg.ProjectTypes, cfg.BatchSize)
	if err != nil {
		return err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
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
		if _, saveErr := worker.server.db.Exec(ctx, `update seed_crawler_candidates set last_error=$2,
			translation_retry_at=now()+interval '5 minutes' where id=$1 and translation_source is not null`, id, truncateRunes(err.Error(), 1000)); saveErr != nil {
			return errors.Join(err, saveErr)
		}
	}
	return nil
}

func (worker *SeedCrawlerWorker) repairLegacySeedDraft(ctx context.Context, id int64, actor security.Claims, budget int64) error {
	var draftID, projectType string
	var raw []byte
	var submitted bool
	var requestID *int64
	err := worker.server.db.QueryRow(ctx, `select d.public_id,c.project_type,d.payload,d.submitted_at is not null,d.change_request_id
		from seed_crawler_candidates c join user_drafts d on d.draft_key='seed-crawler:'||c.external_project_id
		where c.id=$1 and c.translation_source is not null and d.kind='seed_crawler_import' and d.user_id=$2
		  and (d.submitted_at is not null)=(c.status='submitted') and (d.submitted_at is not null or d.expires_at>now())
		order by (d.submitted_at is null) desc,d.updated_at desc,d.id desc limit 1`, id, actor.Subject).
		Scan(&draftID, &projectType, &raw, &submitted, &requestID)
	if errors.Is(err, pgx.ErrNoRows) {
		return worker.finishMissingLegacySeedDraft(ctx, id, actor)
	}
	if err != nil {
		return err
	}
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
	translations, err := worker.translateSeedDraft(ctx, id, raw, budget)
	if err != nil {
		return err
	}
	var added bool
	for _, result := range translations {
		if _, ok := result.(map[string]string); ok {
			added = true
			break
		}
	}
	tx, err := worker.server.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err = authorizeSeedDraftStageTx(ctx, tx, actor.Subject); err != nil {
		return err
	}
	var open bool
	if err = tx.QueryRow(ctx, `select translation_source is not null from seed_crawler_candidates where id=$1 for update`, id).Scan(&open); err != nil || !open {
		return err
	}
	message := ""
	if added {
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
				message = "Original project revision changed; recovered translations retained for manual review."
			} else {
				if _, err = authorizeAutomationProject(ctx, tx, actor.Subject, publicID, false, false); err != nil {
					return err
				}
				var snapshot []byte
				if err = tx.QueryRow(ctx, `select jsonb_set(snapshot,'{localizations}',$2) from content_revisions where id=$1`, baseRevision, data.Localizations).Scan(&snapshot); err != nil {
					return err
				}
				_, err = createContentRevisionTx(ctx, tx, createContentRevisionParams{EntityType: projectType, EntityID: entityID,
					AggregateType: aggregate, AggregateKey: publicID, BaseRevision: &baseRevision, Snapshot: snapshot,
					ActorID: actor.Subject, Source: "seed_crawler_import", Status: "pending", Reason: "Complete previously interrupted seed translations",
					Metadata: map[string]any{"seedCandidateId": id}})
				if err != nil {
					return err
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
	return completeLegacySeedRecovery(ctx, tx, id, "Original seed draft or its approved review is unavailable.")
}

func completeLegacySeedRecovery(ctx context.Context, tx pgx.Tx, id int64, message string) error {
	if _, err := tx.Exec(ctx, `update seed_crawler_candidates set translation_source=null,translation_retry_at='infinity',
		last_error=$2 where id=$1 and translation_source is not null`, id, message); err != nil {
		return fmt.Errorf("finish seed translation recovery: %w", err)
	}
	return tx.Commit(ctx)
}
