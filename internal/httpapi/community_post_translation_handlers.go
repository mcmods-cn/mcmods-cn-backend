package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
)

func (s *Server) requestCommunityPostTranslation(w http.ResponseWriter, r *http.Request) {
	claims := currentClaims(r)
	publicID := strings.ToLower(strings.TrimSpace(r.PathValue("id")))
	var request struct {
		TargetLocale string `json:"targetLocale"`
	}
	if decodeJSON(r, &request) != nil {
		writeError(w, http.StatusBadRequest, "invalid translation request")
		return
	}
	targetLocale := normalizeContentLocale(request.TargetLocale)
	if !validContentLocaleTag(targetLocale) {
		writeError(w, http.StatusBadRequest, "invalid target locale")
		return
	}
	var postID, revisionID int64
	var sourceLocale, title, body string
	err := s.db.QueryRow(r.Context(), `select id,published_revision_id,source_locale,title,body_markdown from community_posts
		where public_id=$1 and status='active' and review_status='approved'`, publicID).Scan(&postID, &revisionID, &sourceLocale, &title, &body)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusBadRequest, "translation request is invalid")
		return
	}
	if err != nil {
		logCommunityPostDataFailure("translation_source", publicID, err)
		writeError(w, http.StatusInternalServerError, "failed to load translation source")
		return
	}
	if targetLocale == sourceLocale {
		writeError(w, http.StatusBadRequest, "translation request is invalid")
		return
	}
	cfg, err := readAIConfigFromSettings(r.Context(), s.db, s.cfg.SettingsEncryptionKey, s.cfg.SettingsEncryptionKeyPrevious)
	if err != nil {
		writeAIConfigUnavailable(w)
		return
	}
	hash := glossaryFingerprint(cfg.Translation.Glossary)
	var cachedTitle, cachedBody string
	err = s.db.QueryRow(r.Context(), `select tr.title,tr.body_markdown from community_post_translations tr
		join community_posts post on post.id=tr.post_id and post.published_revision_id=tr.source_revision_id
		where tr.post_id=$1 and tr.locale=$2 and tr.source_revision_id=$3 and tr.glossary_hash=$4 and post.status='active' and post.review_status='approved'`, postID, targetLocale, revisionID, hash).Scan(&cachedTitle, &cachedBody)
	if err == nil {
		skipRequestActivity(r) // Cached translation creates no new task.
		writeJSON(w, http.StatusOK, map[string]any{"cached": true, "translation": map[string]string{"title": cachedTitle, "bodyMarkdown": cachedBody}})
		return
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		logCommunityPostDataFailure("translation_cache", publicID, err)
		writeError(w, http.StatusInternalServerError, "failed to load cached translation")
		return
	}
	limit := int64(claimsNumericPermissionValue(claims, "user.ai.daily_token_limit"))
	if limit <= 0 {
		writeError(w, http.StatusForbidden, "no daily AI token allowance is available")
		return
	}
	task, err := s.enqueueCommunityPostTranslation(r.Context(), publicID, postID, revisionID, sourceLocale, targetLocale, title, body, claims.Subject, limit, cfg, r)
	if errors.Is(err, errCommunityTranslationSourceChanged) {
		writeAPIError(w, http.StatusConflict, "COMMUNITY_TRANSLATION_SOURCE_CHANGED", err.Error(), 0, nil)
		return
	}
	if err != nil {
		writeContentTranslationEnqueueError(w, publicID, err)
		return
	}
	if task.CachedTranslation != nil {
		writeJSON(w, http.StatusOK, map[string]any{"cached": true, "translation": task.CachedTranslation})
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"taskId": task.TaskUID, "status": task.Status, "countsTowardDailyTokenQuota": !task.Shared})
}

var errCommunityTranslationSourceChanged = errors.New("translation source changed; refresh the post and request a new translation")

