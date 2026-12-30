package httpapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"mcmods-cn-backend/internal/activitycatalog"
	"mcmods-cn-backend/internal/progression"
)

type levelConfigPayload struct {
	RoleTrackCode   string                     `json:"roleTrackCode"`
	LevelThresholds []int64                    `json:"levelThresholds"`
	Version         int64                      `json:"version,omitempty"`
	Recalculation   *levelRecalculationPayload `json:"recalculation,omitempty"`
}

type levelRecalculationPayload struct {
	ConfigVersion  int64  `json:"configVersion"`
	Status         string `json:"status"`
	CursorUserID   int64  `json:"cursorUserId"`
	ProcessedCount int64  `json:"processedCount"`
	Attempts       int    `json:"attempts"`
	MaxAttempts    int    `json:"maxAttempts"`
	LastError      string `json:"lastError,omitempty"`
}

type taskPayload struct {
	PendingExperienceRewards int64          `json:"pendingExperienceRewards,omitempty"`
	Archived                 bool           `json:"archived,omitempty"`
	PreviousID               string         `json:"previousId,omitempty"`
	PublicID                 string         `json:"publicId,omitempty"`
	Code                     string         `json:"code"`
	Name                     string         `json:"name"`
	Description              string         `json:"description"`
	Icon                     string         `json:"icon"`
	Translations             map[string]any `json:"translations"`
	RefreshPeriod            string         `json:"refreshPeriod"`
	Condition                map[string]any `json:"condition"`
	Rewards                  map[string]any `json:"rewards"`
	Status                   string         `json:"status"`
}

var errTaskCurrencyRewardDuplicate = errors.New("task currency reward codes must be unique")

func (payload *taskPayload) UnmarshalJSON(data []byte) error {
	if err := validateTaskCurrencyRewardJSONKeys(data); err != nil {
		return err
	}
	type taskPayloadAlias taskPayload
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	decoder.UseNumber()
	var decoded taskPayloadAlias
	if err := decoder.Decode(&decoded); err != nil {
		return err
	}
	*payload = taskPayload(decoded)
	return nil
}

func validateTaskCurrencyRewardJSONKeys(data []byte) error {
	var envelope struct {
		Rewards json.RawMessage `json:"rewards"`
	}
	if err := json.Unmarshal(data, &envelope); err != nil || len(envelope.Rewards) == 0 {
		return err
	}
	var rewards struct {
		Currencies json.RawMessage `json:"currencies"`
	}
	if err := json.Unmarshal(envelope.Rewards, &rewards); err != nil || len(rewards.Currencies) == 0 || bytes.Equal(bytes.TrimSpace(rewards.Currencies), []byte("null")) {
		return err
	}
	decoder := json.NewDecoder(bytes.NewReader(rewards.Currencies))
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	if delimiter, ok := token.(json.Delim); !ok || delimiter != '{' {
		return nil
	}
	seen := make(map[string]struct{})
	for decoder.More() {
		rawCode, err := decoder.Token()
		if err != nil {
			return err
		}
		code, ok := rawCode.(string)
		if !ok {
			return errors.New("task currency reward code is invalid")
		}
		normalized := normalizeCode(code)
		if _, duplicate := seen[normalized]; duplicate {
			return errTaskCurrencyRewardDuplicate
		}
		seen[normalized] = struct{}{}
		var value json.RawMessage
		if err = decoder.Decode(&value); err != nil {
			return err
		}
	}
	_, err = decoder.Token()
	return err
}

