package progression

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"mcmods-cn-backend/internal/activity"
	"mcmods-cn-backend/internal/activitycatalog"
	"mcmods-cn-backend/internal/querycache"
)

type Service struct {
	db    *pgxpool.Pool
	cache *querycache.Cache
}

type taskCondition struct {
	Action         string `json:"action"`
	ObjectType     string `json:"objectType"`
	ObjectPublicID string `json:"objectPublicId"`
	Metric         string `json:"metric"`
	Target         int64  `json:"target"`
}

type taskRewards struct {
	Experience int64            `json:"experience"`
	Currencies map[string]int64 `json:"currencies"`
}

type taskDefinition struct {
	ID            int64
	RefreshPeriod string
	Condition     taskCondition
	Rewards       taskRewards
}

type progressKey struct {
	UserID    int64
	TaskID    int64
	PeriodKey string
}

type progressDelta struct {
	Task   taskDefinition
	Amount int64
}

func NewService(db *pgxpool.Pool, cache *querycache.Cache) *Service {
	return &Service{db: db, cache: cache}
}

func (s *Service) ProcessActivityBatch(ctx context.Context, events []activity.Event) error {
	if s == nil || s.db == nil || len(events) == 0 {
		return nil
	}
	events = slices.Clone(events)
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err = s.ProcessActivityBatchTx(ctx, tx, events); err != nil {
		return err
	}
	if err = tx.Commit(ctx); err != nil {
		return err
	}
	s.ActivityBatchCommitted(ctx, events)
	return nil
}

func (s *Service) ProcessActivityBatchTx(ctx context.Context, tx pgx.Tx, events []activity.Event) error {
	if s == nil || tx == nil || len(events) == 0 {
		return nil
	}
	for i := range events {
		events[i].RoleChanged = false
	}
	durable := false
	for _, e := range events {
		if e.ActionID != activity.ActionView {
			durable = true
			break
		}
	}
	if !durable {
		return nil
	}
	tasks, err := s.tasksForEvents(ctx, tx, events)
	if err != nil || len(tasks) == 0 {
		return err
	}
	timezones, err := s.userTimezones(ctx, tx, events)
	if err != nil {
		return err
	}
	type target struct{ action, object int16 }
	byTarget := make(map[target][]taskDefinition)
	for _, task := range tasks {
		k := target{activitycatalog.ActionID(task.Condition.Action), activitycatalog.ObjectTypeID(task.Condition.ObjectType)}
		if k.action > 0 && k.object > 0 {
			byTarget[k] = append(byTarget[k], task)
		}
	}
	locations := batchLocations{"": time.UTC}
	deltas := make(map[progressKey]progressDelta)
	for _, event := range events {
		zone := timezones[event.UserID]
		if event.Reward != nil {
			zone = event.Reward.Timezone
		}
		location := locations.resolve(zone)
		for _, task := range byTarget[target{event.ActionID, event.ObjectTypeID}] {
			if event.Reward != nil && !slices.Contains(event.Reward.Tasks, task.ID) {
				continue
			}
			if !matchesTask(task.Condition, event) {
				continue
			}
			amount := int64(1)
			if task.Condition.Metric == "markdown_bytes" {
				amount = int64(event.MarkdownAddedBytes)
			}
			if amount <= 0 {
				continue
			}
			key := progressKey{
				UserID:    event.UserID,
				TaskID:    task.ID,
				PeriodKey: PeriodKey(task.RefreshPeriod, event.OccurredAt, location),
			}
			value := deltas[key]
			value.Task = task
			value.Amount += amount
			deltas[key] = value
		}
	}
	if len(deltas) == 0 {
		return nil
	}
	keys := slices.Collect(maps.Keys(deltas))
	slices.SortFunc(keys, func(a, b progressKey) int {
		return cmp.Or(cmp.Compare(a.UserID, b.UserID), cmp.Compare(a.TaskID, b.TaskID), cmp.Compare(a.PeriodKey, b.PeriodKey))
	})
	users, tasksIDs, amounts := make([]int64, len(keys)), make([]int64, len(keys)), make([]int64, len(keys))
	periods := make([]string, len(keys))
	for i, key := range keys {
		users[i], tasksIDs[i], periods[i], amounts[i] = key.UserID, key.TaskID, key.PeriodKey, deltas[key].Amount
	}
	rows, err := tx.Query(ctx, `insert into user_task_progress(user_id,task_id,period_key,progress,updated_at)
 select u,t,p,n,now() from unnest($1::bigint[],$2::bigint[],$3::text[],$4::bigint[]) as input(u,t,p,n)
 order by u,t,p collate "C" on conflict(user_id,task_id,period_key) do update
 set progress=user_task_progress.progress+excluded.progress,updated_at=now()
 returning user_id,task_id,period_key,progress,rewarded_at is null`, users, tasksIDs, periods, amounts)
	if err != nil {
		return err
	}
	eligible := map[progressKey]bool{}
	for rows.Next() {
		var key progressKey
		var progress int64
		var unpaid bool
		if err = rows.Scan(&key.UserID, &key.TaskID, &key.PeriodKey, &progress, &unpaid); err != nil {
			rows.Close()
			return err
		}
		eligible[key] = unpaid && progress >= deltas[key].Task.Condition.Target
	}
	if err = rows.Err(); err != nil {
		return err
	}
	changed := map[int64]bool{}
	for _, key := range keys {
		if eligible[key] {
			if err = s.rewardProgress(ctx, tx, key, deltas[key], changed); err != nil {
				return err
			}
		}
	}
	for i := range events {
		events[i].RoleChanged = changed[events[i].UserID]
	}
	return nil
}

