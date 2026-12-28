package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
)

type catalogLocalizationPayload struct {
	Locale              string    `json:"locale"`
	Name                string    `json:"name"`
	Summary             string    `json:"summary"`
	ContentMarkdown     string    `json:"contentMarkdown"`
	Provenance          string    `json:"provenance"`
	SourceLocale        string    `json:"sourceLocale,omitempty"`
	Editable            bool      `json:"editable"`
	ReviewStatus        string    `json:"reviewStatus"`
	RevisionNo          int64     `json:"revisionNo"`
	PublishedRevisionID *string   `json:"publishedRevisionId,omitempty"`
	UpdatedAt           time.Time `json:"updatedAt"`
}

type contentTranslationState struct {
	Status                      string  `json:"status"`
	TaskID                      *string `json:"taskId,omitempty"`
	Automatic                   bool    `json:"automatic"`
	CanRequest                  bool    `json:"canRequest"`
	CountsTowardDailyTokenQuota bool    `json:"countsTowardDailyTokenQuota"`
}

type contentResolutionResponse struct {
	PublicID        string                       `json:"publicId"`
	EntityType      string                       `json:"entityType"`
	CanonicalPath   string                       `json:"canonicalPath"`
	RequestedLocale string                       `json:"requestedLocale"`
	ResolvedLocale  string                       `json:"resolvedLocale,omitempty"`
	DefaultLocale   string                       `json:"defaultLocale"`
	Resolution      string                       `json:"resolution"`
	Localization    *catalogLocalizationPayload  `json:"localization,omitempty"`
	Available       []catalogLocalizationPayload `json:"available"`
	EditableLocales []string                     `json:"editableLocales"`
	Translation     contentTranslationState      `json:"translation"`
}

type catalogEntityLocalizationSet struct {
	EntityID      int64
	PublicID      string
	EntityType    string
	CanonicalPath string
	DefaultLocale string
	Localizations map[string]catalogLocalizationPayload
}

type requestContentTranslationPayload struct {
	TargetLocale string `json:"targetLocale"`
	SourceLocale string `json:"sourceLocale,omitempty"`
}

type updateContentLocalizationPayload struct {
	BaseRevisionID  *string `json:"baseRevisionId"`
	Locale          string  `json:"locale"`
	Name            string  `json:"name"`
	Summary         string  `json:"summary"`
	ContentMarkdown string  `json:"contentMarkdown"`
	Reason          string  `json:"reason"`
}

type enqueuedContentTranslation struct {
	Shared             bool
	taskID             int64
	TaskUID            string
	Status             string
	CachedTranslation  map[string]string
	CachedLocalization *catalogLocalizationPayload
}

type ownedLocalizationRouteKey struct{}

func ownedLocalizationRoute(ctx context.Context) string {
	kind, _ := ctx.Value(ownedLocalizationRouteKey{}).(string)
	return kind
}

func (s *Server) catalogEntityContent(w http.ResponseWriter, r *http.Request) {
	publicID := strings.ToLower(strings.TrimSpace(r.PathValue("publicId")))
	if !validCatalogPublicID(publicID) {
		writeError(w, http.StatusBadRequest, "publicId must be a 9-character mcmods.cn public ID")
		return
	}
	entity, err := s.loadCatalogLocalizationDescriptors(r.Context(), publicID)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "localized content subject does not exist")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load localized content")
		return
	}
	if entity.EntityType == "resource" && !claimsAllow(currentClaims(r), "global_resource.view") {
		writeError(w, http.StatusNotFound, "localized content subject does not exist")
		return
	}

	primary, secondary := s.requestContentLocales(r)
	if requested := normalizeContentLocale(r.URL.Query().Get("locale")); requested != "" {
		primary = requested
	}
	if requested := normalizeContentLocale(r.URL.Query().Get("secondaryLocale")); requested != "" {
		secondary = requested
	}
	availableLocales := make([]string, 0, len(entity.Localizations))
	available := make([]catalogLocalizationPayload, 0, len(entity.Localizations))
	for locale, localization := range entity.Localizations {
		availableLocales = append(availableLocales, locale)
		available = append(available, localization)
	}
	sort.Slice(available, func(left, right int) bool { return available[left].Locale < available[right].Locale })
	resolution := resolveContentLocale(primary, secondary, entity.DefaultLocale, availableLocales)
	response := contentResolutionResponse{
		PublicID:        entity.PublicID,
		EntityType:      entity.EntityType,
		CanonicalPath:   entity.CanonicalPath,
		RequestedLocale: resolution.RequestedLocale,
		ResolvedLocale:  resolution.ResolvedLocale,
		DefaultLocale:   entity.DefaultLocale,
		Resolution:      resolution.Reason,
		Available:       available,
		EditableLocales: supportedContentLocaleList(),
		Translation: contentTranslationState{
			Status:                      "not_required",
			Automatic:                   false,
			CanRequest:                  resolution.CanRequestTranslation,
			CountsTowardDailyTokenQuota: resolution.CanRequestTranslation,
		},
	}
	if localized, ok := entity.Localizations[resolution.ResolvedLocale]; ok {
		copy := localized
		if !s.selectedLocalizationBody(w, r, entity, &copy) {
			return
		}
		response.Localization = &copy
	}
	if resolution.RequestedExists {
		response.Translation.Status = "ready"
		w.Header().Set("Content-Language", response.ResolvedLocale)
		writeJSON(w, http.StatusOK, response)
		return
	}

	if resolution.CanRequestTranslation {
		response.Translation.Status = "request_required"
	} else {
		response.Translation.Status = "no_source"
	}
	w.Header().Set("Content-Language", response.ResolvedLocale)
	writeJSON(w, http.StatusOK, response)
}

