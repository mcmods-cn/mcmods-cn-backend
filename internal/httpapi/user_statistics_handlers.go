package httpapi

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

type userStatisticsRange struct {
	Code      string
	StartDate *time.Time
}

type userStatisticsActivity struct {
	ActionCount          int64            `json:"actionCount"`
	ViewCount            int64            `json:"viewCount"`
	EditCount            int64            `json:"editCount"`
	CreateCount          int64            `json:"createCount"`
	DeleteCount          int64            `json:"deleteCount"`
	MarkdownAddedBytes   int64            `json:"markdownAddedBytes"`
	MarkdownDeletedBytes int64            `json:"markdownDeletedBytes"`
	MarkdownChangedBytes int64            `json:"markdownChangedBytes"`
	MarkdownNetBytes     int64            `json:"markdownNetBytes"`
	ActiveDays           int64            `json:"activeDays"`
	ActionCounts         map[string]int64 `json:"actionCounts"`
	FirstActivityAt      *time.Time       `json:"firstActivityAt,omitempty"`
	LastActivityAt       *time.Time       `json:"lastActivityAt,omitempty"`
	LastEditAt           *time.Time       `json:"lastEditAt,omitempty"`
	LastCommentAt        *time.Time       `json:"lastCommentAt,omitempty"`
}

type userContentCreationStatistics struct {
	ContentType string `json:"contentType"`
	Total       int64  `json:"total"`
	Existing    int64  `json:"existing"`
	Approved    int64  `json:"approved"`
	Pending     int64  `json:"pending"`
	Rejected    int64  `json:"rejected"`
}

type userEditReviewStatistics struct {
	Total             int64      `json:"total"`
	Approved          int64      `json:"approved"`
	Pending           int64      `json:"pending"`
	Rejected          int64      `json:"rejected"`
	Other             int64      `json:"other"`
	EditedObjectCount int64      `json:"editedObjectCount"`
	RevisionCount     int64      `json:"revisionCount"`
	LastEditAt        *time.Time `json:"lastEditAt,omitempty"`
}

type userCommunityStatistics struct {
	Comments                int64      `json:"comments"`
	Replies                 int64      `json:"replies"`
	AcceptedAnswers         int64      `json:"acceptedAnswers"`
	LikesGiven              int64      `json:"likesGiven"`
	LikesReceived           int64      `json:"likesReceived"`
	Favorites               int64      `json:"favorites"`
	Followers               int64      `json:"followers"`
	Following               int64      `json:"following"`
	Reports                 int64      `json:"reports"`
	EffectiveReports        int64      `json:"effectiveReports"`
	HiddenOrDeletedComments int64      `json:"hiddenOrDeletedComments"`
	LastCommentAt           *time.Time `json:"lastCommentAt,omitempty"`
}

type userStatisticsResponse struct {
	UserID              string                          `json:"userId"`
	Range               string                          `json:"range"`
	Full                bool                            `json:"full"`
	RegisteredDays      int64                           `json:"registeredDays"`
	LastLoginAt         *time.Time                      `json:"lastLoginAt,omitempty"`
	TotalActiveDays     int64                           `json:"totalActiveDays"`
	Recent7ActiveDays   int64                           `json:"recent7ActiveDays"`
	Recent30ActiveDays  int64                           `json:"recent30ActiveDays"`
	CurrentActiveStreak int                             `json:"currentActiveStreak"`
	LongestActiveStreak int                             `json:"longestActiveStreak"`
	Cumulative          *userStatisticsActivity         `json:"cumulative,omitempty"`
	SelectedRange       *userStatisticsActivity         `json:"selectedRange,omitempty"`
	ContentCreation     []userContentCreationStatistics `json:"contentCreation"`
	EditReviews         *userEditReviewStatistics       `json:"editReviews,omitempty"`
	Community           userCommunityStatistics         `json:"community"`
	Level               userLevelSummary                `json:"level"`
	ExperienceSources   map[string]int64                `json:"experienceSources,omitempty"`
}

type userStatisticsTotalsQuerier interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