// ActivityBatchCommitted runs only after the database commit. Removing the
// short-lived shared version pointer makes the next authorization read load
// the trigger-maintained version without making cache availability part of the
// durable projection transaction.
func (s *Service) ActivityBatchCommitted(ctx context.Context, events []activity.Event) {
	if s == nil || s.cache == nil {
		return
	}
	seen := make(map[int64]struct{}, len(events))
	keys := make([]string, 0, len(events))
	for _, event := range events {
		if !event.RoleChanged || event.UserID <= 0 {
			continue
		}
		if _, exists := seen[event.UserID]; exists {
			continue
		}
		seen[event.UserID] = struct{}{}
		keys = append(keys, querycache.UserPermissionVersionKey(event.UserID))
	}
	s.cache.Delete(ctx, keys...)
}

// batchLocations holds one resolution per distinct timezone for this transaction.
type batchLocations map[string]*time.Location

func (locations batchLocations) resolve(name string) *time.Location {
	if location := locations[name]; location != nil {
		return location
	}
	location, err := time.LoadLocation(name)
	if err != nil {
		location = time.UTC
	}
	locations[name] = location
	return location
}

type progressionQueryer interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}

func (s *Service) userTimezones(ctx context.Context, queryer progressionQueryer, events []activity.Event) (map[int64]string, error) {
	userIDs := make([]int64, 0, len(events))
	seen := make(map[int64]struct{}, len(events))
	for _, event := range events {
		if event.UserID <= 0 || event.Reward != nil {
			continue
		}
		if _, exists := seen[event.UserID]; exists {
			continue
		}
		seen[event.UserID] = struct{}{}
		userIDs = append(userIDs, event.UserID)
	}
	result := make(map[int64]string, len(userIDs))
	if len(userIDs) == 0 {
		return result, nil
	}
	rows, err := queryer.Query(ctx, `select id,timezone from users where id=any($1::bigint[])`, userIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var userID int64
		var timezone string
		if err = rows.Scan(&userID, &timezone); err != nil {
			return nil, err
		}
		result[userID] = timezone
	}
	return result, rows.Err()
}