func (s *Server) updateCatalogEntityContent(w http.ResponseWriter, r *http.Request) {
	publicID := strings.ToLower(strings.TrimSpace(r.PathValue("publicId")))
	if !validCatalogPublicID(publicID) {
		writeError(w, http.StatusBadRequest, "publicId must be a 9-character mcmods.cn public ID")
		return
	}
	var request updateContentLocalizationPayload
	if err := decodeJSON(r, &request); err != nil {
		writeError(w, http.StatusBadRequest, "request body is invalid")
		return
	}
	_, localizations, err := normalizeCatalogLocalizations(request.Locale, []catalogLocalizationEdit{{
		Locale: request.Locale, Name: request.Name, Summary: request.Summary, ContentMarkdown: request.ContentMarkdown,
	}})
	if err != nil || len(localizations) != 1 || strings.TrimSpace(localizations[0].Name) == "" {
		writeError(w, http.StatusUnprocessableEntity, "an editable locale and non-empty localized name are required")
		return
	}
	localization := localizations[0]

	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to start localized content edit")
		return
	}
	defer tx.Rollback(r.Context())
	// Skin editing already locks the account before locking an asset. Key-share
	// keeps that order while allowing ordinary status/version updates; the
	// actual session and grants are read after the target and revision locks.
	if _, err = tx.Exec(r.Context(), `select id from users where id=$1 for key share`, currentClaims(r).Subject); err != nil {
		writeError(w, http.StatusServiceUnavailable, "failed to read localization actor")
		return
	}
	entity, ownerID, err := loadEditableContentSubjectTx(r.Context(), tx, publicID)
	if errors.Is(err, pgx.ErrNoRows) || errors.Is(err, errCatalogEditorNotFound) {
		writeError(w, http.StatusNotFound, "localized content subject does not exist")
		return
	}
	if err != nil {
		reviewReadError(w, err, "localization subject")
		return
	}

	var currentRevisionID *int64
	var existingProvenance string
	err = tx.QueryRow(r.Context(), `select published_revision_id,provenance from content_localizations
		where subject_type=$1 and subject_id=$2 and locale=$3 for update`,
		entity.EntityType, entity.EntityID, localization.Locale).Scan(&currentRevisionID, &existingProvenance)
	if errors.Is(err, pgx.ErrNoRows) {
		currentRevisionID, existingProvenance, err = nil, "", nil
	}
	if err != nil {
		reviewReadError(w, err, "localized content revision")
		return
	}
	requestedBaseRevisionID, resolveErr := resolveRevisionPublicID(r.Context(), tx, request.BaseRevisionID)
	if revisionLookupFailed(resolveErr) {
		reviewReadError(w, resolveErr, "localization base revision")
		return
	}
	if resolveErr != nil || !sameRevision(requestedBaseRevisionID, currentRevisionID) {
		writeError(w, http.StatusConflict, "localized content changed after this edit was loaded")
		return
	}

	provenance := catalogHumanEditProvenance(existingProvenance)
	snapshot := catalogLocalizationSnapshot{
		SubjectPublicID: publicID, SubjectType: entity.EntityType, EntityID: entity.EntityID,
		Locale: localization.Locale, Name: localization.Name, Summary: localization.Summary,
		ContentMarkdown: localization.ContentMarkdown, Provenance: provenance, Editable: true,
	}
	rawSnapshot, err := json.Marshal(snapshot)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to encode localized content revision")
		return
	}
	reason := strings.TrimSpace(request.Reason)
	if reason == "" {
		reason = "Localized content edit"
	}
	params := createContentRevisionParams{
		EntityType: entity.EntityType, EntityID: entity.EntityID, AggregateType: catalogAggregateLocalization,
		AggregateKey: contentLocalizationAggregateKey(publicID, entity.EntityType, localization.Locale),
		BaseRevision: currentRevisionID, Snapshot: rawSnapshot, Reason: reason, Source: "user",
		Metadata: map[string]any{"publicId": publicID, "entityType": entity.EntityType, "locale": localization.Locale, "operation": "edit"},
		Request:  r,
	}
	if err = lockContentRevisionTx(r.Context(), tx, &params); err != nil {
		reviewReadError(w, err, "localization lock")
		return
	}
	claims, ok := requireCurrentWriteActor(w, r, tx)
	if !ok {
		return
	}
	if kind := ownedLocalizationRoute(r.Context()); kind != "" {
		if !canManageOwnedLocalization(kind, ownerID, claims) {
			writeError(w, http.StatusForbidden, "permission denied")
			return
		}
	} else if !claimsAllow(claims, "content.write") {
		writeError(w, http.StatusForbidden, "permission denied")
		return
	}
	reviewStatus := "approved"
	if contentLocalizationReviewRequired(loadReviewConfig(r.Context(), tx), entity.EntityType) && !catalogMutationBypassesReview(claims) {
		reviewStatus = "pending"
	}
	params.ActorID, params.Status = claims.Subject, reviewStatus
	created, err := insertLockedContentRevisionTx(r.Context(), tx, params)
	if errors.Is(err, errReviewInProgress) {
		writeError(w, http.StatusConflict, "a localization edit is already waiting for review")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to create localized content revision")
		return
	}
	if reviewStatus == "approved" {
		if err = publishCatalogLocalizationSnapshotTx(r.Context(), tx, created.RevisionID, rawSnapshot, claims.Subject); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to publish localized content")
			return
		}
		if err = appendReviewResolutionTx(r.Context(), tx, created.ChangeRequestID, "approved", claims.Subject, "automatic approval", r); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to record localized content approval")
			return
		}
		if err = appendCatalogPublishedReviewEventTx(r.Context(), tx, created.ChangeRequestID, claims.Subject, "automatic publication", r); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to record localized content publication")
			return
		}
	}
	activityID, err := insertCatalogActivityTx(r.Context(), tx, claims.Subject, catalogEditorSnapshot{
		Operation: "edit", Kind: entity.EntityType, EntityID: entity.EntityID, PublicID: publicID,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to record localized content activity")
		return
	}
	if err = tx.Commit(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to commit localized content edit")
		return
	}
	skipRequestActivity(r)
	writeJSON(w, http.StatusOK, map[string]any{
		"publicId": publicID, "entityType": entity.EntityType, "locale": localization.Locale,
		"provenance": provenance, "revisionId": created.RevisionPublicID, "changeRequestId": created.ChangeRequestPublicID,
		"reviewStatus": reviewStatus, "activityEventId": activityID,
	})
}