func (s *Server) enqueueCommunityPostTranslation(ctx context.Context, publicID string, postID, revisionID int64, sourceLocale, targetLocale, title, body string, actorID, tokenLimit int64, cfg aiConfigPayload, request *http.Request) (enqueuedContentTranslation, error) {
	targetLocale = normalizeContentLocale(targetLocale)
	if !validContentLocaleTag(targetLocale) || targetLocale == sourceLocale {
		return enqueuedContentTranslation{}, errors.New("translation locales are invalid")
	}
	binding, ok := findAITaskModel(cfg.TaskModels, aiTaskContentTranslation)
	if !ok {
		return enqueuedContentTranslation{}, errContentTranslationModel
	}
	provider, model, ok := resolveAIModel(cfg, binding.ModelKey)
	if !ok {
		return enqueuedContentTranslation{}, errContentTranslationModel
	}
	payload := map[string]any{"scope": "community_post", "postId": publicID, "postInternalId": postID,
		"sourceRevisionId": revisionID, "sourceLocale": sourceLocale, "targetLocale": targetLocale,
		"quotaBacked": true, "items": []map[string]string{{"key": "title", "text": title}, {"key": "bodyMarkdown", "text": body}}}
	glossaryKey := freezeTranslationGlossary(payload, cfg.Translation.Glossary)
	raw, _ := json.Marshal(payload)
	reserved, err := aiTranslationReservationForPayload(aiTaskContentTranslation, binding, model, raw)
	if err != nil {
		return enqueuedContentTranslation{}, fmt.Errorf("%w: %w", errContentTranslationSize, err)
	}
	concurrencyKey := "community-post:" + publicID + ":" + targetLocale + ":" + strconv.FormatInt(revisionID, 10) + glossaryKey
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return enqueuedContentTranslation{}, err
	}
	defer tx.Rollback(ctx)
	if _, err = tx.Exec(ctx, `select pg_advisory_xact_lock(hashtext($1))`, concurrencyKey); err != nil {
		return enqueuedContentTranslation{}, err
	}
	var currentRevision int64
	err = tx.QueryRow(ctx, `select published_revision_id from community_posts
		where id=$1 and status='active' and review_status='approved' for share`, postID).Scan(&currentRevision)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && currentRevision != revisionID) {
		return enqueuedContentTranslation{}, errCommunityTranslationSourceChanged
	}
	if err != nil {
		return enqueuedContentTranslation{}, err
	}
	var existing enqueuedContentTranslation
	var cachedTitle, cachedBody string
	// Completion publishes the cache and changes the task status atomically.
	// Both alternatives must be read in the same statement snapshot.
	err = tx.QueryRow(ctx, `select task_uid,status,title,body_markdown,task_id,shared from (
		select ''::text task_uid,'cached'::text status,title,body_markdown,0 priority,0::bigint task_id,false shared
		from community_post_translations where post_id=$3 and locale=$4 and source_revision_id=$5 and glossary_hash=$6
		union all
		(select task_uid,status,'','',1,id,created_by is distinct from $7 from ai_tasks where task_type=$1 and concurrency_key=$2
		and status in ('queued','running','retrying') order by created_at desc,id desc limit 1)
		) candidates order by priority limit 1`, aiTaskContentTranslation, concurrencyKey, postID, targetLocale, revisionID, glossaryFingerprint(cfg.Translation.Glossary), actorID).
		Scan(&existing.TaskUID, &existing.Status, &cachedTitle, &cachedBody, &existing.taskID, &existing.Shared)
	if err == nil {
		if existing.Shared {
			if _, err = tx.Exec(ctx, `insert into translation_subscriptions(task_id,user_id) values($1,$2) on conflict do nothing`, existing.taskID, actorID); err != nil {
				return enqueuedContentTranslation{}, err
			}
		}
		if existing.Status == "cached" {
			existing.CachedTranslation = map[string]string{"title": cachedTitle, "bodyMarkdown": cachedBody}
		}
		if request != nil {
			skipRequestActivity(request)
		}
		if err = tx.Commit(ctx); err != nil {
			return enqueuedContentTranslation{}, err
		}
		return existing, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return enqueuedContentTranslation{}, err
	}
	task, err := insertQuotaBackedTranslationTx(ctx, tx, quotaBackedTranslation{
		provider: provider.Code, model: model.Model, concurrencyKey: concurrencyKey, payload: raw,
		actorID: actorID, tokenLimit: tokenLimit, reserved: reserved, eventType: "ai.community_post_translation.requested",
	}, request)
	if err != nil {
		return enqueuedContentTranslation{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return enqueuedContentTranslation{}, err
	}
	s.logQueuedAITask(ctx, task.taskID, task.TaskUID, aiTaskContentTranslation)
	return task, nil
}

