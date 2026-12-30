package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"mcmods-cn-backend/internal/progression"
)

var publicCardStatisticOptionKeys = []string{
	"comment_count", "reply_count", "received_likes", "mod_count", "plugin_count", "map_count",
	"server_count", "tutorial_count", "edit_count", "edit_bytes", "active_days", "accepted_answers",
	"favorite_count", "follower_count",
}

var publicCardStatisticKeys = stringSet(publicCardStatisticOptionKeys...)

type userLevelSummary struct {
	Level                 int     `json:"level"`
	Experience            int64   `json:"experience"`
	ExperienceInLevel     int64   `json:"experienceInLevel"`
	ExperienceToNextLevel int64   `json:"experienceToNextLevel"`
	LifetimeExperience    int64   `json:"lifetimeExperience"`
	ProgressPercent       float64 `json:"progressPercent"`
}

type publicCardStatistic struct {
	Key   string `json:"key"`
	Value int64  `json:"value"`
}

type publicUserCard struct {
	ID           string                 `json:"id"`
	Username     string                 `json:"username"`
	AvatarURL    string                 `json:"avatarUrl"`
	OnlineStatus publicOnlineStatus     `json:"onlineStatus"`
	Level        userLevelSummary       `json:"level"`
	Statistics   []*publicCardStatistic `json:"statistics"`
}

type publicCardMetrics struct {
	// Keep the v2 payload readable by older servers during a rolling deploy.
	// Current readers only use Values from the cache.
	Level  userLevelSummary `json:"level"`
	Values map[string]int64 `json:"values"`
}

// XP and the configured thresholds change independently of profile revisions.
// Read them with the account, even on a card cache hit.
const userLevelColumns = `coalesce((select experience from user_experience where user_id=account.id),0),
	coalesce((select total from user_lifetime_experience where user_id=account.id),0),
	coalesce((select level_thresholds from level_system_config where singleton),'{}'::bigint[])`

// Read the revision with the public slots. A failed Redis invalidation or
// a concurrent fill cannot make a pre-commit card visible under a new revision.
func publicUserCardCacheKey(userID int64, revision *int64) string {
	var version int64
	if revision != nil {
		version = *revision
	}
	return fmt.Sprintf("user-card:metrics:v2:%d:%d", userID, version)
}

func normalizePublicCardSlots(values []string) ([]string, error) {
	if len(values) != 6 {
		return nil, errors.New("exactly six public card statistic slots are required")
	}
	result := make([]string, 6)
	seen := map[string]bool{}
	for index, value := range values {
		if value == "" {
			continue
		}
		if !publicCardStatisticKeys[value] {
			return nil, errors.New("public card statistic is not allowed")
		}
		if seen[value] {
			return nil, errors.New("public card statistics cannot be duplicated")
		}
		seen[value] = true
		result[index] = value
	}
	return result, nil
}

func (s *Server) userCard(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	publicID := strings.ToLower(strings.TrimSpace(r.PathValue("id")))
	var userID int64
	response := publicUserCard{ID: publicID}
	var status string
	var slots []string
	var showOnline bool
	var revision *int64
	var thresholds []int64
	err := s.db.QueryRow(r.Context(), `select account.id,account.status,account.show_online_status,account.username,account.avatar_url,account.public_card_stat_slots,account.profile_revision_id,`+userLevelColumns+`
		from public_routes route join users account on account.id=route.internal_id
		where route.public_id=$1 and route.entity_type='user'`, publicID).Scan(&userID, &status, &showOnline, &response.Username, &response.AvatarURL, &slots, &revision,
		&response.Level.Experience, &response.Level.LifetimeExperience, &thresholds)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusBadRequest, "用户 ID 不正确")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load user card")
		return
	}
	if status == "deleted" {
		writeError(w, http.StatusNotFound, "user not found")
		return
	}
	response.Level.applyThresholds(thresholds)
	loader := func(ctx context.Context) ([]byte, error) {
		values, loadErr := s.loadPublicCardStatisticValues(ctx, userID, slots)
		if loadErr != nil {
			return nil, loadErr
		}
		return json.Marshal(publicCardMetrics{Level: response.Level, Values: values})
	}
	var raw []byte
	// Visibility may change independently of the author's profile revision.
	if s.cache.Config().UserCardCacheEnabled && !slices.Contains(slots, "favorite_count") {
		raw, err = s.cache.GetOrLoadTTL(r.Context(), publicUserCardCacheKey(userID, revision), s.cache.Config().UserCardTTL, loader)
	} else {
		raw, err = loader(r.Context())
	}
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "user not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load user card")
		return
	}
	var cached publicCardMetrics
	if err = json.Unmarshal(raw, &cached); err != nil {
		s.cache.Delete(r.Context(), publicUserCardCacheKey(userID, revision))
		writeError(w, http.StatusServiceUnavailable, "failed to decode user card cache")
		return
	}
	response.Statistics = make([]*publicCardStatistic, 6)
	for i, key := range slots[:min(len(slots), len(response.Statistics))] {
		if value, ok := cached.Values[key]; ok {
			response.Statistics[i] = &publicCardStatistic{Key: key, Value: value}
		}
	}
	onlineActive := false
	if showOnline {
		onlineActive = s.cache.UsersOnline(r.Context(), []int64{userID}, time.Now(), s.cache.Config().PresenceTTL)[userID]
	}
	response.OnlineStatus = mapPublicOnlineVisibility(showOnline, onlineActive)
	ossCfg := s.ossConfigFromSettings(r.Context())
	response.AvatarURL, err = s.resolveStoredOSSObjectAccessURLWithConfig(r.Context(), ossCfg, response.AvatarURL)
	if err != nil {
		writeError(w, http.StatusBadGateway, "failed to generate user avatar URL")
		return
	}
	writeJSON(w, http.StatusOK, response)
}

