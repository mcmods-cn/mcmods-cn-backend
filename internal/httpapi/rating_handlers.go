package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"mcmods-cn-backend/internal/activity"
)

const ratingMessageLimit = 2000

type ratingDimensionDefinition struct {
	Code string `json:"code"`
}

type ratingDimensionSummary struct {
	Code    string  `json:"code"`
	Average float64 `json:"average"`
	Count   int64   `json:"count"`
}

type ratingEngagementSummary struct {
	Views     int64 `json:"views"`
	Downloads int64 `json:"downloads"`
	Favorites int64 `json:"favorites"`
	Comments  int64 `json:"comments"`
}

type ratingItemResponse struct {
	ID           int64          `json:"-"`
	PublicID     string         `json:"id"`
	AuthorID     string         `json:"authorId,omitempty"`
	AuthorName   string         `json:"authorName,omitempty"`
	AuthorAvatar string         `json:"authorAvatar,omitempty"`
	OverallScore int            `json:"overallScore"`
	Scores       map[string]int `json:"scores"`
	Message      string         `json:"message"`
	CreatedAt    time.Time      `json:"createdAt"`
	UpdatedAt    time.Time      `json:"updatedAt"`
}

type ratingSummaryResponse struct {
	PublishedReviewCount int64                    `json:"publishedReviewCount"`
	IncludedRatingCount  int64                    `json:"includedRatingCount"`
	TargetType           string                   `json:"targetType"`
	TargetID             string                   `json:"targetId"`
	OverallAverage       float64                  `json:"overallAverage"`
	RatingCount          int64                    `json:"ratingCount"`
	Dimensions           []ratingDimensionSummary `json:"dimensions"`
	HeatScore            float64                  `json:"heatScore"`
	HeatComponents       ratingHeatComponents     `json:"heatComponents"`
	Engagement           ratingEngagementSummary  `json:"engagement"`
	CanRate              bool                     `json:"canRate"`
	CanViewReviews       bool                     `json:"canViewReviews"`
	MyRating             *ratingItemResponse      `json:"myRating,omitempty"`
}

type ratingHeatComponents struct {
	LongTerm      float64 `json:"longTerm"`
	Trend         float64 `json:"trend"`
	EffectiveView float64 `json:"effectiveView"`
	Promotion     float64 `json:"promotion"`
	Quality       float64 `json:"quality"`
	NewProject    float64 `json:"newProject"`
}

type ratingListResponse struct {
	Items      []ratingItemResponse `json:"items"`
	Limit      int                  `json:"limit"`
	HasMore    bool                 `json:"hasMore"`
	NextCursor string               `json:"nextCursor"`
}

type ratingUpsertRequest struct {
	OverallScore int            `json:"overallScore"`
	Scores       map[string]int `json:"scores"`
	Message      string         `json:"message"`
}

type rateableTarget struct {
	RouteID    int64
	InternalID int64
	Type       string
	PublicID   string
}

var ratingDimensions = map[string][]ratingDimensionDefinition{
	"mod":              dimensions("content", "fun", "utility", "balance", "stability", "compatibility", "usability", "completeness"),
	"modpack":          dimensions("content_richness", "gameplay_design", "quest_design", "balance", "difficulty_fairness", "performance_optimization", "stability", "completeness"),
	"plugin":           dimensions("utility", "functionality", "usability", "stability", "compatibility", "performance", "configurability", "completeness"),
	"addon":            dimensions("content_richness", "production_quality", "style_consistency", "utility", "balance", "compatibility", "performance", "completeness"),
	"shader_pack":      dimensions("visual_presentation", "style", "performance", "compatibility", "stability", "configurability", "scene_adaptability"),
	"resource_pack":    dimensions("visual_quality", "style", "style_consistency", "coverage", "compatibility", "performance", "utility"),
	"datapack":         dimensions("gameplay", "creativity", "utility", "balance", "stability", "compatibility", "performance", "completeness"),
	"map":              dimensions("gameplay_design", "scene_design", "art_quality", "creativity", "difficulty_fairness", "guidance", "stability", "completeness"),
	"minecraft_server": dimensions("gameplay_quality", "content_richness", "stability", "smoothness", "fairness", "community", "management", "operations"),
}

func dimensions(codes ...string) []ratingDimensionDefinition {
	result := make([]ratingDimensionDefinition, 0, len(codes))
	for _, code := range codes {
		result = append(result, ratingDimensionDefinition{Code: code})
	}
	return result
}

func normalizeRatingTargetType(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	if _, ok := ratingDimensions[value]; ok {
		return value
	}
	return ""
}

