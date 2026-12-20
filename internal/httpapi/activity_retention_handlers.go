package httpapi

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"mcmods-cn-backend/internal/activitycatalog"
	"mcmods-cn-backend/internal/database"
	"mcmods-cn-backend/internal/lifecycle"
)

const activityRetentionSettingKey = "activity.retention"

const maxActivityCleanupPreviewEvents = int64(100000)

var errActivityCleanupLookup = errors.New("failed to resolve activity cleanup filter")

var activityActionIDs = activitycatalog.ActionIDs()

var activityObjectTypeIDs = activitycatalog.ObjectTypeIDs()

var activityObjectRouteTypes = map[string]string{
	"server": "minecraft_server",
}

type activityRetentionPolicy struct {
	Enabled       bool `json:"enabled"`
	AllowDelete   bool `json:"allowDelete"`
	RetentionDays int  `json:"retentionDays"`
	BatchSize     int  `json:"batchSize"`
}

type activityRetentionConfig struct {
	Enabled            bool                               `json:"enabled"`
	RunIntervalMinutes int                                `json:"runIntervalMinutes"`
	Default            activityRetentionPolicy            `json:"default"`
	Actions            map[string]activityRetentionPolicy `json:"actions"`
}

type activityObjectFilter struct {
	Type string `json:"type"`
	ID   string `json:"id"`
}

type activityCleanupFilterRequest struct {
	Users       []string               `json:"users"`
	Objects     []activityObjectFilter `json:"objects"`
	ObjectTypes []string               `json:"objectTypes"`
	Actions     []string               `json:"actions"`
	From        string                 `json:"from"`
	To          string                 `json:"to"`
}

type normalizedActivityCleanupFilter struct {
	MembershipVersion int                          `json:"membershipVersion,omitempty"`
	EventIDs          []int64                      `json:"eventIds,omitempty"`
	UserIDs           []int64                      `json:"userIds,omitempty"`
	ObjectRouteIDs    []int64                      `json:"objectRouteIds,omitempty"`
	ObjectTypeIDs     []int16                      `json:"objectTypeIds,omitempty"`
	ActionIDs         []int16                      `json:"actionIds,omitempty"`
	From              *time.Time                   `json:"from,omitempty"`
	To                *time.Time                   `json:"to,omitempty"`
	SnapshotBefore    time.Time                    `json:"snapshotBefore"`
	BatchSize         int                          `json:"batchSize"`
	Summary           activityCleanupFilterRequest `json:"summary"`
}

type activityCleanupExecuteRequest struct {
	PreviewID         string `json:"previewId"`
	ConfirmationToken string `json:"confirmationToken"`
	Confirmation      string `json:"confirmation"`
}

type activityCleanupPreviewSummary struct {
	EventIDs     []int64
	Total        int64
	ByAction     map[string]int64
	ByObjectType map[string]int64
	ByUser       map[string]int64
	Samples      []activityCleanupPreviewSample
}

type activityCleanupPreviewSample struct {
	ID         int64     `json:"id"`
	UserRef    string    `json:"user_ref"`
	Action     string    `json:"action"`
	ObjectType string    `json:"object_type"`
	ObjectRef  string    `json:"object_ref"`
	OccurredAt time.Time `json:"occurred_at"`
}

func defaultActivityRetentionConfig() activityRetentionConfig {
	return activityRetentionConfig{
		Enabled: false, RunIntervalMinutes: 60,
		Default: activityRetentionPolicy{Enabled: false, AllowDelete: false, RetentionDays: 365, BatchSize: 1000},
		Actions: map[string]activityRetentionPolicy{
			"view": {Enabled: true, AllowDelete: true, RetentionDays: 30, BatchSize: 2000},
		},
	}
}

func normalizeActivityRetentionConfig(config activityRetentionConfig) (activityRetentionConfig, error) {
	if config.RunIntervalMinutes == 0 {
		config.RunIntervalMinutes = 60
	}
	if config.RunIntervalMinutes < 10 || config.RunIntervalMinutes > 1440 {
		return config, errors.New("run interval must be between 10 and 1440 minutes")
	}
	normalize := func(policy activityRetentionPolicy) (activityRetentionPolicy, error) {
		if policy.RetentionDays == 0 {
			policy.RetentionDays = 365
		}
		if policy.BatchSize == 0 {
			policy.BatchSize = 1000
		}
		if policy.RetentionDays < 1 || policy.RetentionDays > 3650 {
			return policy, errors.New("retention days must be between 1 and 3650")
		}
		if policy.BatchSize < 100 || policy.BatchSize > 5000 {
			return policy, errors.New("cleanup batch size must be between 100 and 5000")
		}
		return policy, nil
	}
	var err error
	config.Default, err = normalize(config.Default)
	if err != nil {
		return config, err
	}
	if config.Actions == nil {
		config.Actions = map[string]activityRetentionPolicy{}
	}
	for action, policy := range config.Actions {
		if _, allowed := activityActionIDs[action]; !allowed {
			return config, fmt.Errorf("activity action %q is not allowed", action)
		}
		policy, err = normalize(policy)
		if err != nil {
			return config, fmt.Errorf("activity action %s: %w", action, err)
		}
		config.Actions[action] = policy
	}
	return config, nil
}

