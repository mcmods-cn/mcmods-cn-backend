package httpapi

import (
	"context"
	"encoding/json"
	"testing"

	"mcmods-cn-backend/internal/lifecycle"
)

func TestWave7ReviewAndTemplateVersion(t *testing.T) {
	raw, err := json.Marshal(requireAllContentReviews())
	var flags map[string]*bool
	if err != nil || json.Unmarshal(raw, &flags) != nil || !completeReviewPolicy(flags) {
		t.Fatal(err)
	}
	for key, flag := range flags {
		if flag == nil || !*flag {
			t.Fatalf("fail-open policy %s", key)
		}
		flags[key] = nil
		if completeReviewPolicy(flags) {
			t.Fatalf("missing %s", key)
		}
		flags[key] = flag
	}
	current := defaultNotificationTemplateConfig()
	change := current.Templates[0]
	original := change.Translations["en-US"]
	change.Translations = map[string]localizedNotificationTemplate{"zh-CN": {Title: "修改", Body: "正文"}}
	delta := notificationTemplateConfig{Templates: []notificationTemplateDefinition{change}}
	next, conflict := patchTemplates(current, delta)
	if conflict != nil || next.Templates[0].Translations["en-US"] != original {
		t.Fatal(conflict)
	}
	next = versionNotificationTemplateChanges(current, next)
	if _, conflict = patchTemplates(next, delta); conflict == nil {
		t.Fatal("stale template overwrote current version")
	}
}

func TestWave7TaskArchiveAndActivityCursorIntegration(t *testing.T) {
	f := newTEST042Fixture(t)
	grantTEST044Permissions(t, f.ctx, f.db, f.userIDs[f.reviewer], "task.write", "task.read", "activity.read")
	const path = "/api/v1/admin/tasks"
	task := taskPayload{Code: "wave7_task", Name: "Task", RefreshPeriod: "daily", Condition: map[string]any{"action": "create", "objectType": "mod", "metric": "count", "target": 2}, Status: "active"}
	for _, invalid := range []map[string]any{{"currencies": map[string]int64{"diamond": maxCurrencyBalance + 1}}, {"experience": 1000000000001}} {
		task.Rewards = invalid
		f.require(t, f.reviewer, "POST", path, task, 400)
	}
	task.Rewards = map[string]any{"currencies": map[string]int64{"diamond": maxCurrencyBalance}}
	old := decodeTEST022Data[taskPayload](t, f.require(t, f.reviewer, "POST", path, task, 201))
	uid := f.userIDs[f.editor]
	if _, err := f.db.Exec(f.ctx, `insert into user_task_progress(user_id,task_id,period_key,progress) select $1,id,'2026-12-23',1 from task_definitions where public_id=$2`, uid, old.PublicID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.Exec(f.ctx, `insert into pending_experience_rewards(user_id,reference_key,amount) select $1,id::text||':2026-12-23',1 from task_definitions where public_id=$2`, uid, old.PublicID); err != nil {
		t.Fatal(err)
	}
	task.Condition["target"] = 3
	next := decodeTEST022Data[taskPayload](t, f.require(t, f.reviewer, "PUT", path+"/"+old.PublicID, task, 200))
	if next.PublicID == old.PublicID || next.PreviousID != old.PublicID {
		t.Fatal(old, next)
	}
	f.require(t, f.reviewer, "DELETE", path+"/"+next.PublicID, nil, 200)
	view := decodeTEST022Data[struct{ Items []taskPayload }](t, f.require(t, f.reviewer, "GET", path, nil, 200))
	found := false
	for _, entry := range view.Items {
		if entry.PublicID == old.PublicID && entry.Archived && entry.PendingExperienceRewards == 1 {
			found = true
		}
	}
	if !found {
		t.Fatal("archived task missed its pending experience")
	}
	var history, versions int
	if err := f.db.QueryRow(f.ctx, `select count(progress),count(*) from task_definitions t left join user_task_progress p on t.id=p.task_id where t.code='wave7_task' and archived_at is not null`).Scan(&history, &versions); err != nil || history != 1 || versions != 2 {
		t.Fatal(history, versions, err)
	}
	if _, err := f.db.Exec(f.ctx, `insert into user_activity_events(user_id,action_id,object_type_id,occurred_at) select $1,3,7,now() from generate_series(1,6)`, uid); err != nil {
		t.Fatal(err)
	}
	const activity = "/api/v1/admin/activity?limit=2"
	type page struct {
		Items      []struct{ ID string }
		NextCursor string
		HasMore    bool
	}
	get := func(cursor string) page {
		return decodeTEST022Data[page](t, f.require(t, f.reviewer, "GET", activity+"&cursor="+cursor, nil, 200))
	}
	seen := map[string]bool{}
	first := get("")
	if first.NextCursor == "" {
		t.Fatal(first)
	}
	if _, err := f.db.Exec(f.ctx, `insert into user_activity_events(user_id,action_id,object_type_id,occurred_at) values($1,3,7,now())`, uid); err != nil {
		t.Fatal(err)
	}
	for p := first; ; p = get(p.NextCursor) {
		for _, item := range p.Items {
			if item.ID == "" || seen[item.ID] {
				t.Fatal(item)
			}
			seen[item.ID] = true
		}
		if !p.HasMore {
			break
		}
		if p.NextCursor == "" {
			t.Fatal("missing cursor")
		}
	}
	if len(seen) != 6 {
		t.Fatal(seen)
	}
	for _, filter := range []string{"&page=8", "&offset=10", "&from=bogus", "&to=", "&from=2026-12-01T00:00:00Z&to=2025-01-01T00:00:00Z", "&action=create&cursor=" + first.NextCursor} {
		f.require(t, f.reviewer, "GET", activity+filter, nil, 400)
	}
}

func TestWave7StopLevelBatchesPreservesCursorAndRetriesIntegration(t *testing.T) {
	f := newTEST013Fixture(t)
	worker := NewLevelRecalculationWorker(f.db)
	var job claimedLevelRecalculationJob
	job.lockToken = "owned"
	if err := f.db.QueryRow(f.ctx, `insert into level_recalculation_jobs(config_version,status,attempts,locked_by,lease_expires_at,cursor_user_id)
 values(39001,'processing',2,$1,now()+interval '1 minute',721) returning id`, job.lockToken).Scan(&job.id); err != nil {
		t.Fatal(err)
	}
	g := lifecycle.New(1, 1, nil)
	var scope context.Context
	g.Register("stop-between-batches", func(ctx context.Context) error { scope = ctx; return nil })
	if err := g.Start(f.ctx); err != nil {
		t.Fatal(err)
	}
	g.StopClaim()
	if err := worker.process(scope, job); err != nil {
		t.Fatal(err)
	}
	var cursor, attempts int
	var queued bool
	if err := f.db.QueryRow(f.ctx, `select cursor_user_id,attempts,status='queued' and locked_by='' and lease_expires_at is null from level_recalculation_jobs where id=$1`, job.id).Scan(&cursor, &attempts, &queued); err != nil || cursor != 721 || attempts != 1 || !queued {
		t.Fatal(cursor, attempts, queued, err)
	}
}