func (s *Server) userTasks(w http.ResponseWriter, r *http.Request) {
	userID := currentClaims(r).Subject
	var timezone string
	if err := s.db.QueryRow(r.Context(), `select timezone from users where id=$1`, userID).Scan(&timezone); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load user timezone")
		return
	}
	location := loadLocation(timezone)
	rows, err := s.db.Query(r.Context(), taskDefinitionSelect+`where status='active' order by created_at,id`)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load tasks")
		return
	}
	defer rows.Close()
	type taskRow struct {
		id int64
		taskPayload
		periodKey string
	}
	tasks := make([]taskRow, 0)
	taskIDs := make([]int64, 0)
	periodKeys := make([]string, 0, 4)
	periodKeySet := make(map[string]struct{}, 4)
	now := time.Now()
	for rows.Next() {
		var item taskRow
		if item.id, item.taskPayload, err = scanTaskDefinition(rows); err != nil {
			log.Printf("load user task: %v", err)
			writeError(w, 500, "failed to decode task configuration")
			return
		}
		item.periodKey = progression.PeriodKey(item.RefreshPeriod, now, location)
		tasks = append(tasks, item)
		taskIDs = append(taskIDs, item.id)
		if _, exists := periodKeySet[item.periodKey]; !exists {
			periodKeySet[item.periodKey] = struct{}{}
			periodKeys = append(periodKeys, item.periodKey)
		}
	}
	if err = rows.Err(); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load tasks")
		return
	}

	type taskProgress struct {
		progress    int64
		completedAt *time.Time
		rewardedAt  *time.Time
	}
	progressByTask := make(map[string]taskProgress, len(tasks))
	if len(taskIDs) > 0 {
		progressRows, progressErr := s.db.Query(r.Context(), `select task_id,period_key,progress,completed_at,rewarded_at
			from user_task_progress
			where user_id=$1 and task_id=any($2) and period_key=any($3)`,
			userID, taskIDs, periodKeys)
		if progressErr != nil {
			writeError(w, http.StatusInternalServerError, "failed to load task progress")
			return
		}
		for progressRows.Next() {
			var taskID int64
			var periodKey string
			var progress taskProgress
			if progressErr = progressRows.Scan(&taskID, &periodKey, &progress.progress, &progress.completedAt, &progress.rewardedAt); progressErr != nil {
				progressRows.Close()
				writeError(w, http.StatusInternalServerError, "failed to decode task progress")
				return
			}
			progressByTask[strconv.FormatInt(taskID, 10)+"\x00"+periodKey] = progress
		}
		progressErr = progressRows.Err()
		progressRows.Close()
		if progressErr != nil {
			writeError(w, http.StatusInternalServerError, "failed to load task progress")
			return
		}
	}

	items := make([]map[string]any, 0, len(tasks))
	for _, item := range tasks {
		progress := progressByTask[strconv.FormatInt(item.id, 10)+"\x00"+item.periodKey]
		items = append(items, map[string]any{
			"publicId": item.PublicID, "code": item.Code, "name": item.Name, "description": item.Description,
			"icon": item.Icon, "translations": item.Translations, "refreshPeriod": item.RefreshPeriod,
			"condition": item.Condition, "rewards": item.Rewards, "status": item.Status,
			"periodKey": item.periodKey, "progress": progress.progress,
			"completedAt": progress.completedAt, "rewardedAt": progress.rewardedAt,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "timezone": timezone})
}

func (s *Server) adminLevelConfig(w http.ResponseWriter, r *http.Request) {
	var roleTrack *string
	var thresholds []int64
	var payload levelConfigPayload
	var job levelRecalculationPayload
	if err := s.db.QueryRow(r.Context(), `select config.role_track_code,config.level_thresholds,config.version,
		coalesce(job.config_version,0),coalesce(job.status,''),coalesce(job.cursor_user_id,0),
		coalesce(job.processed_count,0),coalesce(job.attempts,0),coalesce(job.max_attempts,0),coalesce(job.last_error,'')
		from level_system_config config left join lateral (
			select config_version,status,cursor_user_id,processed_count,attempts,max_attempts,last_error
			from level_recalculation_jobs order by config_version desc limit 1
		) job on true where config.singleton`).Scan(&roleTrack, &thresholds, &payload.Version,
		&job.ConfigVersion, &job.Status, &job.CursorUserID, &job.ProcessedCount,
		&job.Attempts, &job.MaxAttempts, &job.LastError); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load level configuration")
		return
	}
	payload.LevelThresholds = thresholds
	if roleTrack != nil {
		payload.RoleTrackCode = *roleTrack
	}
	if job.Status != "" {
		payload.Recalculation = &job
	}
	writeJSON(w, http.StatusOK, payload)
}