func (s *Server) getActivityRetentionConfig(w http.ResponseWriter, r *http.Request) {
	config, err := loadActivityRetentionConfig(r.Context(), s.db)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load activity retention configuration")
		return
	}
	actions := make([]string, 0, len(activityActionIDs))
	for action := range activityActionIDs {
		actions = append(actions, action)
	}
	objectTypes := make([]string, 0, len(activityObjectTypeIDs))
	for objectType := range activityObjectTypeIDs {
		objectTypes = append(objectTypes, objectType)
	}
	sort.Strings(actions)
	sort.Strings(objectTypes)
	writeJSON(w, http.StatusOK, map[string]any{"config": config, "actions": actions, "objectTypes": objectTypes})
}

func (s *Server) updateActivityRetentionConfig(w http.ResponseWriter, r *http.Request) {
	var config activityRetentionConfig
	if err := decodeJSON(r, &config); err != nil {
		writeError(w, http.StatusBadRequest, "invalid activity retention configuration")
		return
	}
	config, err := normalizeActivityRetentionConfig(config)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, 500, "failed to start activity retention update")
		return
	}
	defer tx.Rollback(r.Context())
	if err = lockActivityRetentionPolicyTx(r.Context(), tx); err != nil {
		writeError(w, 500, "failed to lock activity retention policy")
		return
	}
	raw, _ := json.Marshal(config)
	_, err = tx.Exec(r.Context(), `insert into system_settings(key,value,updated_by,updated_at) values($1,$2::jsonb,$3,now())
		on conflict(key) do update set value=excluded.value,updated_by=excluded.updated_by,updated_at=now()`,
		activityRetentionSettingKey, raw, currentClaims(r).Subject)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to save activity retention configuration")
		return
	}
	if err = tx.Commit(r.Context()); err != nil {
		writeError(w, 500, "failed to save activity retention configuration")
		return
	}
	writeJSON(w, http.StatusOK, config)
}

// The setting row may not exist before the first configuration save.
func lockActivityRetentionPolicyTx(ctx context.Context, tx pgx.Tx) error {
	_, err := tx.Exec(ctx, `select pg_advisory_xact_lock(hashtextextended($1,0))`, activityRetentionSettingKey)
	return err
}

func loadActivityRetentionConfig(ctx context.Context, db activityRetentionQueryer) (activityRetentionConfig, error) {
	var raw []byte
	err := db.QueryRow(ctx, `select value from system_settings where key=$1`, activityRetentionSettingKey).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return defaultActivityRetentionConfig(), nil
	}
	if err != nil {
		return activityRetentionConfig{}, err
	}
	// A saved actions map replaces the installer defaults, including removed overrides.
	var config *activityRetentionConfig
	if err = json.Unmarshal(raw, &config); err != nil {
		return activityRetentionConfig{}, err
	}
	if config == nil {
		return activityRetentionConfig{}, errors.New("activity retention configuration must be an object")
	}
	return normalizeActivityRetentionConfig(*config)
}

func parseCleanupBoundary(value string) (*time.Time, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil, nil
	}
	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return nil, errors.New("cleanup time boundaries must use RFC3339 with a timezone")
	}
	parsed = parsed.UTC()
	return &parsed, nil
}