func loadEditableContentSubjectTx(ctx context.Context, tx pgx.Tx, publicID string) (catalogEntityLocalizationSet, int64, error) {
	var entity catalogEntityLocalizationSet
	if err := tx.QueryRow(ctx, `select internal_id,public_id,entity_type from public_routes where public_id=$1`,
		publicID).Scan(&entity.EntityID, &entity.PublicID, &entity.EntityType); err != nil {
		return entity, 0, err
	}
	kind := ownedLocalizationRoute(ctx)
	if kind != "" && kind != entity.EntityType {
		return entity, 0, pgx.ErrNoRows
	}
	// Domain editors lock the asset before replacing its localizations. Hold
	// the same parent through revision creation, even for the first locale.
	var row pgx.Row
	switch entity.EntityType {
	case "mod":
		row = tx.QueryRow(ctx, `select 0 from mods where id=$1 and review_status='approved' for share`, entity.EntityID)
	case "blueprint":
		row = tx.QueryRow(ctx, `select owner_id from blueprints where id=$1 and status<>'deleted'
			and ($2 or review_status in ('not_required','approved')) for share`, entity.EntityID, kind == "blueprint")
	case "skin":
		row = tx.QueryRow(ctx, `select owner_id from skin_assets where id=$1 and status='active'
			and ($2 or (visibility<>'private' and review_status='approved')) for share`, entity.EntityID, kind == "skin")
	case "resource", "tag", "recipe_type", "recipe_template", "recipe":
		row = tx.QueryRow(ctx, `select 0 from catalog_entities where id=$1 and public_id=$2 and entity_type=$3
			and status='active' and archived_at is null for share`, entity.EntityID, entity.PublicID, entity.EntityType)
	default:
		return entity, 0, errCatalogEditorNotFound
	}
	var ownerID int64
	if err := row.Scan(&ownerID); err != nil {
		return entity, 0, err
	}
	err := tx.QueryRow(ctx, `select default_locale from content_subjects where subject_id=$1 and subject_type=$2 for update`,
		entity.EntityID, entity.EntityType).Scan(&entity.DefaultLocale)
	return entity, ownerID, err
}

func contentLocalizationReviewRequired(config reviewConfig, entityType string) bool {
	switch entityType {
	case "mod":
		return config.ModEdit
	case "blueprint":
		return config.BlueprintEdit
	default:
		return config.CatalogEdit
	}
}