func (s *Server) ratingSummary(w http.ResponseWriter, r *http.Request) {
	target, err := s.resolveRateableTarget(r.Context(), r.PathValue("targetType"), r.PathValue("publicId"))
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "rating target not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to resolve rating target")
		return
	}
	response, err := s.loadRatingSummary(r.Context(), target, currentClaims(r).Subject)
	if errors.Is(err, pgx.ErrNoRows) {
		if err = s.ensurePopularityStats(r.Context(), target.RouteID); err == nil {
			response, err = s.loadRatingSummary(r.Context(), target, currentClaims(r).Subject)
		}
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load rating summary")
		return
	}
	claims := currentClaims(r)
	response.CanRate = claimsAllow(claims, "rating.create")
	response.CanViewReviews = claimsAllow(claims, "rating.read")
	writeJSON(w, http.StatusOK, response)
}

func (s *Server) ratingItem(w http.ResponseWriter, r *http.Request) {
	target, err := s.resolveRateableTarget(r.Context(), r.PathValue("targetType"), r.PathValue("publicId"))
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "rating target not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to resolve rating target")
		return
	}
	var request ratingUpsertRequest
	if r.Method != http.MethodDelete {
		if err = decodeJSON(r, &request); err != nil {
			writeError(w, http.StatusBadRequest, "rating payload is invalid")
			return
		}
		request.Message = strings.TrimSpace(request.Message)
		if err = validateRatingRequest(target.Type, request); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to begin rating change")
		return
	}
	defer tx.Rollback(r.Context())
	authorID := currentClaims(r).Subject
	// This key also serializes the first rating, when there is no row to lock.
	if err = lockContentAggregateTx(r.Context(), tx, "rating", fmt.Sprintf("%d:%d", target.RouteID, authorID)); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to lock rating")
		return
	}
	if r.Method == http.MethodDelete {
		deleteRating(w, r, tx, target)
		return
	}
	previous, published, err := readOwnRating(r.Context(), tx, target.RouteID, authorID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		writeError(w, 500, "failed to load rating")
		return
	}
	if published && previous.OverallScore == request.OverallScore && previous.Message == request.Message && maps.Equal(previous.Scores, request.Scores) {
		skipRequestActivity(r)
		writeJSON(w, 200, previous)
		return
	}
	var created bool
	var item ratingItemResponse
	// The BEFORE triggers update popularity facts. MERGE runs only the trigger
	// for the chosen action, including when a concurrent writer created the row.
	err = tx.QueryRow(r.Context(), `merge into content_ratings as rating
		using (values ($1::bigint,$2::bigint)) as input(route_id,user_id)
		on rating.object_route_id=input.route_id and rating.author_id=input.user_id
		when matched then update set overall_score=$3,message=$4,status='published',updated_at=now()
		when not matched then insert(object_route_id,author_id,overall_score,message) values(input.route_id,input.user_id,$3,$4)
		returning merge_action()='INSERT',rating.id,rating.public_id,rating.overall_score,rating.message,rating.created_at,rating.updated_at`,
		target.RouteID, authorID, request.OverallScore, request.Message).
		Scan(&created, &item.ID, &item.PublicID, &item.OverallScore, &item.Message, &item.CreatedAt, &item.UpdatedAt)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to save rating")
		return
	}
	if previous == nil || !maps.Equal(previous.Scores, request.Scores) {
		codes := make([]string, 0, len(request.Scores))
		scores := make([]int16, 0, len(request.Scores))
		for _, d := range ratingDimensions[target.Type] {
			codes = append(codes, d.Code)
			scores = append(scores, int16(request.Scores[d.Code]))
		}
		if _, err = tx.Exec(r.Context(), `with removed as (
            delete from content_rating_scores where rating_id=$1 and not (dimension_code=any($2::text[]))
        ) insert into content_rating_scores(rating_id,dimension_code,score)
        select $1,code,value from unnest($2::text[],$3::smallint[]) as input(code,value)
        on conflict(rating_id,dimension_code) do update set score=excluded.score
        where content_rating_scores.score is distinct from excluded.score`, item.ID, codes, scores); err != nil {
			writeError(w, 500, "failed to save rating dimensions")
			return
		}
	}
	actionID := activity.ActionEdit
	if created {
		actionID = activity.ActionCreate
	}
	if err = activity.EnqueueDurableTx(r.Context(), tx, activity.Event{UserID: authorID, ActionID: actionID,
		ObjectTypeID: activity.ObjectRating, ObjectPublicID: target.PublicID}); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to persist rating activity")
		return
	}
	if err = tx.Commit(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to commit rating")
		return
	}
	item.Scores = request.Scores
	skipRequestActivity(r)
	writeJSON(w, http.StatusOK, item)
}

