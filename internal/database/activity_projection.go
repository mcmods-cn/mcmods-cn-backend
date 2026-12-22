package database

// Every COPY acquires daily keys in (user, UTC date) order, then total keys
// in user order. Recalculation takes the exclusive counterpart of the shared
// day lock, folding live shards and retained facts in one transaction.
func activityProjectionStatements() []string {
	return []string{
		`create function merge_action_counts(prior jsonb,delta jsonb) returns jsonb language sql immutable as $$
    select jsonb_object_agg(key,n) from (
        select key,sum(value::bigint) n from (
            select * from jsonb_each_text(prior) union all select * from jsonb_each_text(delta)
        ) values_by_key group by key
    ) merged
 $$`,
		`create or replace function accumulate_user_statistics() returns trigger as $$
		begin
			insert into user_statistics_daily(user_id,stat_date,action_count,view_count,edit_count,create_count,delete_count,
				markdown_added_bytes,markdown_deleted_bytes,action_counts,first_activity_at,last_activity_at)
			select user_id,stat_date,sum(n),sum(case when code='view' then n else 0 end),
                sum(case when code='edit' then n else 0 end),sum(case when code='create' then n else 0 end),
                sum(case when code='delete' then n else 0 end),sum(added),sum(removed),jsonb_object_agg(code,n),
                min(first_at),max(last_at)
            from (
                select e.user_id,(e.occurred_at at time zone 'UTC')::date stat_date,a.code,count(*) n,
                    sum(e.markdown_added_bytes) added,sum(e.markdown_deleted_bytes) removed,
                    min(e.occurred_at) first_at,max(e.occurred_at) last_at,
                    max(e.occurred_at) filter(where a.code='edit') last_edit,
                    max(e.occurred_at) filter(where a.code='create' and e.object_type_id=8) last_comment
                from inserted_events e join activity_actions a on a.id=e.action_id
                where e.user_id is not null group by e.user_id,stat_date,a.code
            ) per_action group by user_id,stat_date order by user_id,stat_date
            on conflict(user_id,stat_date) do update set
				action_count=user_statistics_daily.action_count+excluded.action_count,
				view_count=user_statistics_daily.view_count+excluded.view_count,
				edit_count=user_statistics_daily.edit_count+excluded.edit_count,
				create_count=user_statistics_daily.create_count+excluded.create_count,
				delete_count=user_statistics_daily.delete_count+excluded.delete_count,
				markdown_added_bytes=user_statistics_daily.markdown_added_bytes+excluded.markdown_added_bytes,
				markdown_deleted_bytes=user_statistics_daily.markdown_deleted_bytes+excluded.markdown_deleted_bytes,
				action_counts=merge_action_counts(user_statistics_daily.action_counts,excluded.action_counts),
				first_activity_at=least(user_statistics_daily.first_activity_at,excluded.first_activity_at),
				last_activity_at=greatest(user_statistics_daily.last_activity_at,excluded.last_activity_at),updated_at=now();
			insert into user_statistics_totals(user_id,action_count,view_count,edit_count,create_count,delete_count,
				markdown_added_bytes,markdown_deleted_bytes,action_counts,first_activity_at,last_activity_at,last_edit_at,last_comment_at)
			select user_id,sum(n),sum(case when code='view' then n else 0 end),
                sum(case when code='edit' then n else 0 end),sum(case when code='create' then n else 0 end),
                sum(case when code='delete' then n else 0 end),sum(added),sum(removed),jsonb_object_agg(code,n),
                min(first_at),max(last_at),max(last_edit),max(last_comment)
            from (
                select e.user_id,a.code,count(*) n,
                    sum(e.markdown_added_bytes) added,sum(e.markdown_deleted_bytes) removed,
                    min(e.occurred_at) first_at,max(e.occurred_at) last_at,
                    max(e.occurred_at) filter(where a.code='edit') last_edit,
                    max(e.occurred_at) filter(where a.code='create' and e.object_type_id=8) last_comment
                from inserted_events e join activity_actions a on a.id=e.action_id
                where e.user_id is not null group by e.user_id,a.code
            ) per_action group by user_id order by user_id
            on conflict(user_id) do update set
				action_count=user_statistics_totals.action_count+excluded.action_count,
				view_count=user_statistics_totals.view_count+excluded.view_count,
				edit_count=user_statistics_totals.edit_count+excluded.edit_count,
				create_count=user_statistics_totals.create_count+excluded.create_count,
				delete_count=user_statistics_totals.delete_count+excluded.delete_count,
				markdown_added_bytes=user_statistics_totals.markdown_added_bytes+excluded.markdown_added_bytes,
				markdown_deleted_bytes=user_statistics_totals.markdown_deleted_bytes+excluded.markdown_deleted_bytes,
				action_counts=merge_action_counts(user_statistics_totals.action_counts,excluded.action_counts),
				first_activity_at=least(user_statistics_totals.first_activity_at,excluded.first_activity_at),
				last_activity_at=greatest(user_statistics_totals.last_activity_at,excluded.last_activity_at),
				last_edit_at=greatest(user_statistics_totals.last_edit_at,excluded.last_edit_at),
				last_comment_at=greatest(user_statistics_totals.last_comment_at,excluded.last_comment_at),updated_at=now();
			return null;
		end $$ language plpgsql`,
		`drop trigger trg_user_activity_statistics on user_activity_events`,
		`create trigger trg_user_activity_statistics after insert on user_activity_events
    referencing new table as inserted_events for each statement execute function accumulate_user_statistics()`,
		`alter table site_daily_metrics rename to site_daily_base`,
		`create table site_activity_shards(metric_date date not null,shard smallint not null check(shard between 0 and 31),
    active_users bigint not null,actions bigint not null,updated_at timestamptz not null,primary key(metric_date,shard))`,
		`create view site_daily_metrics as
    select metric_date,coalesce(b.active_users,0)+coalesce(s.n,0) active_users,coalesce(b.views,0) views,
    coalesce(b.actions,0)+coalesce(s.a,0) actions,coalesce(b.new_users,0) new_users,coalesce(b.review_submissions,0) review_submissions,
    greatest(b.updated_at,s.updated_at) updated_at
    from site_daily_base b full join (select metric_date,sum(active_users)::bigint n,sum(actions)::bigint a,max(updated_at) updated_at
       from site_activity_shards group by metric_date) s using(metric_date)`,
		`create or replace function refresh_site_current_counters() returns void language plpgsql as $$
 declare today date:=(current_timestamp at time zone 'UTC')::date;
 start_at timestamptz:=today::timestamp at time zone 'UTC';
 end_at timestamptz:=(today+1)::timestamp at time zone 'UTC';
 begin
 insert into site_daily_base(metric_date,new_users,review_submissions,updated_at)
 values(today,(select count(*) from users where created_at>=start_at and created_at<end_at),
 (select count(*) from change_requests where submitted_at>=start_at and submitted_at<end_at),now())
 on conflict(metric_date) do update set new_users=excluded.new_users,
 review_submissions=excluded.review_submissions,updated_at=now();
 end $$`,
		`create or replace function record_site_activity_batch(event_times timestamptz[],actor_ids bigint[]) returns void as $$
		begin
			perform pg_advisory_xact_lock_shared(1936027697,activity_date-date '2000-01-01')
			from (select distinct (event_time at time zone 'UTC')::date activity_date
				from unnest(event_times) event_time order by activity_date) dates;
			with input as (
				select (value.event_time at time zone 'UTC')::date activity_date,value.user_id,value.user_id%32 shard,value.event_time
				from unnest(event_times,actor_ids) value(event_time,user_id)
				where value.user_id is not null
			), inserted_daily as (
				insert into site_daily_active_users(activity_date,user_id,first_seen_at)
				select activity_date,user_id,min(event_time) from input group by activity_date,user_id order by activity_date,user_id
				on conflict(activity_date,user_id) do nothing
				returning activity_date,user_id%32 shard
			), monthly as (
				insert into site_monthly_active_users(activity_month,user_id,last_active_date)
				select date_trunc('month',activity_date)::date,user_id,max(activity_date)
				from input group by date_trunc('month',activity_date)::date,user_id order by 1,2
				on conflict(activity_month,user_id) do update
				set last_active_date=greatest(site_monthly_active_users.last_active_date,excluded.last_active_date)
			), daily_counts as (
				select input.activity_date,input.shard shard,count(*) action_count,
					coalesce((select count(*) from inserted_daily inserted
						where inserted.activity_date=input.activity_date and inserted.shard=input.shard),0) active_count
				from input group by input.activity_date,input.shard
			)
			insert into site_activity_shards(metric_date,shard,active_users,actions,updated_at)
			select activity_date,shard,active_count,action_count,now() from daily_counts order by 1,2
			on conflict(metric_date,shard) do update set
				active_users=site_activity_shards.active_users+excluded.active_users,
				actions=site_activity_shards.actions+excluded.actions,updated_at=now();
		end;
		$$ language plpgsql`,

		`create or replace function refresh_site_daily_metrics(target_date date) returns void as $$
		declare
			day_start timestamptz := target_date::timestamp at time zone 'UTC';
			day_end timestamptz := (target_date+1)::timestamp at time zone 'UTC';
			active_count bigint; view_count bigint; action_count bigint;
			new_user_count bigint; review_count bigint;
		begin
			perform pg_advisory_xact_lock(1936027697,target_date-date '2000-01-01');
			delete from site_activity_shards where metric_date=target_date;
            with facts as (
                select user_id,min(occurred_at) first_at,count(*) n from user_activity_events
                where user_id is not null and occurred_at>=day_start and occurred_at<day_end group by user_id
                union all
                select user_id,first_activity_at,event_count from user_statistics_retained_actions where stat_date=target_date
            ), actors as (
                select user_id,min(first_at) first_at,sum(n) n from facts group by user_id
            ), daily as (
                insert into site_daily_active_users(activity_date,user_id,first_seen_at)
                select target_date,user_id,first_at from actors order by user_id
                on conflict(activity_date,user_id) do nothing
            ), monthly as (
                insert into site_monthly_active_users(activity_month,user_id,last_active_date)
                select date_trunc('month',target_date)::date,user_id,target_date from actors order by user_id
                on conflict(activity_month,user_id) do update
                set last_active_date=greatest(site_monthly_active_users.last_active_date,excluded.last_active_date)
            )
            select count(*),coalesce(sum(n),0) into active_count,action_count from actors;
            select coalesce(sum(views),0) into view_count from site_view_daily where metric_date=target_date;
			select count(*) into new_user_count from users where created_at>=day_start and created_at<day_end;
			select count(*) into review_count from change_requests where submitted_at>=day_start and submitted_at<day_end;
			insert into site_daily_base(metric_date,active_users,views,actions,new_users,review_submissions,updated_at)
			values(target_date,active_count,view_count,action_count,new_user_count,review_count,now())
			on conflict(metric_date) do update set active_users=excluded.active_users,views=excluded.views,
				actions=excluded.actions,new_users=excluded.new_users,review_submissions=excluded.review_submissions,
				updated_at=now();
		end;
		$$ language plpgsql`,
		`create or replace function sync_user_content_creation_fact() returns trigger as $$
		declare row_data jsonb; actor_id bigint; content_kind text; object_identifier text; review_state text; exists_now boolean; created_time timestamptz;
		begin
			row_data:=case when tg_op='DELETE' then to_jsonb(old) else to_jsonb(new) end;
			actor_id:=coalesce(nullif(row_data->>'submitted_by','')::bigint,nullif(row_data->>'author_id','')::bigint);
			if actor_id is null then
                if tg_op='UPDATE' then
                    row_data:=to_jsonb(old);
                    update user_content_creation_facts set current_exists=false,deleted_at=now(),updated_at=now()
                    where content_type=coalesce(nullif(tg_argv[0],''),nullif(row_data->>'project_type',''),nullif(row_data->>'kind',''),'other')
                        and object_key=coalesce(nullif(row_data->>'project_code',''),nullif(row_data->>'public_id','')) and current_exists;
                end if;
				if tg_op='DELETE' then return old; end if;
				return new;
			end if;
			content_kind:=coalesce(nullif(tg_argv[0],''),nullif(row_data->>'project_type',''),nullif(row_data->>'kind',''),'other');
			object_identifier:=coalesce(nullif(row_data->>'project_code',''),nullif(row_data->>'public_id',''));
			review_state:=coalesce(nullif(row_data->>'review_status',''),'pending');
			exists_now:=tg_op<>'DELETE' and coalesce(row_data->>'status','active')<>'deleted';
			created_time:=coalesce(nullif(row_data->>'created_at','')::timestamptz,now());
			insert into user_content_creation_facts(content_type,object_key,user_id,review_status,current_exists,created_at,deleted_at)
			values(content_kind,object_identifier,actor_id,review_state,exists_now,created_time,case when exists_now then null else now() end)
			on conflict(content_type,object_key) do update set user_id=excluded.user_id,review_status=excluded.review_status,
				current_exists=excluded.current_exists,deleted_at=excluded.deleted_at,updated_at=now();
			if tg_op='DELETE' then return old; end if;
			return new;
		end $$ language plpgsql`,
		`create index retained_actions_day on user_statistics_retained_actions(stat_date,user_id)`,
		`create table activity_recovery_audit(intent_id bigint not null, attempts integer not null, reason text not null check(btrim(reason)<>''),
    operator_name text not null default session_user,recovered_at timestamptz not null default now())`,
		`create function recover_activity_intent(target bigint, reason text) returns void language plpgsql as $$
 declare tries int;
 begin
    update activity_event_outbox set available_at=clock_timestamp(),attempts=0,last_error=''
      where id=target and available_at='infinity' returning old.attempts into tries;
    if not found then raise exception 'intent is not quarantined'; end if;
    insert into activity_recovery_audit(intent_id,attempts,reason) values(target,tries,reason);
 end $$`,
		`revoke execute on function recover_activity_intent(bigint,text) from public`,
	}
}