func parseUserStatisticsRange(value string, now time.Time) (userStatisticsRange, error) {
	value = strings.ToLower(strings.TrimSpace(value))
	if value == "" {
		value = "all"
	}
	days := 0
	switch value {
	case "all":
	case "7d":
		days = 7
	case "30d":
		days = 30
	case "90d":
		days = 90
	case "1y":
		days = 365
	default:
		return userStatisticsRange{}, errors.New("statistics range is not allowed")
	}
	result := userStatisticsRange{Code: value}
	if days > 0 {
		start := now.UTC().Truncate(24*time.Hour).AddDate(0, 0, -(days - 1))
		result.StartDate = &start
	}
	return result, nil
}

func (s *Server) myUserStatistics(w http.ResponseWriter, r *http.Request) {
	s.writeUserStatistics(w, r, currentClaims(r).Subject, currentClaims(r).PublicSubject, true)
}

func (s *Server) publicUserStatistics(w http.ResponseWriter, r *http.Request) {
	identity, ok := s.pathUserIdentity(w, r)
	if !ok {
		return
	}
	claims := currentClaims(r)
	full := claims.Subject == identity.InternalID || claimsAllow(claims, "user.read") || claimsAllow(claims, "admin.*")
	s.writeUserStatistics(w, r, identity.InternalID, identity.PublicID, full)
}

func (s *Server) writeUserStatistics(w http.ResponseWriter, r *http.Request, userID int64, publicID string, full bool) {
	now := time.Now().UTC()
	statisticsRange, err := parseUserStatisticsRange(r.URL.Query().Get("range"), now)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	var status string
	var createdAt time.Time
	var lastLoginAt *time.Time
	if err = s.db.QueryRow(r.Context(), `select status,created_at,last_login_at from users where id=$1`, userID).Scan(&status, &createdAt, &lastLoginAt); err == pgx.ErrNoRows || status == "deleted" {
		writeError(w, http.StatusNotFound, "user not found")
		return
	} else if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load user statistics")
		return
	}
	response := userStatisticsResponse{
		UserID: publicID, Range: statisticsRange.Code, Full: full,
		RegisteredDays:  max(int64(1), int64(now.Sub(createdAt).Hours()/24)+1),
		ContentCreation: []userContentCreationStatistics{}, ExperienceSources: map[string]int64{},
	}
	response.Level, err = s.loadUserLevelSummary(r.Context(), userID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load user level")
		return
	}
	if err = s.loadUserPublicStatistics(r, userID, full, &response); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load public user statistics")
		return
	}
	if !full {
		response.RegisteredDays = 0
		response.LastLoginAt = nil
		response.ExperienceSources = nil
		response.Community.HiddenOrDeletedComments = 0
		response.Community.LastCommentAt = nil
		writeJSON(w, http.StatusOK, response)
		return
	}
	response.LastLoginAt = lastLoginAt
	if err = s.loadUserPrivateStatistics(r, userID, statisticsRange, now, &response); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load private user statistics")
		return
	}
	writeJSON(w, http.StatusOK, response)
}

const positiveReactions = ` from comment_reactions r join comments c on c.id=r.comment_id
 where r.reaction in ('thumbs_up','heart') and c.status='published' and c.author_id<>r.user_id `
const receivedLikesSQL = `(select count(*)` + positiveReactions + `and c.author_id=$1)`
const activeFollowersSQL = `(select count(*) from user_follows f join users u on u.id=f.follower_id where f.followed_id=$1 and u.status='active')`
const activeFollowingSQL = `(select count(*) from user_follows f join users u on u.id=f.followed_id where f.follower_id=$1 and u.status='active')`