func (s *Server) requestCatalogContentTranslation(w http.ResponseWriter, r *http.Request) {
	publicID := strings.ToLower(strings.TrimSpace(r.PathValue("publicId")))
	if !validCatalogPublicID(publicID) {
		writeError(w, http.StatusBadRequest, "publicId must be a 9-character mcmods.cn public ID")
		return
	}
	var request requestContentTranslationPayload
	if err := decodeJSON(r, &request); err != nil {
		writeError(w, http.StatusBadRequest, "request body is invalid")
		return
	}
	request.TargetLocale = normalizeContentLocale(request.TargetLocale)
	request.SourceLocale = normalizeContentLocale(request.SourceLocale)
	if request.TargetLocale == "" || !validContentLocaleTag(request.TargetLocale) {
		writeError(w, http.StatusBadRequest, "targetLocale is required")
		return
	}
	entity, err := s.loadCatalogLocalizationDescriptors(r.Context(), publicID)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "localized content subject does not exist")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load localized content")
		return
	}
	if entity.EntityType == "resource" && !claimsAllow(currentClaims(r), "global_resource.view") {
		writeError(w, http.StatusNotFound, "localized content subject does not exist")
		return
	}
	if existing, ok := entity.Localizations[request.TargetLocale]; ok {
		if !s.selectedLocalizationBody(w, r, entity, &existing) {
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"cached": true, "localization": existing})
		return
	}
	primary, secondary := s.requestContentLocales(r)
	sourceLocale := request.SourceLocale
	if sourceLocale == "" {
		availableLocales := make([]string, 0, len(entity.Localizations))
		for locale := range entity.Localizations {
			availableLocales = append(availableLocales, locale)
		}
		sourceLocale = resolveContentLocale(primary, secondary, entity.DefaultLocale, availableLocales).ResolvedLocale
	}
	source, ok := entity.Localizations[sourceLocale]
	if !ok {
		writeError(w, http.StatusBadRequest, "sourceLocale is not available")
		return
	}
	claims := currentClaims(r)
	limit := int64(claimsNumericPermissionValue(claims, "user.ai.daily_token_limit"))
	if limit <= 0 {
		writeError(w, http.StatusForbidden, "no daily AI token allowance is available")
		return
	}
	if !s.selectedLocalizationBody(w, r, entity, &source) {
		return
	}
	annotateActivity(r, 0, catalogActivityObjectType(entity.EntityType), publicID, 0)
	task, err := s.enqueueCatalogContentTranslation(r.Context(), entity, source, request.TargetLocale, claims.Subject, limit, r)
	if err != nil {
		writeContentTranslationEnqueueError(w, publicID, err)
		return
	}
	if task.CachedLocalization != nil {
		writeJSON(w, 200, map[string]any{"cached": true, "localization": task.CachedLocalization})
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{
		"cached": false, "taskId": task.TaskUID, "status": task.Status, "countsTowardDailyTokenQuota": true,
	})
}

func (s *Server) catalogContentTranslationResult(w http.ResponseWriter, r *http.Request) {
	taskUID := strings.ToLower(strings.TrimSpace(r.PathValue("taskId")))
	if taskUID == "" || len(taskUID) > 80 {
		writeError(w, http.StatusBadRequest, "taskId is invalid")
		return
	}
	claims := currentClaims(r)
	var status string
	var resultRaw, payloadRaw []byte
	var createdBy *int64
	var inputTokens, outputTokens int64
	err := s.db.QueryRow(r.Context(), `
		select status,result,payload,created_by,input_tokens,output_tokens
		from ai_tasks where task_uid=$1 and task_type=$2`, taskUID, aiTaskContentTranslation).Scan(
		&status, &resultRaw, &payloadRaw, &createdBy, &inputTokens, &outputTokens,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "translation task does not exist")
		return
	}
	if err != nil {
		logAITranslationFailure("result_task", taskUID, err)
		writeError(w, http.StatusInternalServerError, "failed to load translation task")
		return
	}
	if (createdBy == nil || *createdBy != claims.Subject) && !claimsAllow(claims, "content.review") {
		writeError(w, http.StatusForbidden, "translation task belongs to another user")
		return
	}
	payload, payloadErr := decodeContentTranslationTaskPayload(payloadRaw)
	if payloadErr != nil {
		writeError(w, http.StatusInternalServerError, "translation task data is invalid")
		return
	}
	entity, sourceErr := loadVisibleLocalizationSubject(r.Context(), s.db, payload.PublicID)
	if errors.Is(sourceErr, pgx.ErrNoRows) || (sourceErr == nil && entity.EntityType == "resource" && !claimsAllow(claims, "global_resource.view")) {
		writeError(w, http.StatusNotFound, "translation source not found")
		return
	}
	if sourceErr != nil {
		writeError(w, http.StatusServiceUnavailable, "failed to check translation source")
		return
	}
	if entity.EntityID != payload.EntityID || (payload.EntityType != "" && entity.EntityType != payload.EntityType) {
		writeError(w, http.StatusInternalServerError, "translation source identity is inconsistent")
		return
	}

	response := map[string]any{
		"taskId": taskUID, "status": status, "error": publicTranslationTaskError(status),
		"inputTokens": inputTokens, "outputTokens": outputTokens,
	}
	if status == "completed" {
		targetLocale, translation, decodeErr := decodeCatalogTranslationResult(payloadRaw, resultRaw)
		if decodeErr != nil {
			logAITranslationFailure("result_decode", taskUID, decodeErr)
			writeError(w, http.StatusInternalServerError, "translation task data is invalid")
			return
		}
		response["targetLocale"] = targetLocale
		response["translation"] = translation
	}
	writeJSON(w, http.StatusOK, response)
}

