package database

import "testing"

func TestW09UpgradeOnlyBindsOriginalAutobotSnapshotIntegration(t *testing.T) {
	ctx := t.Context()
	pool := newBaselineTestDatabase(t, ctx)
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	installPriorSchema(t, ctx, tx, 176, generation176Definition, generation176Baseline())
	if _, err = tx.Exec(ctx, `insert into users(username,email,password_hash) values('replacement','replacement@example.invalid','fixture');
 insert into seed_crawler_runs(status,actor_id) select 'completed',id from users where username='autobot';
 insert into seed_crawler_candidates(first_seen_run_id,last_seen_run_id,external_project_id,project_type,status,drafted_at,translation_source)
 select id,id,k,'mod','draft',now(),jsonb_build_object('externalProjectId',k,'importOrigin','seed_crawler_import','defaultLocale','en-US','primaryName','same')
 from seed_crawler_runs cross join unnest(array['valid','replacement','edited','expired','unrelated']) k;
 insert into user_drafts(user_id,draft_key,project_key,project_title,kind,title,edit_url,payload,expires_at)
 select u.id,'seed-crawler:'||external_project_id,'mod:'||external_project_id,'title','seed_crawler_import','title','/mods/new',
 case when external_project_id='edited' then translation_source||'{"primaryName":"edited"}'::jsonb else translation_source end,
 case when external_project_id='expired' then now()-interval '1 day' else now()+interval '1 day' end
 from seed_crawler_candidates c join users u on u.username=case when c.external_project_id='replacement' then 'replacement' else 'autobot' end
 where external_project_id<>'unrelated'`); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err = InitializeOrUpgrade(ctx, pool); err != nil {
			t.Fatal(err)
		}
		var matches, manual int
		err = pool.QueryRow(ctx, `select count(*) filter(where c.external_project_id='valid' and d.public_id is not null and d.payload=c.translation_source and c.translation_retry_at<=now()),
 count(*) filter(where c.external_project_id<>'valid' and c.bound_draft_id is null and c.translation_source is not null and c.review_state='binding_required' and c.translation_retry_at='infinity')
 from seed_crawler_candidates c left join user_drafts d on d.public_id=c.bound_draft_id`).Scan(&matches, &manual)
		if err != nil || matches != 1 || manual != 4 {
			t.Fatalf("bound=%d manual=%d err=%v", matches, manual, err)
		}
	}
}