func (s *Server) normalizeActivityCleanupFilter(ctx context.Context, request activityCleanupFilterRequest, snapshotBefore time.Time) (normalizedActivityCleanupFilter, error) {
	if len(request.Users) > 50 || len(request.Objects) > 100 || len(request.Actions) > len(activityActionIDs) || len(request.ObjectTypes) > len(activityObjectTypeIDs) {
		return normalizedActivityCleanupFilter{}, errors.New("too many cleanup filter values")
	}
	result := normalizedActivityCleanupFilter{SnapshotBefore: snapshotBefore.UTC(), BatchSize: 1000, Summary: request}
	result.Summary.Actions = nil
	var err error
	result.From, err = parseCleanupBoundary(request.From)
	if err != nil {
		return result, err
	}
	result.To, err = parseCleanupBoundary(request.To)
	if err != nil {
		return result, err
	}
	if result.From != nil && result.To != nil && result.From.After(*result.To) {
		return result, errors.New("cleanup start time cannot be after end time")
	}
	seenStrings := map[string]bool{}
	for _, action := range request.Actions {
		action = strings.ToLower(strings.TrimSpace(action))
		id, ok := activityActionIDs[action]
		if !ok {
			return result, fmt.Errorf("activity action %q is not allowed", action)
		}
		if !seenStrings["a:"+action] {
			result.ActionIDs = append(result.ActionIDs, id)
			result.Summary.Actions = append(result.Summary.Actions, action)
			seenStrings["a:"+action] = true
		}
	}
	for _, objectType := range request.ObjectTypes {
		objectType = strings.ToLower(strings.TrimSpace(objectType))
		id, ok := activityObjectTypeIDs[objectType]
		if !ok {
			return result, fmt.Errorf("activity object type %q is not allowed", objectType)
		}
		if !seenStrings["t:"+objectType] {
			result.ObjectTypeIDs = append(result.ObjectTypeIDs, id)
			seenStrings["t:"+objectType] = true
		}
	}
	var users, routeTypes, routeKeys []string
	var objects []activityObjectFilter
	for _, publicID := range request.Users {
		publicID = strings.ToLower(strings.TrimSpace(publicID))
		if publicID != "" && !seenStrings["u:"+publicID] {
			users = append(users, publicID)
			seenStrings["u:"+publicID] = true
		}
	}
	for _, object := range request.Objects {
		object.Type = strings.ToLower(strings.TrimSpace(object.Type))
		object.ID = strings.ToLower(strings.TrimSpace(object.ID))
		if _, allowed := activityObjectTypeIDs[object.Type]; !allowed {
			return result, fmt.Errorf("activity object type %q is not allowed", object.Type)
		}
		key := "o:" + object.Type + ":" + object.ID
		if seenStrings[key] {
			continue
		}
		seenStrings[key] = true
		routeType := object.Type
		if mapped := activityObjectRouteTypes[object.Type]; mapped != "" {
			routeType = mapped
		}
		objects = append(objects, object)
		routeTypes = append(routeTypes, routeType)
		routeKeys = append(routeKeys, object.ID)
	}
	if len(users)+len(objects) == 0 {
		return result, nil
	}
	rows, err := s.db.Query(ctx, `select ''::text,public_id,id from users where public_id=any($1::text[])
		union all
		select route.entity_type,route.public_id,route.id from unnest($2::text[],$3::text[]) requested(kind,key)
		join public_routes route on route.entity_type=requested.kind and route.public_id=requested.key`, users, routeTypes, routeKeys)
	if err != nil {
		return result, fmt.Errorf("%w: %w", errActivityCleanupLookup, err)
	}
	defer rows.Close()
	ids := make(map[activityObjectFilter]int64, len(users)+len(objects))
	for rows.Next() {
		var key activityObjectFilter
		var id int64
		if err = rows.Scan(&key.Type, &key.ID, &id); err != nil {
			return result, fmt.Errorf("%w: %w", errActivityCleanupLookup, err)
		}
		ids[key] = id
	}
	if err = rows.Err(); err != nil {
		return result, fmt.Errorf("%w: %w", errActivityCleanupLookup, err)
	}
	for _, publicID := range users {
		id, ok := ids[activityObjectFilter{ID: publicID}]
		if !ok {
			return result, fmt.Errorf("cleanup user %q does not exist", publicID)
		}
		result.UserIDs = append(result.UserIDs, id)
	}
	for i, object := range objects {
		id, ok := ids[activityObjectFilter{Type: routeTypes[i], ID: object.ID}]
		if !ok {
			return result, fmt.Errorf("cleanup object %s/%s does not exist", object.Type, object.ID)
		}
		result.ObjectRouteIDs = append(result.ObjectRouteIDs, id)
	}
	return result, nil
}