func loadVisibleLocalizationSubject(ctx context.Context, query databaseQuery, publicID string) (catalogEntityLocalizationSet, error) {
	var result catalogEntityLocalizationSet
	err := query.QueryRow(ctx, `
		select route.internal_id,route.public_id,route.entity_type,coalesce(route.canonical_path,''),subject.default_locale
		from public_routes route
		join content_subjects subject on subject.subject_id=route.internal_id and subject.subject_type=route.entity_type
		where route.public_id=$1
		  and (route.entity_type<>'mod' or exists(
		    select 1 from mods where id=route.internal_id and review_status='approved'
		  ))
		  and (route.entity_type<>'blueprint' or $2='blueprint' or exists(
		    select 1 from blueprints where id=route.internal_id and status<>'deleted'
		      and review_status in ('not_required','approved')
		  ))
		  and (route.entity_type<>'skin' or $2='skin' or exists(
		    select 1 from skin_assets where id=route.internal_id and status='active'
		      and review_status='approved' and visibility<>'private'
		  ))
		  and (not exists(select 1 from catalog_entities where public_id=route.public_id) or exists(
		    select 1 from catalog_entities where public_id=route.public_id and status='active' and archived_at is null
		  ))
		  and (route.entity_type<>'recipe_template' or exists(
		    select 1 from recipe_layout_templates template join catalog_entities parent on parent.id=template.recipe_type_id
		    where template.entity_id=route.internal_id and parent.status='active' and parent.archived_at is null
		  ))
		  and (route.entity_type<>'recipe' or exists(
		    select 1 from recipes recipe join catalog_entities parent on parent.id=recipe.recipe_type_id
		    where recipe.entity_id=route.internal_id and parent.status='active' and parent.archived_at is null
		  ))`, publicID, ownedLocalizationRoute(ctx)).Scan(
		&result.EntityID, &result.PublicID, &result.EntityType, &result.CanonicalPath, &result.DefaultLocale,
	)
	if err != nil {
		return result, err
	}
	// Public catalog localization routes use the same publication policy as
	// their list/detail counterparts. Technical resource administration retains
	// its separate global_resource.view permission boundary.
	if ownedLocalizationRoute(ctx) == "" {
		switch result.EntityType {
		case "tag", "recipe_type", "recipe_template", "recipe":
			visible, visibilityErr := catalogEntityIsPublic(ctx, query, result.EntityID, result.EntityType)
			if visibilityErr != nil {
				return result, visibilityErr
			}
			if !visible {
				return result, pgx.ErrNoRows
			}
		}
	}
	return result, nil
}

func (s *Server) loadCatalogLocalizationDescriptors(ctx context.Context, publicID string) (catalogEntityLocalizationSet, error) {
	result, err := loadVisibleLocalizationSubject(ctx, s.db, publicID)
	if err != nil {
		return result, err
	}
	result.Localizations = map[string]catalogLocalizationPayload{}
	if result.CanonicalPath == "" {
		result.CanonicalPath = s.catalogContentCanonicalPath(ctx, result.EntityType, result.PublicID, result.EntityID)
	}
	result.DefaultLocale = normalizeContentLocale(result.DefaultLocale)
	rows, err := s.db.Query(ctx, `
		select localization.locale,localization.name,localization.summary,''::text,
		       localization.provenance,localization.source_locale,localization.editable,localization.review_status,
		       localization.revision_no,revision.public_id,localization.updated_at
		from content_localizations localization
		left join content_revisions revision on revision.id=localization.published_revision_id
		where localization.subject_id=$1 and localization.subject_type=$2 and localization.review_status='approved'
		order by localization.locale`, result.EntityID, result.EntityType)
	if err != nil {
		return result, err
	}
	defer rows.Close()
	for rows.Next() {
		var item catalogLocalizationPayload
		if err = rows.Scan(
			&item.Locale, &item.Name, &item.Summary, &item.ContentMarkdown, &item.Provenance, &item.SourceLocale,
			&item.Editable, &item.ReviewStatus, &item.RevisionNo, &item.PublishedRevisionID, &item.UpdatedAt,
		); err != nil {
			return result, err
		}
		item.Locale = normalizeContentLocale(item.Locale)
		item.SourceLocale = normalizeContentLocale(item.SourceLocale)
		result.Localizations[item.Locale] = item
	}
	return result, rows.Err()
}

func (s *Server) catalogContentCanonicalPath(ctx context.Context, entityType, publicID string, entityID int64) string {
	escapedID := url.QueryEscape(publicID)
	switch entityType {
	case "blueprint":
		return "/blueprints/" + escapedID
	case "skin":
		return "/skins/" + escapedID
	case "resource":
		return "/admin/global-resources?publicId=" + escapedID
	case "tag":
		return "/mods-tag?publicId=" + escapedID
	case "recipe_type":
		return "/recipe-types?publicId=" + escapedID
	case "recipe":
		var parentPublicID string
		if s.db.QueryRow(ctx, `select parent.public_id from recipes recipe join catalog_entities parent
			on parent.id=recipe.recipe_type_id where recipe.entity_id=$1`, entityID).Scan(&parentPublicID) == nil {
			return "/recipe-types?publicId=" + url.QueryEscape(parentPublicID) + "#recipe-" + escapedID
		}
	}
	return "/content/" + escapedID
}