func (s *Server) updateLevelConfig(w http.ResponseWriter, r *http.Request) {
	var payload levelConfigPayload
	if decodeJSON(r, &payload) != nil {
		writeError(w, http.StatusBadRequest, "invalid level configuration")
		return
	}
	if payload.Version <= 0 {
		writeError(w, 400, "a positive level configuration version is required")
		return
	}
	if payload.LevelThresholds == nil {
		payload.LevelThresholds = []int64{}
	}
	roleIDs := make([]int64, 0)
	payload.RoleTrackCode = strings.TrimSpace(payload.RoleTrackCode)
	for index, threshold := range payload.LevelThresholds {
		if threshold < 0 || (index > 0 && threshold <= payload.LevelThresholds[index-1]) {
			writeError(w, http.StatusBadRequest, "level thresholds must be nonnegative and strictly increasing")
			return
		}
	}
	if payload.RoleTrackCode == "" && len(payload.LevelThresholds) != 0 {
		writeError(w, http.StatusBadRequest, "a role track is required when thresholds are configured")
		return
	}
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to start level configuration update")
		return
	}
	defer tx.Rollback(r.Context())
	if payload.RoleTrackCode != "" {
		if err = tx.QueryRow(r.Context(), `select coalesce(array_agg(role_id order by position),'{}'::bigint[])
			from (select track_role.role_id,track_role.position from permission_role_tracks track
				join permission_role_track_roles track_role on track_role.track_code=track.code
				where track.code=$1 order by track_role.position for share of track,track_role) locked_roles`,
			payload.RoleTrackCode).Scan(&roleIDs); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to load role track")
			return
		}
		if len(roleIDs) == 0 {
			writeError(w, http.StatusBadRequest, "role track was not found")
			return
		}
		if len(payload.LevelThresholds) != len(roleIDs) {
			writeError(w, http.StatusBadRequest, "the number of levels must match the number of roles in the selected track")
			return
		}
	}
	var track any
	if payload.RoleTrackCode != "" {
		track = payload.RoleTrackCode
	}
	var configVersion int64
	if err = tx.QueryRow(r.Context(), `update level_system_config set role_track_code=$1,
		level_thresholds=$2,version=version+1,updated_by=$3,updated_at=now() where singleton and version=$4
 returning version`, track, payload.LevelThresholds, currentClaims(r).Subject, payload.Version).Scan(&configVersion); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			var current levelConfigPayload
			if err = tx.QueryRow(r.Context(), `select coalesce(role_track_code,''),level_thresholds,version from level_system_config where singleton`).Scan(&current.RoleTrackCode, &current.LevelThresholds, &current.Version); err != nil {
				writeError(w, 503, "failed to read level configuration")
				return
			}
			writeAPIError(w, 409, "LEVEL_CONFIG_CHANGED", "level configuration changed", 0, map[string]any{"current": current})
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to save level configuration")
		return
	}
	if _, err = tx.Exec(r.Context(), `update level_recalculation_jobs set status='superseded',locked_by='',
		lease_expires_at=null,finished_at=now(),updated_at=now()
		where status in ('queued','processing')`); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to supersede the previous level recalculation")
		return
	}
	if _, err = tx.Exec(r.Context(), `insert into level_recalculation_jobs(
		config_version,role_track_code,level_thresholds,role_ids,created_by)
		values($1,$2,$3,$4,$5)`, configVersion, payload.RoleTrackCode,
		payload.LevelThresholds, roleIDs, currentClaims(r).Subject); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to enqueue level recalculation")
		return
	}
	if err = enqueueRequestActivityTx(r, tx); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to persist progression activity")
		return
	}
	if err = tx.Commit(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to commit level configuration")
		return
	}
	payload.Version = configVersion
	payload.Recalculation = &levelRecalculationPayload{
		ConfigVersion: configVersion, Status: "queued", MaxAttempts: 8,
	}
	writeJSON(w, http.StatusOK, payload)
}

func (s *Server) adminTasks(w http.ResponseWriter, r *http.Request) {
	// Pending experience rows retain the immutable taskID:period key even
	// after an operator archives or replaces the definition.
	rows, err := s.db.Query(r.Context(), `with pending as (
        select split_part(reference_key,':',1) task,count(*) total from pending_experience_rewards group by 1
    ) select `+taskDefinitionFields+`,coalesce(pending.total,0) from task_definitions current_task
        left join pending on pending.task=current_task.id::text order by created_at,id`)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load tasks")
		return
	}
	defer rows.Close()
	items := make([]taskPayload, 0)
	for rows.Next() {
		var pending int64
		_, item, err := scanTaskDefinition(rows, &pending)
		item.PendingExperienceRewards = pending
		if err != nil {
			log.Printf("load admin task: %v", err)
			writeError(w, 500, "failed to decode task configuration")
			return
		}
		items = append(items, item)
	}
	if err = rows.Err(); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load tasks")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (s *Server) createTask(w http.ResponseWriter, r *http.Request) {
	s.saveTask(w, r, "")
}

