package database

// Initialization and upgrade run this same repair under their schema lock.
func catalogP1RepairStatements() []string {
	return []string{
		`alter table seed_crawler_candidates
			add column if not exists translation_source jsonb,
			add column if not exists translation_retry_at timestamptz not null default now()`,
		`alter table seed_crawler_translation_tasks
			add column if not exists source_hash text not null default '',
			add column if not exists translation_result jsonb,
			add column if not exists retry_at timestamptz not null default now()`,
		`create index if not exists idx_seed_crawler_translation_retries
			on seed_crawler_candidates(project_type,translation_retry_at,id)
			where translation_source is not null and drafted_at is null and status in ('candidate','failed')`,
		`update seed_crawler_candidates c set translation_source=d.payload,translation_retry_at=now()
			from user_drafts d join users u on u.id=d.user_id
			where c.drafted_at is not null and c.translation_source is null and c.translation_retry_at<>'infinity'
				and c.status in ('draft','submitted','submitting','failed')
				and d.kind='seed_crawler_import' and d.draft_key='seed-crawler:'||c.external_project_id
				and d.id=(select newest.id from user_drafts newest
					where newest.user_id=d.user_id and newest.draft_key=d.draft_key and newest.kind=d.kind
						and (newest.submitted_at is not null)=(c.status='submitted')
					order by newest.updated_at desc,newest.id desc limit 1)
				and u.username='autobot' and lower(u.email)='autobot@mcmods.cn'
				and exists(select 1 from seed_crawler_translation_tasks task where task.candidate_id=c.id and task.source_hash='')`,
		`do $$
		declare project record; candidate text; suffix integer;
		begin
			for project in select id,public_id,project_type from simple_projects where btrim(slug)='' order by id for update loop
				candidate := project.public_id;
				suffix := 0;
				while exists(select 1 from simple_projects where project_type=project.project_type and slug=candidate) loop
					suffix := suffix+1;
					candidate := project.public_id||'-'||suffix::text;
				end loop;
				update simple_projects set slug=candidate where id=project.id;
			end loop;
			if not exists(select 1 from pg_constraint where conrelid='simple_projects'::regclass
				and conname='simple_projects_nonempty_slug') then
				alter table simple_projects add constraint simple_projects_nonempty_slug check(btrim(slug)<>'');
			end if;
		end $$`,
	}
}