func (s *Server) requestContentLocales(r *http.Request) (string, string) {
	primary := firstAcceptedContentLocale(r.Header.Get("Accept-Language"))
	secondary := "en-US"
	claims := currentClaims(r)
	if claims.Subject > 0 {
		cache, _ := r.Context().Value(localePreferenceKey{}).(*localePreference)
		if cache == nil {
			cache = &localePreference{}
		}
		cache.once.Do(func() {
			var a, b string
			if err := s.db.QueryRow(r.Context(), `select preferred_content_language,secondary_content_language from users where id=$1`, claims.Subject).Scan(&a, &b); err != nil {
				if localePreferenceFailures.Add(1)%100 == 1 {
					logCatalogEditorReadFailure("content locale preferences", err)
				}
				return
			}
			cache.owner, cache.primary, cache.secondary = claims.Subject, a, b
		})
		if cache.owner == claims.Subject {
			primary, secondary = cache.primary, cache.secondary
		}
	}
	primary = normalizeContentLocale(primary)
	secondary = normalizeContentLocale(secondary)
	if primary == "" {
		primary = "zh-CN"
	}
	if secondary == "" {
		secondary = "en-US"
	}
	return primary, secondary
}

var errAIQuotaExceeded = errors.New("AI token quota exceeded")

const userAIUsageSQL = `select
 coalesce(sum(case when status in ('completed','failed') then greatest(input_tokens+output_tokens,quota_reserved_tokens) else 0 end),0),
 coalesce(sum(case when status in ('queued','running','retrying') then greatest(input_tokens+output_tokens,quota_reserved_tokens) else 0 end),0)
 from ai_tasks where created_by=$1 and quota_channel='user' and created_at>=date_trunc('day',now())`

func reserveAITaskQuotaTx(ctx context.Context, tx pgx.Tx, actorID, tokenLimit int64, plan aiTokenPlan) (int64, error) {
	if actorID <= 0 || tokenLimit <= 0 || plan.minimum <= 0 || plan.preferred < plan.minimum {
		return 0, errAIQuotaExceeded
	}
	if _, err := tx.Exec(ctx, `select pg_advisory_xact_lock(hashtextextended('ai-quota:'||$1::bigint::text,0))`, actorID); err != nil {
		return 0, err
	}
	var used, pending int64
	if err := tx.QueryRow(ctx, userAIUsageSQL, actorID).Scan(&used, &pending); err != nil {
		return 0, err
	}
	if tokenLimit == int64(maxPermissionValue) {
		return plan.preferred, nil
	}
	if used >= tokenLimit || pending > tokenLimit-used-plan.minimum {
		return 0, errAIQuotaExceeded
	}
	return min(plan.preferred, tokenLimit-used-pending), nil
}

func (s *Server) enqueueCatalogContentTranslation(
	ctx context.Context,
	entity catalogEntityLocalizationSet,
	source catalogLocalizationPayload,
	targetLocale string,
	actorID int64,
	tokenLimit int64,
	requests ...*http.Request,
) (enqueuedContentTranslation, error) {
	var request *http.Request
	if len(requests) > 0 {
		request = requests[0]
	}
	targetLocale = normalizeContentLocale(targetLocale)
	if !validContentLocaleTag(targetLocale) || source.Locale == "" {
		return enqueuedContentTranslation{}, errors.New("translation locales are invalid")
	}
	if actorID <= 0 || tokenLimit <= 0 {
		return enqueuedContentTranslation{}, errors.New("translation requires an authenticated quota-backed actor")
	}
	cfg := s.aiConfigFromSettings(ctx)
	binding, ok := findAITaskModel(cfg.TaskModels, aiTaskContentTranslation)
	if !ok {
		return enqueuedContentTranslation{}, errContentTranslationModel
	}
	provider, model, ok := resolveAIModel(cfg, binding.ModelKey)
	if !ok {
		return enqueuedContentTranslation{}, errContentTranslationModel
	}
	items := []map[string]string{
		{"key": "name", "text": source.Name},
		{"key": "summary", "text": source.Summary},
		{"key": "contentMarkdown", "text": source.ContentMarkdown},
	}
	payload := map[string]any{
		"internalEntityId": entity.EntityID, "publicId": entity.PublicID, "entityType": entity.EntityType,
		"sourceLocale": source.Locale, "sourceRevisionNo": source.RevisionNo, "targetLocale": targetLocale, "items": items,
		"quotaBacked": true,
	}
	if target, ok := entity.Localizations[targetLocale]; ok {
		payload["targetRevisionId"] = target.PublishedRevisionID
	}

	freezeAIBinding(payload, binding)
	glossaryKey := freezeTranslationGlossary(payload, cfg.Translation.Glossary)
	rawPayload, _ := json.Marshal(payload)
	plan, err := planAITranslation(aiTaskContentTranslation, binding, model, rawPayload)
	if err != nil {
		return enqueuedContentTranslation{}, fmt.Errorf("%w: %w", errContentTranslationSize, err)
	}
	concurrencyKey := contentTranslationConcurrencyKey(entity.EntityType, entity.EntityID, source, targetLocale, actorID) + glossaryKey
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return enqueuedContentTranslation{}, err
	}
	defer tx.Rollback(ctx)
	if _, err = tx.Exec(ctx, `select pg_advisory_xact_lock(hashtext($1))`, concurrencyKey); err != nil {
		return enqueuedContentTranslation{}, err
	}
	// The content subject lock serializes publication even for a missing target.
	locked, _, err := loadEditableContentSubjectTx(ctx, tx, entity.PublicID)
	if err != nil {
		return enqueuedContentTranslation{}, err
	}
	if locked.EntityID != entity.EntityID || locked.EntityType != entity.EntityType {
		return enqueuedContentTranslation{}, errTranslationSourceChanged
	}
	cached, err := checkTranslationPlanTx(ctx, tx, entity, source, targetLocale)
	if err != nil {
		return enqueuedContentTranslation{}, err
	}
	if cached != nil {
		if request != nil {
			skipRequestActivity(request)
		}
		return enqueuedContentTranslation{Status: "cached", CachedLocalization: cached}, nil
	}
	var existing enqueuedContentTranslation
	err = tx.QueryRow(ctx, `
		select task_uid,status from (
 (select task_uid,status,created_at,id from ai_tasks where task_type=$1 and md5(concurrency_key)=md5($2) and concurrency_key=$2
 and status in ('queued','running','retrying') order by created_at desc,id desc limit 1)
 union all
 (select task.task_uid,task.status,task.created_at,task.id from change_requests request
 join ai_tasks task on task.task_uid=request.metadata->>'aiTaskId' where request.aggregate_type=$3 and request.status='pending'
 and task.task_type=$1 and task.concurrency_key=$2 and task.status='completed' order by task.created_at desc,task.id desc limit 1)
 ) existing order by created_at desc,id desc limit 1`, aiTaskContentTranslation, concurrencyKey, catalogAggregateLocalization).Scan(
		&existing.TaskUID, &existing.Status,
	)
	if err == nil {
		if request != nil {
			skipRequestActivity(request)
		}
		if commitErr := tx.Commit(ctx); commitErr != nil {
			return enqueuedContentTranslation{}, commitErr
		}
		return existing, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return enqueuedContentTranslation{}, err
	}
	task, err := insertQuotaBackedTranslationTx(ctx, tx, quotaBackedTranslation{
		provider: provider.Code, model: model.Model, concurrencyKey: concurrencyKey, payload: rawPayload,
		actorID: actorID, tokenLimit: tokenLimit, plan: plan, eventType: "ai.content_translation.requested",
	}, request)
	if err != nil {
		return enqueuedContentTranslation{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return enqueuedContentTranslation{}, err
	}
	return task, nil
}