func (s *Server) loadUserLevelSummary(ctx context.Context, userID int64) (userLevelSummary, error) {
	var result userLevelSummary
	var thresholds []int64
	err := s.db.QueryRow(ctx, `select `+userLevelColumns+` from users account where account.id=$1`, userID).
		Scan(&result.Experience, &result.LifetimeExperience, &thresholds)
	if err != nil {
		return result, err
	}
	result.applyThresholds(thresholds)
	return result, nil
}

func (result *userLevelSummary) applyThresholds(thresholds []int64) {
	result.Level = progression.LevelForExperience(result.Experience, thresholds)
	levelStart := int64(0)
	if result.Level > 0 && result.Level-1 < len(thresholds) {
		levelStart = thresholds[result.Level-1]
	}
	result.ExperienceInLevel = max(int64(0), result.Experience-levelStart)
	if result.Level < len(thresholds) {
		levelEnd := thresholds[result.Level]
		result.ExperienceToNextLevel = max(int64(0), levelEnd-result.Experience)
		span := levelEnd - levelStart
		if span > 0 {
			result.ProgressPercent = float64(result.ExperienceInLevel) * 100 / float64(span)
		}
	} else {
		result.ExperienceToNextLevel = 0
		result.ProgressPercent = 100
	}
}

// Only constant SQL fragments are selectable. Aggregate related metrics
// together so six slots never require six scans of creation facts.
func (s *Server) loadPublicCardStatisticValues(ctx context.Context, userID int64, slots []string) (map[string]int64, error) {
	result := map[string]int64{}
	wanted := stringSet(slots...)
	queries := []string{}
	add := func(keys []string, sql string) {
		for _, key := range keys {
			if _, ok := wanted[key]; ok {
				queries = append(queries, sql)
				return
			}
		}
	}
	keys := publicCardStatisticOptionKeys
	add(keys[:2], `(select jsonb_build_object('comment_count',count(*) filter(where parent_id is null),'reply_count',count(*) filter(where parent_id is not null)) from comments where author_id=$1 and status='published')`)
	add(keys[2:3], `jsonb_build_object('received_likes',`+receivedLikesSQL+`)`)
	add(keys[3:8], `(select jsonb_build_object('mod_count',count(*) filter(where content_type='mod'),'plugin_count',count(*) filter(where content_type='plugin'),
 'map_count',count(*) filter(where content_type='map'),'server_count',count(*) filter(where content_type='server'),'tutorial_count',count(*) filter(where content_type='tutorial'))
 from user_content_creation_facts where user_id=$1 and current_exists and review_status='approved')`)
	add(keys[8:10], `coalesce((select jsonb_build_object('edit_count',edit_count,'edit_bytes',markdown_added_bytes+markdown_deleted_bytes) from user_statistics_totals where user_id=$1),'{}')`)
	add(keys[10:11], `jsonb_build_object('active_days',(select count(*) from user_statistics_daily where user_id=$1 and action_count>0))`)
	add(keys[11:12], `jsonb_build_object('accepted_answers',(select count(*) from community_posts post join comments c on c.id=post.accepted_comment_id where c.author_id=$1))`)
	add(keys[12:13], `jsonb_build_object('favorite_count',`+favoriteCountSQL(false)+`)`)
	add(keys[13:14], `jsonb_build_object('follower_count',`+activeFollowersSQL+`)`)
	if len(queries) == 0 {
		return result, nil
	}
	err := s.db.QueryRow(ctx, "select "+strings.Join(queries, " || "), userID).Scan(&result)
	for _, key := range slots {
		if _, ok := publicCardStatisticKeys[key]; ok {
			if _, found := result[key]; !found {
				result[key] = 0
			}
		}
	}
	return result, err
}
