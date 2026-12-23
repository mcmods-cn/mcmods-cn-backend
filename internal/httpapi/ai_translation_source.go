package httpapi

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/jackc/pgx/v5"

	"mcmods-cn-backend/internal/security"
)

func translationSourceFields(raw []byte, keys ...string) (map[string]string, error) {
	var source map[string]any
	if err := json.Unmarshal(raw, &source); err != nil {
		return nil, err
	}
	fields, err := strictTranslationItemsToMap(source, stringSet(keys...))
	if err != nil || len(fields) != len(keys) {
		return nil, errAIExecutionPolicy
	}
	return fields, nil
}

func verifyClaimedTranslationSourceTx(ctx context.Context, tx pgx.Tx, actor security.Claims, prepared preparedAITask) error {
	switch prepared.taskType {
	case aiTaskNotificationTranslation:
		return verifyNotificationTranslationSourceTx(ctx, tx, actor.Subject, prepared.rawPayload)
	case aiTaskContentTranslation:
		scope, err := decodeAITaskContentScope(prepared.rawPayload)
		if err != nil {
			return err
		}
		if scope == "community_post" {
			source, err := decodeCommunityPostTranslationTaskPayload(prepared.rawPayload)
			if err != nil {
				return err
			}
			return lockCommunityTranslationSourceTx(ctx, tx, source, prepared.rawPayload)
		}
		source, err := decodeContentTranslationTaskPayload(prepared.rawPayload)
		if err != nil {
			return err
		}
		if _, _, err = loadEditableContentSubjectTx(ctx, tx, source.PublicID); err != nil {
			if errors.Is(err, pgx.ErrNoRows) || errors.Is(err, errCatalogEditorNotFound) {
				return errAIExecutionPolicy
			}
			return err
		}
		entityType, err := verifyCatalogTranslationVisibilityTx(ctx, tx, actor, source)
		if err != nil {
			return err
		}
		fields, err := translationSourceFields(prepared.rawPayload, "name", "summary", "contentMarkdown")
		if err != nil {
			return err
		}
		var matches bool
		err = tx.QueryRow(ctx, `select revision_no=$4 and name=$5 and summary=$6 and content_markdown=$7
			from content_localizations where subject_id=$1 and subject_type=$2 and locale=$3 and review_status='approved'
			for share`, source.EntityID, entityType, source.SourceLocale, source.SourceRevisionNo,
			fields["name"], fields["summary"], fields["contentMarkdown"]).Scan(&matches)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && !matches) {
			return errAIExecutionPolicy
		}
		if err != nil {
			return err
		}
		_, err = lockTranslationTargetTx(ctx, tx, source, entityType)
		return err
	default:
		return nil // UI and permission labels are supplied by the authorized enqueuer.
	}
}

func verifyCatalogTranslationVisibilityTx(ctx context.Context, tx pgx.Tx, actor security.Claims, source contentTranslationTaskPayload) (string, error) {
	if _, _, err := loadEditableContentSubjectTx(ctx, tx, source.PublicID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) || errors.Is(err, errCatalogEditorNotFound) {
			return "", errAIExecutionPolicy
		}
		return "", err
	}
	if _, err := tx.Exec(ctx, `select locale from content_localizations where subject_id=$1 and subject_type=(select entity_type from public_routes where public_id=$2) and locale=any($3) order by locale for update`, source.EntityID, source.PublicID, []string{source.SourceLocale, source.TargetLocale}); err != nil {
		return "", err
	}
	entity, err := loadVisibleLocalizationSubject(ctx, tx, source.PublicID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", errAIExecutionPolicy
	}
	if err != nil {
		return "", err
	}
	if entity.EntityID != source.EntityID || (source.EntityType != "" && entity.EntityType != source.EntityType) ||
		(entity.EntityType == "resource" && !claimsAllow(actor, "global_resource.view")) {
		return "", errAIExecutionPolicy
	}
	return entity.EntityType, nil
}

// Use the original task identity and frozen source for both supplier admission and approval.
// Lock the task before the subject, source and target rows.
func verifyPendingCatalogTranslationTx(ctx context.Context, tx pgx.Tx, snapshot catalogLocalizationSnapshot) error {
	var task preparedAITask
	var status string
	var actorID, reserved int64
	err := tx.QueryRow(ctx, `select task_type,payload,status,coalesce(created_by,0),case when quota_channel='user' then greatest(quota_reserved_tokens,1) else 0 end from ai_tasks
        where ($1::text is not null and task_uid=$1 or $1::text is null and id=$2) and ($2::bigint is null or id=$2) for share`,
		snapshot.AITaskPublicID, snapshot.AITaskID).Scan(&task.taskType, &task.rawPayload, &status, &actorID, &reserved)
	if errors.Is(err, pgx.ErrNoRows) {
		return errAIExecutionPolicy
	}
	if err != nil {
		return err
	}
	if status != "completed" || task.taskType != aiTaskContentTranslation {
		return errAIExecutionPolicy
	}
	source, err := decodeContentTranslationTaskPayload(task.rawPayload)
	if err != nil {
		return err
	}
	if source.EntityID != snapshot.EntityID || source.TargetLocale != snapshot.Locale || source.SourceLocale != snapshot.SourceLocale || source.SourceRevisionNo != snapshot.SourceRevisionNo ||
		(snapshot.SubjectPublicID != "" && source.PublicID != snapshot.SubjectPublicID) || (source.EntityType != "" && source.EntityType != snapshot.SubjectType) {
		return errAIExecutionPolicy
	}
	actor, err := authorizeAIRequesterTx(ctx, tx, actorID, task.taskType, reserved)
	if err != nil {
		return err
	}
	return verifyClaimedTranslationSourceTx(ctx, tx, actor, task)
}