type quotaBackedTranslation struct {
	provider, model, concurrencyKey, eventType string
	payload                                    []byte
	actorID, tokenLimit                        int64
	plan                                       aiTokenPlan
}

func insertQuotaBackedTranslationTx(ctx context.Context, tx pgx.Tx, input quotaBackedTranslation, request *http.Request) (enqueuedContentTranslation, error) {
	reserved, err := reserveAITaskQuotaTx(ctx, tx, input.actorID, input.tokenLimit, input.plan)
	if err != nil {
		return enqueuedContentTranslation{}, err
	}
	suffix, randomErr := secureHex(16)
	if randomErr != nil {
		return enqueuedContentTranslation{}, randomErr
	}
	task := enqueuedContentTranslation{TaskUID: "ai_" + suffix, Status: "queued"}
	err = tx.QueryRow(ctx, `insert into ai_tasks(
		task_uid,task_type,provider,model,status,priority,concurrency_key,payload,created_by,queued_at,quota_reserved_tokens)
		values($1,$2,$3,$4,'queued',0,$5,$6::jsonb,$7,now(),$8) returning id`,
		task.TaskUID, aiTaskContentTranslation, input.provider, input.model, input.concurrencyKey, input.payload,
		input.actorID, reserved).Scan(&task.taskID)
	if err != nil {
		return enqueuedContentTranslation{}, err
	}
	if err = enqueueAITaskTx(ctx, tx, input.eventType, task.taskID, task.TaskUID, aiTaskContentTranslation, ""); err != nil {
		return enqueuedContentTranslation{}, err
	}
	if request != nil {
		if err = enqueueRequestActivityTx(request, tx); err != nil {
			return enqueuedContentTranslation{}, fmt.Errorf("%w: %w", errContentTranslationActivity, err)
		}
	}
	return task, nil
}

func contentTranslationConcurrencyKey(entityType string, entityID int64, source catalogLocalizationPayload, targetLocale string, actorID int64) string {
	parts := []string{
		"catalog-content",
		entityType,
		strconv.FormatInt(entityID, 10),
		normalizeContentLocale(source.Locale),
		strconv.FormatInt(source.RevisionNo, 10),
		normalizeContentLocale(targetLocale),
		"actor",
		strconv.FormatInt(actorID, 10),
	}
	return strings.Join(parts, ":")
}

func translationItemsToMap(result map[string]any) map[string]string {
	translated := map[string]string{}
	items, _ := result["items"].([]any)
	for _, rawItem := range items {
		item, _ := rawItem.(map[string]any)
		key, _ := item["key"].(string)
		text, _ := item["text"].(string)
		switch key {
		case "name", "summary", "contentMarkdown", "title", "bodyMarkdown":
			translated[key] = text
		}
	}
	return translated
}

func strictTranslationItemsToMap(result map[string]any, allowed map[string]bool) (map[string]string, error) {
	items, ok := result["items"].([]any)
	if !ok || len(items) == 0 {
		return nil, errors.New("translation result has no items")
	}
	translated := make(map[string]string, len(items))
	for index, rawItem := range items {
		item, ok := rawItem.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("translation result item %d is not an object", index)
		}
		key, keyOK := item["key"].(string)
		text, textOK := item["text"].(string)
		key = strings.TrimSpace(key)
		if !keyOK || !textOK || key == "" || !allowed[key] {
			return nil, fmt.Errorf("translation result item %d has invalid key or text", index)
		}
		if _, duplicate := translated[key]; duplicate {
			return nil, fmt.Errorf("translation result item %d duplicates key %q", index, key)
		}
		translated[key] = text
	}
	return translated, nil
}

