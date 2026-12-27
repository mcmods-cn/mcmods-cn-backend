package progression

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/jackc/pgx/v5"
	"mcmods-cn-backend/internal/activity"
	"slices"
)

// Preflight is intentionally strict. During live projection isolate a bad
// definition without dropping either the event facts or its reward evidence.
func VerifyPolicies(ctx context.Context, db progressionQueryer) error {
	_, err := (&Service{}).activeTasks(ctx, db)
	return err
}
func (s *Service) tasksForEvents(ctx context.Context, tx pgx.Tx, events []activity.Event) ([]taskDefinition, error) {
	ids := map[int64]bool{}
	for _, e := range events {
		if e.Reward == nil {
			return s.activeTasks(ctx, tx)
		}
		if e.Reward.Timezone == "" {
			// A pre-upgrade intent has no recoverable version or timezone. No
			// projection against a newer policy is permitted.
			if err := saveException(ctx, tx, e, 0, "legacy_policy_unknown"); err != nil {
				return nil, err
			}
			continue
		}
		for _, id := range e.Reward.Tasks {
			ids[id] = true
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	keys := make([]int64, 0, len(ids))
	for id := range ids {
		keys = append(keys, id)
	}
	rows, err := tx.Query(ctx, `select id,refresh_period,condition,rewards from task_definitions where id=any($1::bigint[]) order by id`, keys)
	if err != nil {
		return nil, err
	}
	var tasks []taskDefinition
	for rows.Next() {
		var t taskDefinition
		var cond, reward []byte
		if err = rows.Scan(&t.ID, &t.RefreshPeriod, &cond, &reward); err != nil {
			rows.Close()
			return nil, err
		}
		t.Condition, t.Rewards, err = decodeTaskConfiguration(cond, reward)
		if err == nil {
			tasks = append(tasks, t)
		}
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	valid := tasks[:0]
	for _, t := range tasks {
		ok := true
		for code := range t.Rewards.Currencies {
			var active bool
			if err = tx.QueryRow(ctx, `select exists(select from currencies where code=$1 and status='active')`, code).Scan(&active); err != nil {
				return nil, err
			}
			ok = ok && active
		}
		if ok {
			valid = append(valid, t)
			delete(ids, t.ID)
		}
	}
	for id := range ids {
		for _, e := range events {
			if slices.Contains(e.Reward.Tasks, id) {
				if err = saveException(ctx, tx, e, id, "invalid_policy_or_currency"); err != nil {
					return nil, err
				}
			}
		}
	}
	return valid, nil
}
func saveException(ctx context.Context, tx pgx.Tx, e activity.Event, id int64, reason string) error {
	raw, err := json.Marshal(struct {
		Event activity.Event
		Zone  string
	}{e, e.Reward.Timezone})
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `insert into activity_reward_exceptions(intent_id,task_id,reason,event) values($1,$2,$3,$4)
 on conflict do nothing`, e.Reward.IntentID, id, reason, raw)
	return err
}

// ReplayReward replays just the isolated policy. Never write the activity fact twice.
func (s *Service) ReplayReward(ctx context.Context, intent, task int64) error {
	if task <= 0 {
		return errors.New("cannot infer legacy task eligibility")
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var raw []byte
	err = tx.QueryRow(ctx, `select event from activity_reward_exceptions where intent_id=$1 and task_id=$2 and applied_at is null for update`, intent, task).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var record struct {
		Event activity.Event
		Zone  string
	}
	if err = json.Unmarshal(raw, &record); err != nil {
		return err
	}
	record.Event.Reward = &activity.RewardPolicy{IntentID: intent, Tasks: []int64{task}, Timezone: record.Zone}
	events := []activity.Event{record.Event}
	if _, err = tx.Exec(ctx, `update activity_reward_exceptions set applied_at=now() where intent_id=$1 and task_id=$2`, intent, task); err != nil {
		return err
	}
	valid, err := s.tasksForEvents(ctx, tx, events)
	if err != nil {
		return err
	}
	if len(valid) != 1 {
		return errors.New("task still unavailable")
	}
	if err = s.ProcessActivityBatchTx(ctx, tx, events); err != nil {
		return err
	}
	if err = tx.Commit(ctx); err == nil {
		s.ActivityBatchCommitted(ctx, events)
	}
	return err
}