func (s *Server) communityPostTranslationResult(w http.ResponseWriter, r *http.Request) {
	taskUID := strings.ToLower(strings.TrimSpace(r.PathValue("taskId")))
	var status string
	var taskID int64
	var payloadRaw []byte
	err := s.db.QueryRow(r.Context(), `select id,status,jsonb_build_object('postInternalId',payload->'postInternalId',
 'targetLocale',payload->'targetLocale','sourceRevisionId',payload->'sourceRevisionId') from ai_tasks t
 where task_uid=$1 and task_type=$2 and (created_by=$3 or exists(select from translation_subscriptions where task_id=t.id and user_id=$3))`,
		taskUID, aiTaskContentTranslation, currentClaims(r).Subject).Scan(&taskID, &status, &payloadRaw)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "translation task not found")
		return
	}
	if err != nil {
		logCommunityPostDataFailure("translation_task", taskUID, err)
		writeError(w, http.StatusInternalServerError, "failed to load translation task")
		return
	}
	payload, payloadErr := decodeCommunityPostTranslationTaskPayload(payloadRaw)
	if payloadErr != nil {
		logCommunityPostDataFailure("translation_payload", taskUID, payloadErr)
		writeError(w, http.StatusInternalServerError, "translation task data is invalid")
		return
	}
	var currentRevision int64
	var title, body *string
	err = s.db.QueryRow(r.Context(), `select post.published_revision_id,tr.title,tr.body_markdown
		from community_posts post left join community_post_translations tr
		on $4::text='completed' and tr.ai_task_id=$5 and tr.post_id=post.id and tr.locale=$2 and tr.source_revision_id=$3
			and post.published_revision_id=tr.source_revision_id
		where post.id=$1 and post.status='active' and post.review_status='approved'`,
		payload.PostInternalID, payload.TargetLocale, payload.SourceRevision, status, taskID).Scan(&currentRevision, &title, &body)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "translation source not found")
		return
	}
	if err != nil {
		logCommunityPostDataFailure("translation_result", taskUID, err)
		writeError(w, http.StatusServiceUnavailable, "failed to check translation source")
		return
	}
	if currentRevision != payload.SourceRevision {
		writeJSON(w, http.StatusOK, map[string]string{"taskId": taskUID, "status": "expired", "error": errCommunityTranslationSourceChanged.Error()})
		return
	}
	response := map[string]any{"taskId": taskUID, "status": status, "error": publicTranslationTaskError(status)}
	if status == "completed" {
		if title == nil || body == nil {
			logCommunityPostDataFailure("translation_result", taskUID, errors.New("completed community post translation result is missing"))
			writeError(w, http.StatusInternalServerError, "translation result is unavailable")
			return
		}
		response["translation"] = map[string]string{"title": *title, "bodyMarkdown": *body}
	}
	writeJSON(w, http.StatusOK, response)
}

type communityPostTranslationTaskPayload struct {
	GlossaryHash   string `json:"glossaryHash"`
	PostInternalID int64  `json:"postInternalId"`
	SourceLocale   string `json:"sourceLocale"`
	TargetLocale   string `json:"targetLocale"`
	SourceRevision int64  `json:"sourceRevisionId"`
}

func decodeCommunityPostTranslationTaskPayload(raw []byte) (communityPostTranslationTaskPayload, error) {
	var payload communityPostTranslationTaskPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		return communityPostTranslationTaskPayload{}, fmt.Errorf("decode community post translation payload: %w", err)
	}
	payload.TargetLocale = normalizeContentLocale(payload.TargetLocale)
	if payload.PostInternalID <= 0 || payload.SourceRevision <= 0 || payload.TargetLocale == "" {
		return communityPostTranslationTaskPayload{}, errors.New("community post translation payload is invalid")
	}
	return payload, nil
}

func persistCommunityPostTranslationTx(ctx context.Context, tx pgx.Tx, taskID int64, rawPayload []byte, result map[string]any) error {
	payload, err := decodeCommunityPostTranslationTaskPayload(rawPayload)
	if err != nil {
		return err
	}
	translated, err := strictTranslationItemsToMap(result, stringSet("title", "bodyMarkdown"))
	if err != nil {
		return err
	}
	if strings.TrimSpace(translated["title"]) == "" || strings.TrimSpace(translated["bodyMarkdown"]) == "" {
		return errors.New("community post translation result is incomplete")
	}
	if _, err = authorizeAITaskExecutionTx(ctx, tx); err != nil {
		return err
	}
	if err = lockCommunityTranslationSourceTx(ctx, tx, payload, rawPayload); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `insert into community_post_translations(post_id,locale,title,body_markdown,source_revision_id,ai_task_id,glossary_hash)
 values($1,$2,$3,$4,$5,$6,$7)`,
		payload.PostInternalID, normalizeContentLocale(payload.TargetLocale), translated["title"], translated["bodyMarkdown"], payload.SourceRevision, taskID, payload.GlossaryHash)
	return err
}

func lockCommunityTranslationSourceTx(ctx context.Context, tx pgx.Tx, payload communityPostTranslationTaskPayload, raw []byte) error {
	fields, err := translationSourceFields(raw, "title", "bodyMarkdown")
	if err != nil {
		return err
	}
	var matches bool
	err = tx.QueryRow(ctx, `select published_revision_id=$2 and title=$3 and body_markdown=$4 and ($5='' or source_locale=$5)
		from community_posts where id=$1 and status='active' and review_status='approved' for update`,
		payload.PostInternalID, payload.SourceRevision, fields["title"], fields["bodyMarkdown"], payload.SourceLocale).Scan(&matches)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && !matches) {
		return errAIExecutionPolicy
	}
	return err
}