func decodeCatalogTranslationResult(payloadRaw, resultRaw []byte) (string, map[string]string, error) {
	payload, err := decodeContentTranslationTaskPayload(payloadRaw)
	if err != nil {
		return "", nil, err
	}
	var result map[string]any
	if err = json.Unmarshal(resultRaw, &result); err != nil {
		return "", nil, fmt.Errorf("decode catalog translation result: %w", err)
	}
	translated, err := strictTranslationItemsToMap(result, stringSet("name", "summary", "contentMarkdown"))
	if err != nil {
		return "", nil, err
	}
	if translated["name"] == "" && translated["summary"] == "" && translated["contentMarkdown"] == "" {
		return "", nil, errors.New("catalog translation result is empty")
	}
	return payload.TargetLocale, translated, nil
}

func validCatalogPublicID(value string) bool {
	if len(value) != 9 {
		return false
	}
	for _, char := range value {
		if (char < 'a' || char > 'z') && (char < '0' || char > '9') {
			return false
		}
	}
	return true
}

func contentLocalizationAggregateKey(publicID, subjectType, locale string) string {
	return fmt.Sprintf("%s:%s:%s", subjectType, publicID, normalizeContentLocale(locale))
}

// The review envelope pins the type, internal ID, public ID and locale. An
// owned submission can be applied to a private asset only while its submitter
// still owns it. Never inject the owned route into a public read.
func lockReviewedLocalizationTx(ctx context.Context, tx pgx.Tx, snapshot catalogLocalizationSnapshot, submitter int64) (*int64, error) {
	kind := snapshot.SubjectType
	if (kind == "skin" || kind == "blueprint") && snapshot.Provenance != "ai" {
		ctx = context.WithValue(ctx, ownedLocalizationRouteKey{}, kind)
	}
	entity, owner, err := loadEditableContentSubjectTx(ctx, tx, snapshot.SubjectPublicID)
	if err != nil {
		return nil, err
	}
	if entity.EntityID != snapshot.EntityID || entity.EntityType != kind {
		return nil, pgx.ErrNoRows
	}
	if owner != 0 && owner != submitter {
		if _, err = loadVisibleLocalizationSubject(context.WithValue(ctx, ownedLocalizationRouteKey{}, ""), tx, snapshot.SubjectPublicID); err != nil {
			return nil, err
		}
	}
	var published *int64
	err = tx.QueryRow(ctx, `select published_revision_id from content_localizations
        where subject_id=$1 and subject_type=$2 and locale=$3 for update`, entity.EntityID, kind, normalizeContentLocale(snapshot.Locale)).Scan(&published)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return published, err
}

type localePreferenceKey struct{}
type localePreference struct {
	once               sync.Once
	owner              int64
	primary, secondary string
}

var localePreferenceFailures atomic.Uint64

var errTranslationSourceChanged = errors.New("translation source changed")

func (s *Server) selectedLocalizationBody(w http.ResponseWriter, r *http.Request, e catalogEntityLocalizationSet, l *catalogLocalizationPayload) bool {
	err := s.db.QueryRow(r.Context(), `select content_markdown from content_localizations where subject_id=$1 and subject_type=$2 and locale=$3 and revision_no=$4 and review_status='approved'`, e.EntityID, e.EntityType, l.Locale, l.RevisionNo).Scan(&l.ContentMarkdown)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, 409, errTranslationSourceChanged.Error())
		return false
	}
	if err != nil {
		reviewReadError(w, err, "selected localization")
		return false
	}
	return true
}
func checkTranslationPlanTx(ctx context.Context, tx pgx.Tx, e catalogEntityLocalizationSet, source catalogLocalizationPayload, target string) (*catalogLocalizationPayload, error) {
	var item catalogLocalizationPayload
	err := tx.QueryRow(ctx, `select l.locale,l.name,l.summary,l.content_markdown,l.provenance,l.source_locale,l.editable,l.review_status,l.revision_no,r.public_id,l.updated_at
 from content_localizations l left join content_revisions r on r.id=l.published_revision_id
 where l.subject_id=$1 and l.subject_type=$2 and l.locale=$3 and l.review_status='approved' for share of l`, e.EntityID, e.EntityType, target).Scan(&item.Locale, &item.Name, &item.Summary, &item.ContentMarkdown, &item.Provenance, &item.SourceLocale, &item.Editable, &item.ReviewStatus, &item.RevisionNo, &item.PublishedRevisionID, &item.UpdatedAt)
	if err == nil {
		return &item, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	var rev int64
	err = tx.QueryRow(ctx, `select revision_no from content_localizations where subject_id=$1 and subject_type=$2 and locale=$3 and review_status='approved' for share`, e.EntityID, e.EntityType, source.Locale).Scan(&rev)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && rev != source.RevisionNo {
		return nil, errTranslationSourceChanged
	}
	return nil, err
}
