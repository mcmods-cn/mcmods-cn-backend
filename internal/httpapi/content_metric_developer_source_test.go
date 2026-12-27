package httpapi

import "testing"

func TestMetricEditorsUseOnlyTheEffectiveAccessSet(t *testing.T) {
	f := newTEST013Fixture(t)
	if _, err := f.db.Exec(f.ctx, `insert into users(username,email,password_hash)
 select 'metric'||n,'metric'||n||'@example.invalid','disabled-login' from generate_series(1,3) n`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.Exec(f.ctx, `insert into project_editor_assignments(target_route_id,user_id)
 select r.id,u.id from public_routes r,users u where r.entity_type='mod' and r.internal_id=$1 and u.username in ('metric1','metric2','metric3')`, f.modID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.Exec(f.ctx, `update project_editor_assignments set status='revoked' where user_id=(select id from users where username='metric3')`); err != nil {
		t.Fatal(err)
	}
	s := &Server{db: f.db}
	items, err := s.metricProjectEditorRows(f.ctx, metricTarget{Type: "mod", InternalID: f.modID}, collectionWindow{Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]int{}
	for _, item := range items {
		seen[item.Name]++
	}
	if seen["metric1"] != 1 || seen["metric2"] != 1 || seen["metric3"] != 0 {
		t.Fatalf("effective editor set: %v", seen)
	}
}