func (s *Server) updateTask(w http.ResponseWriter, r *http.Request) {
	s.saveTask(w, r, strings.ToLower(strings.TrimSpace(r.PathValue("publicId"))))
}

func (s *Server) saveTask(w http.ResponseWriter, r *http.Request, currentPublicID string) {
	var payload taskPayload
	if err := decodeJSON(r, &payload); err != nil {
		if errors.Is(err, errTaskCurrencyRewardDuplicate) {
			writeError(w, http.StatusBadRequest, errTaskCurrencyRewardDuplicate.Error())
		} else {
			writeError(w, http.StatusBadRequest, "invalid task")
		}
		return
	}
	payload.Code = normalizeCode(payload.Code)
	payload.Name = strings.TrimSpace(payload.Name)
	payload.Description = strings.TrimSpace(payload.Description)
	payload.Icon = strings.TrimSpace(payload.Icon)
	payload.RefreshPeriod = strings.ToLower(strings.TrimSpace(payload.RefreshPeriod))
	payload.Status = strings.ToLower(strings.TrimSpace(payload.Status))
	if payload.Status == "" {
		payload.Status = "active"
	}
	if payload.Code == "" || payload.Name == "" ||
		!stringIn(payload.RefreshPeriod, "never", "daily", "weekly", "monthly") ||
		!stringIn(payload.Status, "active", "disabled") {
		writeError(w, http.StatusBadRequest, "task fields are invalid")
		return
	}
	if err := validateTaskCondition(payload.Condition); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	currencyCodes, err := normalizeTaskRewards(payload.Rewards)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	payload.Translations = nonNilJSONObject(payload.Translations)
	translations, err := json.Marshal(payload.Translations)
	if err != nil {
		writeError(w, http.StatusBadRequest, "task translations are invalid")
		return
	}
	condition, err := json.Marshal(payload.Condition)
	if err != nil {
		writeError(w, http.StatusBadRequest, "task condition is invalid")
		return
	}
	rewards, err := json.Marshal(payload.Rewards)
	if err != nil {
		writeError(w, http.StatusBadRequest, "task rewards are invalid")
		return
	}
	if err := progression.ValidateTaskConfiguration(condition, rewards); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to save task")
		return
	}
	defer tx.Rollback(r.Context())
	if err = lockEconomyConfigurationTx(r.Context(), tx); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to lock task reward currencies")
		return
	}
	if payload.Status == "active" {
		if err = validateActiveEconomyCurrencyCodesTx(r.Context(), tx, currencyCodes); err != nil {
			if errors.Is(err, errInactiveEconomyCurrency) {
				writeError(w, http.StatusBadRequest, "task reward references an unknown currency")
			} else {
				writeError(w, http.StatusInternalServerError, "failed to validate task rewards")
			}
			return
		}
	}
	var publicID string
	var previous *int64
	payload.PendingExperienceRewards = 0
	payload.Archived = false
	payload.PreviousID = ""
	if currentPublicID != "" {
		var id int64
		var changed bool
		err = tx.QueryRow(r.Context(), `select id,(refresh_period<>$2 or condition<>$3::jsonb or rewards<>$4::jsonb),
 coalesce((select public_id from task_definitions p where p.id=t.previous_id),'') from task_definitions t where public_id=$1 and archived_at is null for update`, currentPublicID, payload.RefreshPeriod, condition, rewards).Scan(&id, &changed, &payload.PreviousID)
		if errors.Is(err, pgx.ErrNoRows) {
			writeError(w, 404, "task was not found")
			return
		}
		if err != nil {
			writeError(w, 500, "failed to load task version")
			return
		}
		if changed {
			if _, err = tx.Exec(r.Context(), `update task_definitions set archived_at=now(),status='disabled',updated_at=now() where id=$1`, id); err != nil {
				writeError(w, 500, "failed to archive task")
				return
			}
			previous = &id
			payload.PreviousID = currentPublicID
		}
	}
	if currentPublicID == "" || previous != nil {
		err = tx.QueryRow(r.Context(), `insert into task_definitions(
			code,name,description,icon,translations,refresh_period,condition,rewards,status,created_by,previous_id
 ) values($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11) returning public_id`,
			payload.Code, payload.Name, payload.Description, payload.Icon, translations,
			payload.RefreshPeriod, condition, rewards, payload.Status, currentClaims(r).Subject, previous).Scan(&publicID)
	} else {
		err = tx.QueryRow(r.Context(), `update task_definitions set code=$2,name=$3,description=$4,
			icon=$5,translations=$6,refresh_period=$7,condition=$8,rewards=$9,status=$10,updated_at=now()
			where public_id=$1 returning public_id`,
			currentPublicID, payload.Code, payload.Name, payload.Description, payload.Icon, translations,
			payload.RefreshPeriod, condition, rewards, payload.Status).Scan(&publicID)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "task was not found")
		return
	}
	if err != nil {
		if isUniqueViolation(err) {
			writeError(w, http.StatusConflict, "task code already exists")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to save task")
		return
	}
	if err = enqueueRequestActivityTx(r, tx); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to persist progression activity")
		return
	}
	if err = tx.Commit(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to save task")
		return
	}
	payload.PublicID = publicID
	status := http.StatusOK
	if currentPublicID == "" {
		status = http.StatusCreated
	}
	writeJSON(w, status, payload)
}