func favoriteCountSQL(private bool) string {
	base := `(select count(*) from favorite_collection_items item join favorite_collections collection on collection.id=item.collection_id `
	if private {
		return base + ` where collection.user_id=$1)`
	}
	return base + favoriteTargetJoinsSQL + ` where collection.user_id=$1 and collection.is_public and route.id is not null and ` + favoriteTargetVisibilitySQL("0", "false") + `)`
}
func (s *Server) loadUserPublicStatistics(r *http.Request, userID int64, full bool, response *userStatisticsResponse) error {
	visibility := ""
	if !full {
		visibility = " and current_exists and review_status='approved'"
	}
	rows, err := s.db.Query(r.Context(), `select content_type,count(*),count(*) filter(where current_exists),
		count(*) filter(where review_status='approved'),count(*) filter(where review_status='pending'),count(*) filter(where review_status='rejected')
		from user_content_creation_facts where user_id=$1`+visibility+` group by content_type order by content_type`, userID)
	if err != nil {
		return err
	}
	for rows.Next() {
		var item userContentCreationStatistics
		if err = rows.Scan(&item.ContentType, &item.Total, &item.Existing, &item.Approved, &item.Pending, &item.Rejected); err != nil {
			rows.Close()
			return err
		}
		response.ContentCreation = append(response.ContentCreation, item)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	return s.db.QueryRow(r.Context(), `select
		count(*) filter(where comment.status='published' and comment.parent_id is null),
		count(*) filter(where comment.status='published' and comment.parent_id is not null),
		count(*) filter(where comment.status in ('hidden','deleted','spam')),
		max(comment.created_at) filter(where comment.status='published'),
		(select count(*) from community_posts post join comments answer on answer.id=post.accepted_comment_id where answer.author_id=$1),
		(select count(*)`+positiveReactions+`and r.user_id=$1),`+receivedLikesSQL+`,`+favoriteCountSQL(full)+`,`+activeFollowersSQL+`,`+activeFollowingSQL+`
 from comments comment where comment.author_id=$1`, userID).Scan(
		&response.Community.Comments, &response.Community.Replies, &response.Community.HiddenOrDeletedComments,
		&response.Community.LastCommentAt, &response.Community.AcceptedAnswers, &response.Community.LikesGiven,
		&response.Community.LikesReceived, &response.Community.Favorites, &response.Community.Followers, &response.Community.Following)
}

func (s *Server) loadUserPrivateStatistics(r *http.Request, userID int64, statisticsRange userStatisticsRange, now time.Time, response *userStatisticsResponse) error {
	result, err := s.queryUserActivityStatistics(r, userID, statisticsRange.StartDate, now)
	if err != nil {
		return err
	}
	response.Cumulative = &result.all
	response.SelectedRange = &result.selected
	if statisticsRange.StartDate == nil {
		response.SelectedRange = response.Cumulative
	}
	response.TotalActiveDays = result.all.ActiveDays
	response.Recent7ActiveDays = result.recent7
	response.Recent30ActiveDays = result.recent30
	response.CurrentActiveStreak = result.current
	response.LongestActiveStreak = result.longest
	editReviews := &userEditReviewStatistics{}
	err = s.db.QueryRow(r.Context(), `select count(*),count(*) filter(where status='approved'),count(*) filter(where status='pending'),
		count(*) filter(where status='rejected'),count(*) filter(where status in ('conflicted','withdrawn')),
		count(distinct (entity_type,entity_id)) filter(where entity_id is not null),count(distinct proposed_revision_id),max(submitted_at)
		from change_requests where submitted_by=$1`, userID).Scan(&editReviews.Total, &editReviews.Approved, &editReviews.Pending,
		&editReviews.Rejected, &editReviews.Other, &editReviews.EditedObjectCount, &editReviews.RevisionCount, &editReviews.LastEditAt)
	if err != nil {
		return err
	}
	response.EditReviews = editReviews
	if err = s.db.QueryRow(r.Context(), `select count(*),count(*) filter(where status='resolved_valid') from reports where reporter_id=$1`, userID).
		Scan(&response.Community.Reports, &response.Community.EffectiveReports); err != nil {
		return err
	}
	rows, err := s.db.Query(r.Context(), `select reason,coalesce(sum(amount_delta),0) from experience_transactions where user_id=$1 group by reason order by reason`, userID)
	if err != nil {
		return err
	}
	for rows.Next() {
		var reason string
		var amount int64
		if err = rows.Scan(&reason, &amount); err != nil {
			rows.Close()
			return err
		}
		response.ExperienceSources[reason] = amount
	}
	rows.Close()
	return rows.Err()
}

type activitySummary struct {
	all, selected     userStatisticsActivity
	recent7, recent30 int64
	current, longest  int
}

func (a *userStatisticsActivity) activityTargets() []any {
	return []any{&a.ActionCount, &a.ViewCount, &a.EditCount, &a.CreateCount, &a.DeleteCount, &a.MarkdownAddedBytes, &a.MarkdownDeletedBytes, &a.ActiveDays, &a.FirstActivityAt, &a.LastActivityAt}
}
func (s *Server) queryUserActivityStatistics(r *http.Request, userID int64, start *time.Time, now time.Time) (activitySummary, error) {
	result, err := readActivitySummary(r.Context(), s.db, userID, start, now)
	if err != nil {
		return result, err
	}
	result.all.LastEditAt, result.all.LastCommentAt, err = loadUserLatestActivityTimes(r.Context(), s.db, userID)
	result.selected.LastEditAt = activityTimeInRange(result.all.LastEditAt, start, now)
	result.selected.LastCommentAt = activityTimeInRange(result.all.LastCommentAt, start, now)
	return result, err
}
func readActivitySummary(ctx context.Context, q userStatisticsTotalsQuerier, userID int64, start *time.Time, now time.Time) (activitySummary, error) {
	var result activitySummary
	targets := append(result.all.activityTargets(), result.selected.activityTargets()...)
	targets = append(targets, &result.recent7, &result.recent30, &result.current, &result.longest, &result.all.ActionCounts, &result.selected.ActionCounts)
	err := q.QueryRow(ctx, `with days as materialized (
 select *,($2::date is null or stat_date>=$2) selected from user_statistics_daily where user_id=$1
 ), stretches as (
 select max(stat_date) last_day,count(*) n from (
 select stat_date,stat_date-(row_number() over(order by stat_date))::int island from days where action_count>0) d group by island
 ), actions as (
 select key,sum(value::bigint) n,sum(value::bigint) filter(where selected) part
 from days cross join lateral jsonb_each_text(action_counts) group by key
 )
 select coalesce(sum(action_count),0),coalesce(sum(view_count),0),coalesce(sum(edit_count),0),
 coalesce(sum(create_count),0),coalesce(sum(delete_count),0),coalesce(sum(markdown_added_bytes),0),
 coalesce(sum(markdown_deleted_bytes),0),count(*) filter(where action_count>0),min(first_activity_at),max(last_activity_at),
 coalesce(sum(action_count) filter(where selected),0),coalesce(sum(view_count) filter(where selected),0),coalesce(sum(edit_count) filter(where selected),0),
 coalesce(sum(create_count) filter(where selected),0),coalesce(sum(delete_count) filter(where selected),0),coalesce(sum(markdown_added_bytes) filter(where selected),0),
 coalesce(sum(markdown_deleted_bytes) filter(where selected),0),count(*) filter(where selected and action_count>0),min(first_activity_at) filter(where selected),max(last_activity_at) filter(where selected),
 count(*) filter(where action_count>0 and stat_date between $3::date-6 and $3),count(*) filter(where action_count>0 and stat_date between $3::date-29 and $3),
 coalesce((select n from stretches where last_day between $3::date-1 and $3 order by last_day desc limit 1),0),
 coalesce((select max(n) from stretches),0),
 coalesce((select jsonb_object_agg(key,n) from actions),'{}'),coalesce((select jsonb_object_agg(key,part) from actions where part is not null),'{}')
 from days`, userID, start, now.UTC().Truncate(24*time.Hour)).Scan(targets...)
	if err != nil {
		return result, err
	}
	for _, a := range []*userStatisticsActivity{&result.all, &result.selected} {
		a.MarkdownChangedBytes = a.MarkdownAddedBytes + a.MarkdownDeletedBytes
		a.MarkdownNetBytes = a.MarkdownAddedBytes - a.MarkdownDeletedBytes
	}
	return result, nil
}
func loadUserLatestActivityTimes(ctx context.Context, query userStatisticsTotalsQuerier, userID int64) (*time.Time, *time.Time, error) {
	var lastEditAt, lastCommentAt *time.Time
	err := query.QueryRow(ctx, `select last_edit_at,last_comment_at from user_statistics_totals where user_id=$1`, userID).
		Scan(&lastEditAt, &lastCommentAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	return lastEditAt, lastCommentAt, nil
}

func activityTimeInRange(v, start *time.Time, now time.Time) *time.Time {
	if v == nil || start != nil && v.Before(*start) || v.After(now) {
		return nil
	}
	return v
}