func activityCleanupWhere(filter normalizedActivityCleanupFilter, firstPlaceholder int) (string, []any) {
	conditions := make([]string, 0, 6)
	args := make([]any, 0, 6)
	add := func(sql string, value any) {
		args = append(args, value)
		conditions = append(conditions, fmt.Sprintf(sql, firstPlaceholder+len(args)-1))
	}
	if filter.MembershipVersion == 1 {
		add("event.id=any($%d::bigint[])", filter.EventIDs)
	}
	add("event.occurred_at<$%d", filter.SnapshotBefore)
	if filter.From != nil {
		add("event.occurred_at>=$%d", *filter.From)
	}
	if filter.To != nil {
		add("event.occurred_at<$%d", *filter.To)
	}
	if len(filter.UserIDs) > 0 {
		add("event.user_id=any($%d::bigint[])", filter.UserIDs)
	}
	if len(filter.ObjectRouteIDs) > 0 {
		add("event.object_route_id=any($%d::bigint[])", filter.ObjectRouteIDs)
	}
	if len(filter.ObjectTypeIDs) > 0 {
		add("event.object_type_id=any($%d::smallint[])", filter.ObjectTypeIDs)
	}
	if len(filter.ActionIDs) > 0 {
		add("event.action_id=any($%d::smallint[])", filter.ActionIDs)
	}
	return strings.Join(conditions, " and "), args
}

func (s *Server) previewActivityCleanup(w http.ResponseWriter, r *http.Request) {
	var request activityCleanupFilterRequest
	if err := decodeJSON(r, &request); err != nil {
		writeError(w, http.StatusBadRequest, "invalid activity cleanup filter")
		return
	}
	filter, err := s.normalizeActivityCleanupFilter(r.Context(), request, time.Now().UTC())
	if errors.Is(err, errActivityCleanupLookup) {
		writeError(w, http.StatusInternalServerError, errActivityCleanupLookup.Error())
		return
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if len(filter.ActionIDs) == 0 {
		writeError(w, http.StatusBadRequest, "at least one allowed activity action is required")
		return
	}
	config, err := loadActivityRetentionConfig(r.Context(), s.db)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load activity cleanup policy")
		return
	}
	for _, action := range filter.Summary.Actions {
		policy := config.Default
		if override, exists := config.Actions[action]; exists {
			policy = override
		}
		if !policy.AllowDelete {
			writeError(w, http.StatusForbidden, "activity action is protected by the retention policy: "+action)
			return
		}
		if policy.BatchSize < filter.BatchSize {
			filter.BatchSize = policy.BatchSize
		}
	}
	if activityCleanupPreviewFilterIsUnbounded(filter) {
		writeAPIError(w, http.StatusUnprocessableEntity, "ACTIVITY_CLEANUP_FILTER_TOO_BROAD",
			"activity cleanup preview requires a user, object, object type, or time boundary", 0, nil)
		return
	}
	where, args := activityCleanupWhere(filter, 1)
	summary, err := s.loadActivityCleanupPreviewSummary(r.Context(), where, args)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to preview activity cleanup")
		return
	}
	if summary.Total > maxActivityCleanupPreviewEvents {
		writeAPIError(w, http.StatusUnprocessableEntity, "ACTIVITY_CLEANUP_PREVIEW_LIMIT",
			"activity cleanup preview matches too many events; narrow the filter", 0,
			map[string]any{"maximumMatchedCount": maxActivityCleanupPreviewEvents, "minimumMatchedCount": summary.Total})
		return
	}
	// IDs come from the same bounded statement snapshot as the counts. A late
	// transaction with an old occurred_at or lower sequence is never a member.
	filter.MembershipVersion = 1
	filter.EventIDs = summary.EventIDs
	token, tokenHash, err := newCleanupConfirmationToken()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to create cleanup confirmation")
		return
	}
	rawFilter, _ := json.Marshal(filter)
	var previewID string
	err = s.db.QueryRow(r.Context(), `insert into activity_cleanup_runs(source,initiated_by,status,filters,confirmation_hash,matched_count,expires_at)
		values('manual',$1,'preview',$2::jsonb,$3,$4,now()+interval '15 minutes') returning public_id`,
		currentClaims(r).Subject, rawFilter, tokenHash, summary.Total).Scan(&previewID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to save activity cleanup preview")
		return
	}
	dangerous := summary.Total >= maxActivityCleanupPreviewEvents
	writeJSON(w, http.StatusOK, map[string]any{
		"previewId": previewID, "confirmationToken": token, "confirmationText": "DELETE " + strconv.FormatInt(summary.Total, 10),
		"dangerous": dangerous, "matchedCount": summary.Total, "byAction": summary.ByAction, "byObjectType": summary.ByObjectType,
		"byUser": summary.ByUser, "samples": summary.Samples, "filters": request, "snapshotBefore": filter.SnapshotBefore, "expiresInSeconds": 900,
	})
}