func deleteRating(w http.ResponseWriter, r *http.Request, tx pgx.Tx, target rateableTarget) {
	result, err := tx.Exec(r.Context(), `delete from content_ratings where object_route_id=$1 and author_id=$2`,
		target.RouteID, currentClaims(r).Subject)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to delete rating")
		return
	}
	if result.RowsAffected() == 0 {
		writeError(w, http.StatusNotFound, "rating not found")
		return
	}
	if err = activity.EnqueueDurableTx(r.Context(), tx, activity.Event{UserID: currentClaims(r).Subject, ActionID: activity.ActionDelete,
		ObjectTypeID: activity.ObjectRating, ObjectPublicID: target.PublicID}); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to persist rating activity")
		return
	}
	if err = tx.Commit(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to commit rating deletion")
		return
	}
	skipRequestActivity(r)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) ratingReviews(w http.ResponseWriter, r *http.Request) {
	target, err := s.resolveRateableTarget(r.Context(), r.PathValue("targetType"), r.PathValue("publicId"))
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "rating target not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to resolve rating target")
		return
	}
	page, err := parseRatingReviewPageRequest(r.URL.Query(), target)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	query, arguments := ratingReviewPageSQL(page)
	rows, err := s.db.Query(r.Context(), query, arguments...)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load ratings")
		return
	}
	defer rows.Close()
	pageRows := make([]ratingReviewPageRow, 0, page.Limit+1)
	for rows.Next() {
		var row ratingReviewPageRow
		if err = rows.Scan(&row.ID, &row.PublicID, &row.AuthorID, &row.AuthorName, &row.AuthorAvatar,
			&row.OverallScore, &row.Message, &row.CreatedAt, &row.UpdatedAt, &row.Scores); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to decode ratings")
			return
		}
		pageRows = append(pageRows, row)
	}
	if err = rows.Err(); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load ratings")
		return
	}
	rows.Close()
	hasMore := len(pageRows) > page.Limit
	if hasMore {
		pageRows = pageRows[:page.Limit]
	}
	items := make([]ratingItemResponse, 0, len(pageRows))
	for _, row := range pageRows {
		items = append(items, row.response())
	}
	ossConfig := s.ossConfigFromSettings(r.Context())
	avatarURLs := make([]string, len(items))
	for index := range items {
		avatarURLs[index] = items[index].AuthorAvatar
	}
	avatarURLs, err = s.resolveStoredOSSImageURLsWithConfig(r.Context(), ossConfig, avatarURLs)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to resolve rating author avatar")
		return
	}
	for index := range items {
		items[index].AuthorAvatar = avatarURLs[index]
	}
	nextCursor := ""
	if hasMore && len(pageRows) > 0 {
		nextCursor = ratingReviewNextCursor(page, pageRows[len(pageRows)-1])
	}
	// The bounded response exposes "hasMore" and "nextCursor" instead of a synchronous exact count.
	writeJSON(w, http.StatusOK, ratingListResponse{
		Items: items, Limit: page.Limit, HasMore: hasMore, NextCursor: nextCursor,
	})
}

func (s *Server) resolveRateableTarget(ctx context.Context, rawType, rawPublicID string) (rateableTarget, error) {
	return resolveRateableTargetWithQueryer(ctx, s.db, rawType, rawPublicID)
}

func resolveRateableTargetWithQueryer(ctx context.Context, query revisionQuery, rawType, rawPublicID string) (rateableTarget, error) {
	targetType := normalizeRatingTargetType(rawType)
	publicID := strings.ToLower(strings.TrimSpace(rawPublicID))
	if targetType == "" || !validCatalogPublicID(publicID) {
		return rateableTarget{}, pgx.ErrNoRows
	}
	var target rateableTarget
	target.Type = targetType
	target.PublicID = publicID
	if err := query.QueryRow(ctx, `select id,internal_id from public_routes where entity_type=$1 and public_id=$2`,
		targetType, publicID).Scan(&target.RouteID, &target.InternalID); err != nil {
		return rateableTarget{}, err
	}
	var status string
	var err error
	switch targetType {
	case "mod":
		err = query.QueryRow(ctx, `select review_status from mods where id=$1`, target.InternalID).Scan(&status)
	case "modpack":
		err = query.QueryRow(ctx, `select review_status from modpacks where id=$1`, target.InternalID).Scan(&status)
	case "minecraft_server":
		err = query.QueryRow(ctx, `select review_status from minecraft_servers where id=$1`, target.InternalID).Scan(&status)
	default:
		err = query.QueryRow(ctx, `select review_status from simple_projects where id=$1 and project_type=$2`,
			target.InternalID, targetType).Scan(&status)
	}
	if err != nil {
		return rateableTarget{}, err
	}
	if status != "approved" {
		return rateableTarget{}, pgx.ErrNoRows
	}
	return target, nil
}