func (s *Server) deleteTask(w http.ResponseWriter, r *http.Request) {
	publicID := strings.ToLower(strings.TrimSpace(r.PathValue("publicId")))
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to delete task")
		return
	}
	defer tx.Rollback(r.Context())
	tag, err := tx.Exec(r.Context(), `update task_definitions set status='disabled',archived_at=coalesce(archived_at,now()),updated_at=now() where public_id=$1`, publicID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to delete task")
		return
	}
	if tag.RowsAffected() == 0 {
		writeError(w, http.StatusNotFound, "task was not found")
		return
	}
	if err = enqueueRequestActivityTx(r, tx); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to persist progression activity")
		return
	}
	if err = tx.Commit(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to delete task")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"archived": true})
}

type adminActivityEventRow struct {
	id                 string
	userID             *string
	username           *string
	actionCode         string
	actionName         string
	objectCode         string
	objectName         string
	objectPublicID     string
	markdownAddedBytes int
	occurredAt         time.Time
}

func collectAdminActivityEvents(rows checkedRows, locale string) ([]map[string]any, error) {
	defer rows.Close()
	items := make([]map[string]any, 0)
	for rows.Next() {
		var item adminActivityEventRow
		if err := rows.Scan(&item.id, &item.userID, &item.username, &item.actionCode, &item.actionName,
			&item.objectCode, &item.objectName, &item.objectPublicID, &item.markdownAddedBytes, &item.occurredAt); err != nil {
			return nil, fmt.Errorf("scan activity event: %w", err)
		}
		items = append(items, map[string]any{
			"id": item.id, "userId": item.userID, "username": item.username,
			"action": item.actionCode, "actionName": activityLabel(activityActions, item.actionCode, item.actionName, locale),
			"objectType": item.objectCode, "objectTypeName": activityLabel(activityObjects, item.objectCode, item.objectName, locale),
			"objectPublicId": item.objectPublicID, "markdownAddedBytes": item.markdownAddedBytes,
			"occurredAt": item.occurredAt,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate activity events: %w", err)
	}
	return items, nil
}

func (s *Server) adminActivityEvents(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	limit := boundedInt(query.Get("limit"), 100, 1, 500)
	if query.Has("offset") || query.Has("page") {
		writeError(w, 400, "use the activity cursor")
		return
	}
	rawCursor := query.Get("cursor")
	query.Del("cursor")
	scope := notificationPageScope(currentClaims(r).Subject, "activity:"+query.Encode(), limit)
	cursor, err := decodeNotificationPageCursor(rawCursor, scope)
	if err != nil {
		writeError(w, 400, "invalid activity cursor")
		return
	}
	conditions := []string{"true"}
	args := make([]any, 0, 8)
	addCondition := func(sql string, value any) {
		args = append(args, value)
		conditions = append(conditions, strings.ReplaceAll(sql, "?", "$"+strconv.Itoa(len(args))))
	}
	if value := strings.TrimSpace(query.Get("userId")); value != "" {
		addCondition("event.user_id=(select id from users where public_id=?)", strings.ToLower(value))
	}
	if value := normalizeCode(query.Get("action")); value != "" {
		addCondition("event.action_id=(select id from activity_actions where code=?)", value)
	}
	if value := normalizeCode(query.Get("objectType")); value != "" {
		addCondition("event.object_type_id=(select id from activity_object_types where code=?)", value)
	}
	if value := strings.TrimSpace(query.Get("objectPublicId")); value != "" {
		addCondition("event.object_route_id in (select id from public_routes where public_id=?)", value)
	}
	var from time.Time
	for _, name := range []string{"from", "to"} {
		if raw := query.Get(name); query.Has(name) {
			stamp, e := parseCleanupBoundary(raw)
			if e != nil || stamp == nil || len(query[name]) != 1 {
				writeAPIError(w, 400, "ACTIVITY_TIME_INVALID", name+" 请填写含时区的 RFC3339 时间", 0, map[string]any{"field": name})
				return
			}
			if name == "from" {
				from = *stamp
				addCondition(activityFromSQL+"?", *stamp)
			} else {
				if !from.IsZero() && stamp.Before(from) {
					writeAPIError(w, 400, "ACTIVITY_TIME_RANGE", "结束时间不能早于开始时间", 0, nil)
					return
				}
				addCondition(activityToSQL+"?", *stamp)
			}
		}
	}
	if cursor != nil {
		args = append(args, cursor.UpdatedAt, cursor.ID)
		conditions = append(conditions, fmt.Sprintf("(event.occurred_at,event.id)<($%d,$%d)", len(args)-1, len(args)))
	}
	args = append(args, limit+1)
	rows, err := s.db.Query(r.Context(), `with page as materialized (
 select * from user_activity_events event where `+strings.Join(conditions, " and ")+` order by occurred_at desc,id desc limit $`+strconv.Itoa(len(args))+`)
 select event.id::text,account.public_id,account.username,
		action.code,action.name,object_type.code,object_type.name,coalesce(route.public_id,''),
		event.markdown_added_bytes,event.occurred_at
		from page event
		left join users account on account.id=event.user_id
		join activity_actions action on action.id=event.action_id
		join activity_object_types object_type on object_type.id=event.object_type_id
		left join public_routes route on route.id=event.object_route_id
		order by event.occurred_at desc,event.id desc`, args...)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load activity events")
		return
	}
	items, err := collectAdminActivityEvents(rows, firstAcceptedContentLocale(r.Header.Get("Accept-Language")))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load activity events")
		return
	}
	next := ""
	if len(items) > limit {
		items = items[:limit]
		last := items[limit-1]
		id, _ := strconv.ParseInt(last["id"].(string), 10, 64)
		next = encodeNotificationPageCursor(notificationPageCursor{notificationCursorVersion, scope, last["occurredAt"].(time.Time), id})
	}
	writeJSON(w, 200, map[string]any{"items": items, "limit": limit, "hasMore": next != "", "nextCursor": next})
}

