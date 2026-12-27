package database

// communityP1UpgradeStatements runs under the schema installer transaction.
// The count backfill and its trigger become visible together. Historical draft
// snapshots keep their public IDs and payloads, including duplicate completions.
func communityP1UpgradeStatements() []string {
	return []string{
		`lock table comments,comment_closure in share row exclusive mode`,
		`create or replace function maintain_visible_comment_replies() returns trigger as $$
		declare
			parent bigint;
			delta integer := 0;
		begin
			if tg_op<>'INSERT' then
				parent := old.parent_id;
				if old.status in ('published','deleted') then delta := -1; end if;
			end if;
			if tg_op<>'DELETE' then
				parent := new.parent_id;
				if new.status in ('published','deleted') then delta := delta+1; end if;
			end if;
			if parent is not null and delta<>0 then
				update comments ancestor set descendant_count=ancestor.descendant_count+delta,
					child_count=ancestor.child_count+case when ancestor.id=parent then delta else 0 end
				from comment_closure path where path.descendant_id=parent and path.ancestor_id=ancestor.id;
			end if;
			return null;
		end;
		$$ language plpgsql`,
		`drop trigger if exists trg_comments_visible_replies on comments`,
		`create trigger trg_comments_visible_replies after insert or update of status or delete on comments
			for each row execute function maintain_visible_comment_replies()`,
		visibleCommentCountsBackfill,
		`alter table user_drafts add column if not exists completion_key text`,
		`with identities as (
			select draft.id,draft.user_id,case when request.public_id is not null then 'change:'||request.public_id
				else 'server:'||server.public_id end completion_key,draft.expires_at,draft.completion_key is not null marked
			from user_drafts draft left join change_requests request on request.id=draft.change_request_id
			left join minecraft_servers server on server.id=draft.review_target_id where draft.submitted_at is not null
		), canonical as (
			select distinct on (user_id,completion_key) id,completion_key from identities where completion_key is not null
			order by user_id,completion_key,marked desc,expires_at desc,id desc
		)
		update user_drafts draft set completion_key=canonical.completion_key from canonical
		where draft.id=canonical.id and draft.completion_key is null`,
		`create unique index if not exists idx_user_drafts_completion_key on user_drafts(user_id,completion_key) where completion_key is not null`,
		`alter table project_auto_update_runs add column if not exists leased_configured_at timestamptz`,
		recordSiteActivityBatchSQL,
		refreshSiteDailyMetricsSQL,
	}
}

const recordSiteActivityBatchSQL = `create or replace function record_site_activity_batch(event_times timestamptz[],actor_ids bigint[]) returns void as $$
		begin
			perform pg_advisory_xact_lock(1936027697,activity_date-date '2000-01-01')
			from (select distinct (event_time at time zone 'UTC')::date activity_date
				from unnest(event_times) event_time order by activity_date) dates;
			with input as (
				select (value.event_time at time zone 'UTC')::date activity_date,value.user_id,value.event_time
				from unnest(event_times,actor_ids) value(event_time,user_id)
				where value.user_id is not null
			), inserted_daily as (
				insert into site_daily_active_users(activity_date,user_id,first_seen_at)
				select activity_date,user_id,min(event_time) from input group by activity_date,user_id
				on conflict(activity_date,user_id) do nothing
				returning activity_date,true inserted
			), monthly as (
				insert into site_monthly_active_users(activity_month,user_id,last_active_date)
				select date_trunc('month',activity_date)::date,user_id,max(activity_date)
				from input group by date_trunc('month',activity_date)::date,user_id
				on conflict(activity_month,user_id) do update
				set last_active_date=greatest(site_monthly_active_users.last_active_date,excluded.last_active_date)
			), daily_counts as (
				select input.activity_date,count(*) action_count,
					coalesce((select count(*) from inserted_daily inserted
						where inserted.activity_date=input.activity_date and inserted.inserted),0) active_count
				from input group by input.activity_date
			)
			insert into site_daily_metrics(metric_date,active_users,actions,updated_at)
			select activity_date,active_count,action_count,now() from daily_counts
			on conflict(metric_date) do update set
				active_users=site_daily_metrics.active_users+excluded.active_users,
				actions=site_daily_metrics.actions+excluded.actions,updated_at=now();
		end;
		$$ language plpgsql`

const refreshSiteDailyMetricsSQL = `create or replace function refresh_site_daily_metrics(target_date date) returns void as $$
		declare
			day_start timestamptz := target_date::timestamp at time zone 'UTC';
			day_end timestamptz := (target_date+1)::timestamp at time zone 'UTC';
			active_count bigint; view_count bigint; action_count bigint;
			new_user_count bigint; review_count bigint;
		begin
			perform pg_advisory_xact_lock(1936027697,target_date-date '2000-01-01');
			select count(distinct user_id),count(*) into active_count,action_count
			from user_activity_events where user_id is not null and occurred_at>=day_start and occurred_at<day_end;
			select coalesce(sum(views),0) into view_count from site_view_daily where metric_date=target_date;
			select count(*) into new_user_count from users where created_at>=day_start and created_at<day_end;
			select count(*) into review_count from change_requests where submitted_at>=day_start and submitted_at<day_end;
			insert into site_monthly_active_users(activity_month,user_id,last_active_date)
			select date_trunc('month',target_date)::date,user_id,target_date
			from user_activity_events where user_id is not null and occurred_at>=day_start and occurred_at<day_end
			group by user_id
			on conflict(activity_month,user_id) do update
			set last_active_date=greatest(site_monthly_active_users.last_active_date,excluded.last_active_date);
			insert into site_daily_active_users(activity_date,user_id,first_seen_at)
			select target_date,user_id,min(occurred_at) from user_activity_events
			where user_id is not null and occurred_at>=day_start and occurred_at<day_end group by user_id
			on conflict(activity_date,user_id) do nothing;
			insert into site_daily_metrics(metric_date,active_users,views,actions,new_users,review_submissions,updated_at)
			values(target_date,active_count,view_count,action_count,new_user_count,review_count,now())
			on conflict(metric_date) do update set active_users=excluded.active_users,views=excluded.views,
				actions=excluded.actions,new_users=excluded.new_users,review_submissions=excluded.review_submissions,
				updated_at=now();
		end;
		$$ language plpgsql`

// Reused after the closure repair on upgrade. Keep the released text stable.
const visibleCommentCountsBackfill = `with counts as (
			select path.ancestor_id,count(*) descendants,count(*) filter(where path.depth=1) children
			from comment_closure path join comments reply on reply.id=path.descendant_id
			where path.depth>0 and reply.status in ('published','deleted') group by path.ancestor_id
		), totals as (
			select c.id,coalesce(counts.descendants,0) descendants,coalesce(counts.children,0) children
			from comments c left join counts on counts.ancestor_id=c.id
		)
		update comments c set descendant_count=totals.descendants,child_count=totals.children from totals
		where c.id=totals.id and (c.descendant_count,c.child_count)<>(totals.descendants,totals.children)`