func (s *Server) ensurePopularityStats(ctx context.Context, routeID int64) error {
	_, err := s.db.Exec(ctx, `with created as (
        insert into content_popularity_stats(object_route_id) values($1)
        on conflict(object_route_id) do nothing returning object_route_id)
        select enqueue_content_stats_refresh(object_route_id,true,true) from created`, routeID)
	return err
}

func (s *Server) loadRatingSummary(ctx context.Context, target rateableTarget, viewerID int64) (ratingSummaryResponse, error) {
	response := ratingSummaryResponse{TargetType: target.Type, TargetID: target.PublicID}
	var rawAverages []byte
	err := s.db.QueryRow(ctx, `select view_count,download_count,favorite_count,comment_count,rating_count,
		rating_average,dimension_averages,heat_score,long_term_score,trend_score,effective_view_score,
		promotion_score,quality_modifier,new_project_boost,
        (select count(*) from content_ratings where object_route_id=$1 and status='published')
		from content_popularity_stats where object_route_id=$1`, target.RouteID).
		Scan(&response.Engagement.Views, &response.Engagement.Downloads, &response.Engagement.Favorites,
			&response.Engagement.Comments, &response.RatingCount, &response.OverallAverage, &rawAverages, &response.HeatScore,
			&response.HeatComponents.LongTerm, &response.HeatComponents.Trend, &response.HeatComponents.EffectiveView,
			&response.HeatComponents.Promotion, &response.HeatComponents.Quality, &response.HeatComponents.NewProject, &response.PublishedReviewCount)
	response.IncludedRatingCount = response.RatingCount
	if err != nil {
		return response, err
	}
	averages := make(map[string]float64)
	if len(rawAverages) > 0 {
		if err = json.Unmarshal(rawAverages, &averages); err != nil {
			return response, err
		}
	}
	response.Dimensions = make([]ratingDimensionSummary, 0, len(ratingDimensions[target.Type]))
	for _, dimension := range ratingDimensions[target.Type] {
		response.Dimensions = append(response.Dimensions, ratingDimensionSummary{
			Code: dimension.Code, Average: averages[dimension.Code], Count: response.RatingCount,
		})
	}
	if viewerID > 0 {
		response.MyRating, err = s.loadOwnRating(ctx, target.RouteID, viewerID)
		if errors.Is(err, pgx.ErrNoRows) {
			response.MyRating, err = nil, nil
		}
	}
	return response, err
}

func (s *Server) loadOwnRating(ctx context.Context, routeID, userID int64) (*ratingItemResponse, error) {
	item, _, err := readOwnRating(ctx, s.db, routeID, userID)
	return item, err
}

const ratingDimensionScoresSQL = `coalesce((select jsonb_object_agg(dimension_code,score) from content_rating_scores where rating_id=r.id),'{}'::jsonb)`

func readOwnRating(ctx context.Context, q commentTargetQueryer, routeID, userID int64) (*ratingItemResponse, bool, error) {
	var item ratingItemResponse
	var published bool
	err := q.QueryRow(ctx, `select id,public_id,overall_score,message,created_at,updated_at,status='published',
        `+ratingDimensionScoresSQL+`
        from content_ratings r where object_route_id=$1 and author_id=$2`, routeID, userID).
		Scan(&item.ID, &item.PublicID, &item.OverallScore, &item.Message, &item.CreatedAt, &item.UpdatedAt, &published, &item.Scores)
	if err != nil {
		return nil, false, err
	}
	return &item, published, nil
}

func validateRatingRequest(targetType string, request ratingUpsertRequest) error {
	dimensions, ok := ratingDimensions[targetType]
	if !ok {
		return errors.New("rating target type is invalid")
	}
	if request.OverallScore < 1 || request.OverallScore > 5 {
		return errors.New("overall rating must be between 1 and 5")
	}
	if utf8.RuneCountInString(request.Message) > ratingMessageLimit {
		return errors.New("rating message is too long")
	}
	if len(request.Scores) != len(dimensions) {
		return errors.New("every rating dimension must be scored")
	}
	for _, dimension := range dimensions {
		value, exists := request.Scores[dimension.Code]
		if !exists || value < 1 || value > 5 {
			return errors.New("rating dimension scores must be between 1 and 5")
		}
	}
	return nil
}