func taskInteger(value any) (int64, bool) {
	switch n := value.(type) {
	case json.Number:
		i, err := n.Int64()
		return i, err == nil
	case int:
		return int64(n), true
	case int64:
		return n, true
	default:
		return 0, false
	}
}

func validateTaskCondition(condition map[string]any) error {
	action := normalizeCode(stringValue(condition["action"]))
	objectType := normalizeCode(stringValue(condition["objectType"]))
	metric := normalizeCode(stringValue(condition["metric"]))
	target, integer := taskInteger(condition["target"])
	if action == "" || objectType == "" || !stringIn(metric, "count", "markdown_bytes") || !integer || target <= 0 {
		return errors.New("task condition requires action, objectType, metric and a positive target")
	}
	if action == "view" || activitycatalog.ActionID(action) == 0 {
		return errors.New("task condition action is unsupported")
	}
	if activitycatalog.ObjectTypeID(objectType) == 0 {
		return errors.New("task condition object type is unsupported")
	}
	condition["action"] = action
	condition["objectType"] = objectType
	condition["metric"] = metric
	condition["target"] = target
	if value := condition["objectPublicId"]; value != nil {
		publicID, ok := value.(string)
		if !ok {
			return errors.New("task condition object public ID must be a string")
		}
		condition["objectPublicId"] = strings.TrimSpace(publicID)
	}
	return nil
}