func (s *Service) activeTasks(ctx context.Context, queryer progressionQueryer) ([]taskDefinition, error) {
	rows, err := queryer.Query(ctx, `select id,refresh_period,condition,rewards from task_definitions where status='active'`)
	if err != nil {
		return nil, err
	}
	result := make([]taskDefinition, 0)
	requiredCurrencies := make(map[string]int64)
	for rows.Next() {
		var task taskDefinition
		var conditionRaw, rewardsRaw []byte
		if err = rows.Scan(&task.ID, &task.RefreshPeriod, &conditionRaw, &rewardsRaw); err != nil {
			rows.Close()
			return nil, err
		}
		task.Condition, task.Rewards, err = decodeTaskConfiguration(conditionRaw, rewardsRaw)
		if err != nil {
			rows.Close()
			return nil, fmt.Errorf("decode active task %d configuration: %w", task.ID, err)
		}
		result = append(result, task)
		for code := range task.Rewards.Currencies {
			requiredCurrencies[code] = task.ID
		}
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	if len(requiredCurrencies) == 0 {
		return result, nil
	}
	codes := make([]string, 0, len(requiredCurrencies))
	for code := range requiredCurrencies {
		codes = append(codes, code)
	}
	sort.Strings(codes)
	currencyRows, err := queryer.Query(ctx, `select code from currencies where status='active' and code=any($1::text[])`, codes)
	if err != nil {
		return nil, fmt.Errorf("validate active task reward currencies: %w", err)
	}
	for currencyRows.Next() {
		var code string
		if err = currencyRows.Scan(&code); err != nil {
			currencyRows.Close()
			return nil, fmt.Errorf("decode active task reward currency: %w", err)
		}
		delete(requiredCurrencies, code)
	}
	if err = currencyRows.Err(); err != nil {
		currencyRows.Close()
		return nil, fmt.Errorf("read active task reward currencies: %w", err)
	}
	currencyRows.Close()
	if len(requiredCurrencies) > 0 {
		for _, code := range codes {
			if taskID, missing := requiredCurrencies[code]; missing {
				return nil, fmt.Errorf("active task %d reward currency %q is unavailable", taskID, code)
			}
		}
	}
	return result, nil
}

func matchesTask(condition taskCondition, event activity.Event) bool {
	taskActionID := activitycatalog.ActionID(condition.Action)
	if taskActionID == 0 || taskActionID != event.ActionID {
		return false
	}
	taskObjectTypeID := activitycatalog.ObjectTypeID(condition.ObjectType)
	if taskObjectTypeID == 0 || taskObjectTypeID != event.ObjectTypeID {
		return false
	}
	if condition.ObjectPublicID != "" && condition.ObjectPublicID != event.ObjectPublicID {
		return false
	}
	return condition.Metric == "count" || condition.Metric == "markdown_bytes"
}

func PeriodKey(refreshPeriod string, timestamp time.Time, location *time.Location) string {
	if location == nil {
		location = time.UTC
	}
	timestamp = timestamp.In(location)
	switch refreshPeriod {
	case "daily":
		return timestamp.Format("2006-01-02")
	case "weekly":
		year, week := timestamp.ISOWeek()
		return fmt.Sprintf("%04d-W%02d", year, week)
	case "monthly":
		return timestamp.Format("2006-01")
	default:
		return "all"
	}
}

func (s *Service) rewardProgress(ctx context.Context, tx pgx.Tx, key progressKey, delta progressDelta, changed map[int64]bool) error {
	var rewarded time.Time
	var err error
	err = tx.QueryRow(ctx, `update user_task_progress
		set completed_at=coalesce(completed_at,now()),rewarded_at=now(),updated_at=now()
		where user_id=$1 and task_id=$2 and period_key=$3 and rewarded_at is null
		returning rewarded_at`, key.UserID, key.TaskID, key.PeriodKey).Scan(&rewarded)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	referenceKey := strconv.FormatInt(key.TaskID, 10) + ":" + key.PeriodKey
	if delta.Task.Rewards.Experience > 0 {
		if err = s.grantExperience(ctx, tx, key.UserID, delta.Task.Rewards.Experience, "task_reward", referenceKey, changed); err != nil {
			return err
		}
	}
	for _, currencyCode := range slices.Sorted(maps.Keys(delta.Task.Rewards.Currencies)) {
		amount := delta.Task.Rewards.Currencies[currencyCode]
		if amount <= 0 {
			continue
		}
		if err = grantCurrency(ctx, tx, key.UserID, currencyCode, amount, "task_reward", "task", referenceKey); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) grantExperience(ctx context.Context, tx pgx.Tx, userID, amount int64, reason, referenceKey string, changed map[int64]bool) error {
	// Lock configuration before experience. Config writers supersede jobs
	// whose workers can already hold a job lock and be waiting on experience.
	thresholds, trackCode, err := levelConfiguration(ctx, tx)
	if err != nil {
		return err
	}
	var experience int64
	err = tx.QueryRow(ctx, `insert into user_experience(user_id,experience,level,updated_at)
		values($1,$2,0,now())
		on conflict(user_id) do update
		set experience=user_experience.experience+excluded.experience,updated_at=now() where user_experience.experience<=9223372036854775807-excluded.experience
		returning experience`, userID, amount).Scan(&experience)
	if errors.Is(err, pgx.ErrNoRows) {
		_, err = tx.Exec(ctx, `insert into pending_experience_rewards(user_id,reference_key,amount) values($1,$2,$3) on conflict do nothing`, userID, referenceKey, amount)
		return err
	}
	if err != nil {
		return err
	}
	level := LevelForExperience(experience, thresholds)
	if _, err = tx.Exec(ctx, `update user_experience set level=$2,updated_at=now() where user_id=$1 and level is distinct from $2`, userID, level); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `insert into experience_transactions(user_id,amount_delta,experience_after,reason,reference_type,reference_key)
		values($1,$2,$3,$4,'task',$5)`, userID, amount, experience, reason, referenceKey); err != nil {
		return err
	}
	modified, err := syncTrackRole(ctx, tx, userID, trackCode, level)
	if modified {
		changed[userID] = true
	}
	return err
}

// InitializeMemberTx binds a new account before its first session or any XP
// event. Repeated calls must never reset existing experience or issue rewards.
func InitializeMemberTx(ctx context.Context, tx pgx.Tx, userID int64) error {
	thresholds, track, err := levelConfiguration(ctx, tx)
	if err != nil {
		return err
	}
	level := LevelForExperience(0, thresholds)
	tag, err := tx.Exec(ctx, `insert into user_experience(user_id,experience,level)
		values($1,0,$2) on conflict(user_id) do nothing`, userID, level)
	if err != nil || tag.RowsAffected() == 0 || level == 0 || track == "" {
		return err
	}
	return SyncTrackRole(ctx, tx, userID, track, level)
}

func levelConfiguration(ctx context.Context, tx pgx.Tx) ([]int64, string, error) {
	var thresholds []int64
	var trackCode *string
	// A concurrent config edit must either precede this read or enqueue its
	// recalculation after the new experience row and binding are visible.
	err := tx.QueryRow(ctx, `select level_thresholds,role_track_code from level_system_config where singleton for share`).Scan(&thresholds, &trackCode)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	if trackCode == nil {
		return thresholds, "", nil
	}
	return thresholds, *trackCode, nil
}

func LevelForExperience(experience int64, thresholds []int64) int {
	level := 0
	for index, threshold := range thresholds {
		if experience < threshold {
			break
		}
		level = index + 1
	}
	return level
}

func SyncTrackRole(ctx context.Context, tx pgx.Tx, userID int64, trackCode string, level int) error {
	_, err := syncTrackRole(ctx, tx, userID, trackCode, level)
	return err
}

func syncTrackRole(ctx context.Context, tx pgx.Tx, userID int64, trackCode string, level int) (bool, error) {
	var locked int64
	if err := tx.QueryRow(ctx, `select id from users where id=$1 for no key update`, userID).Scan(&locked); err != nil {
		return false, err
	}
	var desired *int64
	if level > 0 && trackCode != "" {
		if err := tx.QueryRow(ctx, `select (select role_id from
 (select role_id,position from permission_role_track_roles where track_code=$1 order by position limit $2) roles
 order by position desc limit 1)`, trackCode, level).Scan(&desired); err != nil {
			return false, err
		}
	}
	var total, matching int
	if err := tx.QueryRow(ctx, `select count(*),count(*) filter(where role_id=$2 and source_key=$3)
 from user_role_bindings where user_id=$1 and source='level_track'`, userID, desired, trackCode).Scan(&total, &matching); err != nil {
		return false, err
	}
	if total == matching && (desired == nil || matching == 1) {
		return false, nil
	}
	if total > 0 {
		if _, err := tx.Exec(ctx, `delete from user_role_bindings where user_id=$1 and source='level_track'`, userID); err != nil {
			return false, err
		}
	}
	if desired != nil {
		if _, err := tx.Exec(ctx, `insert into user_role_bindings(user_id,role_id,source,source_key) values($1,$2,'level_track',$3)`, userID, desired, trackCode); err != nil {
			return false, err
		}
	}
	return true, nil
}

func grantCurrency(ctx context.Context, tx pgx.Tx, userID int64, currencyCode string, amount int64, transactionType, referenceType, referenceKey string) error {
	if amount <= 0 || amount > MaxCurrencyBalance {
		return fmt.Errorf("task %s invalid currency reward", referenceKey)
	}
	var currencyID int64
	if err := tx.QueryRow(ctx, `select id from currencies where code=$1 and status='active' for share`, currencyCode).Scan(&currencyID); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `select credit_currency_reward($1,$2,$3,$4,$5,$6,$6,null,'{}')`, userID, currencyID, amount, transactionType, referenceType, referenceKey)
	return err
}