func activityCleanupPreviewFilterIsUnbounded(filter normalizedActivityCleanupFilter) bool {
	return len(filter.UserIDs) == 0 && len(filter.ObjectRouteIDs) == 0 && len(filter.ObjectTypeIDs) == 0 &&
		filter.From == nil && filter.To == nil
}

func activityCleanupPreviewSummarySQL(where string, limitPlaceholder int) string {
	return `with candidates as materialized (
		select event.id,event.user_id,event.action_id,event.object_type_id,event.object_route_id,event.occurred_at
		from user_activity_events event where ` + where + ` limit $` + strconv.Itoa(limitPlaceholder) + `
	), action_counts as (
		select action.code group_key,count(*) count from candidates candidate
		join activity_actions action on action.id=candidate.action_id group by action.code
	), object_counts as (
		select object_type.code group_key,count(*) count from candidates candidate
		join activity_object_types object_type on object_type.id=candidate.object_type_id group by object_type.code
	), user_counts as (
		select coalesce(account.public_id,'anonymous') group_key,count(*) count from candidates candidate
		left join users account on account.id=candidate.user_id group by 1 order by 2 desc,1 limit 100
	), sample_rows as (
		select candidate.id,
			case when account.id is null then 'anonymous' else substr(md5(account.public_id),1,8) end user_ref,
			action.code action,object_type.code object_type,
			case when route.id is null then '' else substr(md5(route.public_id),1,8) end object_ref,candidate.occurred_at
		from candidates candidate join activity_actions action on action.id=candidate.action_id
		join activity_object_types object_type on object_type.id=candidate.object_type_id
		left join users account on account.id=candidate.user_id left join public_routes route on route.id=candidate.object_route_id
		order by candidate.occurred_at,candidate.id limit 10
	)
	select (select count(*) from candidates),
		coalesce((select jsonb_object_agg(group_key,count) from action_counts),'{}'::jsonb),
		coalesce((select jsonb_object_agg(group_key,count) from object_counts),'{}'::jsonb),
		coalesce((select jsonb_object_agg(group_key,count) from user_counts),'{}'::jsonb),
		coalesce((select jsonb_agg(jsonb_build_object(
			'id',id,'user_ref',user_ref,'action',action,'object_type',object_type,
			'object_ref',object_ref,'occurred_at',occurred_at) order by occurred_at,id) from sample_rows),'[]'::jsonb),
		coalesce((select array_agg(id order by id) from candidates),'{}'::bigint[])`
}

func (s *Server) loadActivityCleanupPreviewSummary(ctx context.Context, where string, args []any) (activityCleanupPreviewSummary, error) {
	args = append(args, maxActivityCleanupPreviewEvents+1)
	var summary activityCleanupPreviewSummary
	var byAction, byObjectType, byUser, samples []byte
	err := s.db.QueryRow(ctx, activityCleanupPreviewSummarySQL(where, len(args)), args...).Scan(
		&summary.Total, &byAction, &byObjectType, &byUser, &samples, &summary.EventIDs,
	)
	if err != nil {
		return summary, err
	}
	if err = json.Unmarshal(byAction, &summary.ByAction); err != nil {
		return summary, fmt.Errorf("decode activity cleanup action counts: %w", err)
	}
	if err = json.Unmarshal(byObjectType, &summary.ByObjectType); err != nil {
		return summary, fmt.Errorf("decode activity cleanup object counts: %w", err)
	}
	if err = json.Unmarshal(byUser, &summary.ByUser); err != nil {
		return summary, fmt.Errorf("decode activity cleanup user counts: %w", err)
	}
	if err = json.Unmarshal(samples, &summary.Samples); err != nil {
		return summary, fmt.Errorf("decode activity cleanup samples: %w", err)
	}
	return summary, nil
}

func newCleanupConfirmationToken() (string, string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", "", err
	}
	token := hex.EncodeToString(raw)
	digest := sha256.Sum256([]byte(token))
	return token, hex.EncodeToString(digest[:]), nil
}

func cleanupTokenMatches(token, expectedHash string) bool {
	digest := sha256.Sum256([]byte(token))
	actual, err := hex.DecodeString(expectedHash)
	if err != nil || len(actual) != len(digest) {
		return false
	}
	return subtle.ConstantTimeCompare(actual, digest[:]) == 1
}