func normalizeTaskRewards(rewards map[string]any) ([]string, error) {
	if rewards == nil {
		return nil, errors.New("task rewards must be an object")
	}
	var experience int64
	if value, exists := rewards["experience"]; exists {
		var integer bool
		experience, integer = taskInteger(value)
		if !integer || experience < 0 || experience > progression.MaxExperienceReward {
			return nil, errors.New("task experience reward must be an integer from 0 to 1000000000000")
		}
	}
	rewards["experience"] = experience
	rawCurrencies, object := rewards["currencies"].(map[string]any)
	if rewards["currencies"] != nil && !object {
		return nil, errors.New("task currencies must be an object")
	}
	currencies, err := normalizeTaskCurrencyRewards(rawCurrencies)
	if err != nil {
		return nil, err
	}
	rewards["currencies"] = currencies
	if experience == 0 && len(currencies) == 0 {
		return nil, errors.New("task must provide at least one reward")
	}
	return slices.Sorted(maps.Keys(currencies)), nil
}

func decodeTaskConfigurationMaps(conditionRaw, rewardsRaw []byte) (map[string]any, map[string]any, error) {
	if err := progression.ValidateTaskConfiguration(conditionRaw, rewardsRaw); err != nil {
		return nil, nil, err
	}
	condition := make(map[string]any)
	conditionDecoder := json.NewDecoder(bytes.NewReader(conditionRaw))
	conditionDecoder.UseNumber()
	if err := conditionDecoder.Decode(&condition); err != nil {
		return nil, nil, fmt.Errorf("decode task condition: %w", err)
	}
	rewards := make(map[string]any)
	rewardsDecoder := json.NewDecoder(bytes.NewReader(rewardsRaw))
	rewardsDecoder.UseNumber()
	if err := rewardsDecoder.Decode(&rewards); err != nil {
		return nil, nil, fmt.Errorf("decode task rewards: %w", err)
	}
	return condition, rewards, nil
}

func normalizeTaskCurrencyRewards(rawCurrencies map[string]any) (map[string]int64, error) {
	currencies := make(map[string]int64, len(rawCurrencies))
	for rawCode, value := range rawCurrencies {
		code := normalizeCode(rawCode)
		amount, integer := taskInteger(value)
		if code == "" || !integer || amount <= 0 || amount > progression.MaxCurrencyBalance {
			return nil, errors.New("task currency rewards require a currency code and an integer amount from 1 to 100000000000000")
		}
		if _, duplicate := currencies[code]; duplicate {
			return nil, errTaskCurrencyRewardDuplicate
		}
		currencies[code] = amount
	}
	return currencies, nil
}

func stringIn(value string, allowed ...string) bool {
	return slices.Contains(allowed, value)
}

const taskDefinitionFields = `id,public_id,code,name,description,icon,translations,refresh_period,condition,rewards,status,archived_at is not null,
 coalesce((select public_id from task_definitions previous where previous.id=current_task.previous_id),'')`
const taskDefinitionSelect = `select ` + taskDefinitionFields + ` from task_definitions current_task `

func scanTaskDefinition(row pgx.Row, extra ...any) (int64, taskPayload, error) {
	var id int64
	var t taskPayload
	var translations, condition, rewards []byte
	fields := []any{&id, &t.PublicID, &t.Code, &t.Name, &t.Description, &t.Icon, &translations, &t.RefreshPeriod, &condition, &rewards, &t.Status, &t.Archived, &t.PreviousID}
	err := row.Scan(append(fields, extra...)...)
	if err == nil {
		t.Translations, err = decodeStoredJSONObject(translations, "task translations")
	}
	if err == nil {
		t.Condition, t.Rewards, err = decodeTaskConfigurationMaps(condition, rewards)
	}
	if err != nil {
		return 0, t, fmt.Errorf("task %s: %w", t.PublicID, err)
	}
	return id, t, nil
}