func (s *Server) executeActivityCleanup(w http.ResponseWriter, r *http.Request) {
	var request activityCleanupExecuteRequest
	if err := decodeJSON(r, &request); err != nil {
		writeError(w, http.StatusBadRequest, "invalid activity cleanup confirmation")
		return
	}
	request.PreviewID = strings.ToLower(strings.TrimSpace(request.PreviewID))
	var rawFilter []byte
	var expectedHash, status string
	var matched int64
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, 500, "failed to start activity cleanup")
		return
	}
	defer tx.Rollback(r.Context())
	if err = lockActivityRetentionPolicyTx(r.Context(), tx); err != nil {
		writeError(w, 500, "failed to lock activity retention policy")
		return
	}
	err = tx.QueryRow(r.Context(), `select filters,confirmation_hash,status,matched_count from activity_cleanup_runs
		where public_id=$1 and source='manual' and initiated_by=$2 for update`, request.PreviewID, currentClaims(r).Subject).
		Scan(&rawFilter, &expectedHash, &status, &matched)
	if err == pgx.ErrNoRows {
		writeError(w, http.StatusNotFound, "activity cleanup preview does not exist or expired")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load activity cleanup preview")
		return
	}
	if status != "preview" || !cleanupTokenMatches(request.ConfirmationToken, expectedHash) || request.Confirmation != "DELETE "+strconv.FormatInt(matched, 10) {
		writeError(w, http.StatusConflict, "activity cleanup confirmation does not match the preview")
		return
	}
	var filter normalizedActivityCleanupFilter
	if err = json.Unmarshal(rawFilter, &filter); err != nil {
		writeError(w, http.StatusInternalServerError, "invalid stored cleanup filter")
		return
	}
	if !validActivityCleanupMembership(filter, matched) {
		writeAPIError(w, http.StatusConflict, "ACTIVITY_CLEANUP_PREVIEW_REFRESH_REQUIRED",
			"activity cleanup preview predates exact membership protection; create a new preview", 0, nil)
		return
	}
	config, err := loadActivityRetentionConfig(r.Context(), tx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to reload activity cleanup policy")
		return
	}
	for _, action := range filter.Summary.Actions {
		policy := config.Default
		if override, exists := config.Actions[action]; exists {
			policy = override
		}
		if !policy.AllowDelete {
			writeError(w, http.StatusForbidden, "activity action is no longer allowed to be deleted: "+action)
			return
		}
	}
	tag, err := tx.Exec(r.Context(), `update activity_cleanup_runs set status='running',started_at=clock_timestamp()
		where public_id=$1 and status='preview' and expires_at>clock_timestamp()`, request.PreviewID)
	if err != nil {
		writeError(w, 500, "failed to claim activity cleanup")
		return
	}
	if tag.RowsAffected() != 1 {
		writeError(w, http.StatusNotFound, "activity cleanup preview does not exist or expired")
		return
	}
	if err = tx.Commit(r.Context()); err != nil {
		writeError(w, 500, "failed to claim activity cleanup")
		return
	}
	deleted, cleanupErr := deleteActivityEventsInBatches(r.Context(), s.db, request.PreviewID, filter)
	finalStatus, finalMessage := "completed", ""
	if cleanupErr != nil {
		finalStatus, finalMessage = "failed", cleanupErr.Error()
	}
	finalCtx, finalCancel := context.WithTimeout(context.Background(), 3*time.Second)
	totalDeleted, finalErr := finalizeActivityCleanupRun(finalCtx, s.db, request.PreviewID, finalStatus, finalMessage)
	finalCancel()
	if finalErr != nil {
		log.Printf("finalize manual activity cleanup %s after deleting %d events: %v", request.PreviewID, deleted, finalErr)
		writeJSON(w, http.StatusAccepted, map[string]any{
			"code": "ACTIVITY_CLEANUP_AUDIT_PENDING", "previewId": request.PreviewID,
			"matchedCount": matched, "deletedCount": deleted, "status": "audit_pending",
		})
		return
	}
	if cleanupErr != nil {
		writeError(w, http.StatusInternalServerError, "activity cleanup failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"previewId": request.PreviewID, "matchedCount": matched, "deletedCount": totalDeleted, "status": "completed"})
}

type activityCleanupTransactionSource interface {
	Begin(context.Context) (pgx.Tx, error)
}

func deleteActivityEventsInBatches(ctx context.Context, db activityCleanupTransactionSource, runID string, filter normalizedActivityCleanupFilter) (int64, error) {
	where, args := activityCleanupWhere(filter, 1)
	args = append(args, filter.BatchSize)
	limitPlaceholder := len(args)
	var deleted int64
	for ctx.Err() == nil {
		tx, err := db.Begin(ctx)
		if err != nil {
			return deleted, err
		}
		tag, err := tx.Exec(ctx, `delete from user_activity_events where id in (
			select event.id from user_activity_events event where `+where+` order by event.occurred_at,event.id limit $`+strconv.Itoa(limitPlaceholder)+`)`, args...)
		if err != nil {
			_ = tx.Rollback(ctx)
			return deleted, err
		}
		batchDeleted := tag.RowsAffected()
		progressTag, progressErr := tx.Exec(ctx, `update activity_cleanup_runs
			set deleted_count=activity_cleanup_runs.deleted_count+$2
			where public_id=$1 and status='running'`, runID, batchDeleted)
		if progressErr != nil || progressTag.RowsAffected() != 1 {
			_ = tx.Rollback(ctx)
			if progressErr != nil {
				return deleted, progressErr
			}
			return deleted, errors.New("activity cleanup run is no longer active")
		}
		if err = tx.Commit(ctx); err != nil {
			return deleted, err
		}
		deleted += batchDeleted
		if batchDeleted < int64(filter.BatchSize) {
			return deleted, nil
		}
	}
	return deleted, ctx.Err()
}

type activityRetentionQueryer interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

func finalizeActivityCleanupRun(ctx context.Context, db activityRetentionQueryer, runID, status, message string) (int64, error) {
	if status != "completed" && status != "failed" {
		return 0, errors.New("invalid activity cleanup final status")
	}
	var deleted int64
	err := db.QueryRow(ctx, `update activity_cleanup_runs set status=$2,finished_at=now(),confirmation_hash='',error_message=$3
		where public_id=$1 and status='running' returning deleted_count`, runID, status, message).Scan(&deleted)
	return deleted, err
}

type ActivityRetentionWorker struct{ db *pgxpool.Pool }

func NewActivityRetentionWorker(db *pgxpool.Pool) *ActivityRetentionWorker {
	return &ActivityRetentionWorker{db: db}
}

func (worker *ActivityRetentionWorker) Start(ctx context.Context) {
	if worker == nil || worker.db == nil {
		return
	}
	lifecycle.Go(ctx, func() { worker.run(ctx) })
}

func (worker *ActivityRetentionWorker) run(ctx context.Context) {
	pruneTicker := time.NewTicker(10 * time.Minute)
	repairTicker := time.NewTicker(time.Minute)
	defer pruneTicker.Stop()
	defer repairTicker.Stop()
	lifecycle.Run(ctx, func() { repairActivityCleanupRuns(ctx, worker.db) })
	lifecycle.Run(ctx, func() { worker.prune(ctx) })
	for {
		select {
		case <-lifecycle.Stopping(ctx):
			return
		case <-repairTicker.C:
			lifecycle.Run(ctx, func() { repairActivityCleanupRuns(ctx, worker.db) })
		case <-pruneTicker.C:
			lifecycle.Run(ctx, func() { worker.prune(ctx) })
		}
	}
}

const activityRetentionLock = "mcmods-activity-retention"

func (worker *ActivityRetentionWorker) prune(ctx context.Context) {
	err := database.WithAdvisoryLock(ctx, worker.db, activityRetentionLock, false, func(conn *pgxpool.Conn) error {
		return pruneActivity(ctx, conn)
	})
	if err != nil {
		log.Printf("automatic activity cleanup failed: %v", err)
	}
}

func pruneActivity(ctx context.Context, conn *pgxpool.Conn) error {
	config, err := loadActivityRetentionConfig(ctx, conn)
	if err != nil {
		return fmt.Errorf("load automatic activity retention policy: %w", err)
	}
	if !config.Enabled {
		return nil
	}
	var recentlyRan bool
	if err = conn.QueryRow(ctx, `select exists(select 1 from activity_cleanup_runs where source='automatic' and started_at>now()-make_interval(mins=>$1))`, config.RunIntervalMinutes).Scan(&recentlyRan); err != nil {
		return fmt.Errorf("check recent automatic activity cleanup: %w", err)
	}
	if recentlyRan {
		return nil
	}
	var failures []error
	for action, id := range activityActionIDs {
		if ctx.Err() != nil {
			return errors.Join(append(failures, ctx.Err())...)
		}
		policy := config.Default
		if override, exists := config.Actions[action]; exists {
			policy = override
		}
		if !policy.Enabled || !policy.AllowDelete {
			continue
		}
		filter := normalizedActivityCleanupFilter{ActionIDs: []int16{id}, To: timePointer(time.Now().UTC().AddDate(0, 0, -policy.RetentionDays)), SnapshotBefore: time.Now().UTC(), BatchSize: policy.BatchSize,
			Summary: activityCleanupFilterRequest{Actions: []string{action}}}
		rawFilter, err := json.Marshal(filter)
		if err != nil {
			failures = append(failures, fmt.Errorf("encode activity cleanup %s: %w", action, err))
			continue
		}
		var runID string
		if err = conn.QueryRow(ctx, `insert into activity_cleanup_runs(source,status,filters) values('automatic','running',$1::jsonb) returning public_id`, rawFilter).Scan(&runID); err != nil {
			failures = append(failures, fmt.Errorf("start automatic activity cleanup %s: %w", action, err))
			continue
		}
		deleted, cleanupErr := deleteActivityEventsInBatches(ctx, conn, runID, filter)
		status, message := "completed", ""
		if cleanupErr != nil {
			status, message = "failed", cleanupErr.Error()
		}
		finalCtx, finalCancel := context.WithTimeout(context.Background(), 3*time.Second)
		_, finalErr := finalizeActivityCleanupRun(finalCtx, conn, runID, status, message)
		finalCancel()
		if finalErr != nil {
			failures = append(failures, fmt.Errorf("finalize automatic activity cleanup %s/%s after deleting %d events: %w", action, runID, deleted, finalErr))
		}
		if cleanupErr != nil {
			failures = append(failures, fmt.Errorf("automatic activity cleanup %s failed: %w", action, cleanupErr))
		}
	}
	return errors.Join(failures...)
}

func repairActivityCleanupRuns(ctx context.Context, db *pgxpool.Pool) {
	// A long-running automatic prune can itself appear in the recovery scan.
	// Serialize recovery with the original writer, even across worker pools.
	err := database.WithAdvisoryLock(ctx, db, activityRetentionLock, false, func(conn *pgxpool.Conn) error {
		return repairActivityCleanupRunsLocked(ctx, conn)
	})
	if err != nil {
		log.Printf("activity cleanup audit repair failed: %v", err)
	}
}

func repairActivityCleanupRunsLocked(ctx context.Context, db *pgxpool.Conn) error {
	rows, err := db.Query(ctx, `select public_id,source,matched_count,filters from activity_cleanup_runs
		where status='running' and started_at<now()-interval '1 minute'
		order by started_at,id limit 20`)
	if err != nil {
		return fmt.Errorf("load activity cleanup audit repairs: %w", err)
	}
	type repairRun struct {
		id      string
		source  string
		matched int64
		filter  []byte
	}
	runs := make([]repairRun, 0, 20)
	for rows.Next() {
		var run repairRun
		if err = rows.Scan(&run.id, &run.source, &run.matched, &run.filter); err != nil {
			rows.Close()
			return fmt.Errorf("scan activity cleanup audit repair: %w", err)
		}
		runs = append(runs, run)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("iterate activity cleanup audit repairs: %w", err)
	}
	rows.Close()
	for _, run := range runs {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var filter normalizedActivityCleanupFilter
		if err = json.Unmarshal(run.filter, &filter); err != nil || filter.BatchSize <= 0 {
			message := "invalid stored cleanup filter"
			if err != nil {
				message = err.Error()
			}
			if _, finalErr := finalizeActivityCleanupRun(ctx, db, run.id, "failed", message); finalErr != nil {
				log.Printf("finalize invalid activity cleanup audit repair %s: %v", run.id, finalErr)
			}
			continue
		}
		if run.source == "manual" && !validActivityCleanupMembership(filter, run.matched) {
			if _, finalErr := finalizeActivityCleanupRun(ctx, db, run.id, "failed", "legacy manual cleanup has no exact preview membership; create a new preview"); finalErr != nil {
				log.Printf("finalize legacy activity cleanup audit repair %s: %v", run.id, finalErr)
			}
			continue
		}
		if _, err = deleteActivityEventsInBatches(ctx, db, run.id, filter); err != nil {
			log.Printf("resume activity cleanup audit repair %s: %v", run.id, err)
			continue
		}
		if _, err = finalizeActivityCleanupRun(ctx, db, run.id, "completed", ""); err != nil {
			log.Printf("finalize activity cleanup audit repair %s: %v", run.id, err)
		}
	}
	return nil
}

func timePointer(value time.Time) *time.Time { return &value }

func validActivityCleanupMembership(filter normalizedActivityCleanupFilter, matched int64) bool {
	if filter.MembershipVersion != 1 || matched < 0 || matched > maxActivityCleanupPreviewEvents || int64(len(filter.EventIDs)) != matched {
		return false
	}
	seen := make(map[int64]struct{}, len(filter.EventIDs))
	for _, id := range filter.EventIDs {
		if id <= 0 {
			return false
		}
		if _, exists := seen[id]; exists {
			return false
		}
		seen[id] = struct{}{}
	}
	return true
}
