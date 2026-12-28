package userstats

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Options struct {
	AfterID      int64
	Progress     func(int, int64)
	UserPublicID string
	BatchSize    int
}

func NormalizeOptions(options Options) (Options, error) {
	if options.BatchSize == 0 {
		options.BatchSize = 200
	}
	if options.BatchSize < 1 || options.BatchSize > 1000 {
		return Options{}, errors.New("batch size must be between 1 and 1000")
	}
	return options, nil
}

func Reconcile(ctx context.Context, db *pgxpool.Pool, options Options) (int, error) {
	options, err := NormalizeOptions(options)
	if err != nil {
		return 0, err
	}
	if options.UserPublicID != "" {
		var userID int64
		if err = db.QueryRow(ctx, `select id from users where public_id=$1`, options.UserPublicID).Scan(&userID); err != nil {
			return 0, fmt.Errorf("resolve user: %w", err)
		}
		if err = reconcileUser(ctx, db, userID); err != nil {
			return 0, err
		}
		return 1, nil
	}
	processed := 0
	lastUserID := options.AfterID
	for {
		rows, queryErr := db.Query(ctx, `select id from users where id>$1 order by id limit $2`, lastUserID, options.BatchSize)
		if queryErr != nil {
			return processed, queryErr
		}
		ids := make([]int64, 0, options.BatchSize)
		for rows.Next() {
			var userID int64
			if queryErr = rows.Scan(&userID); queryErr != nil {
				rows.Close()
				return processed, queryErr
			}
			ids = append(ids, userID)
		}
		if queryErr = rows.Err(); queryErr != nil {
			rows.Close()
			return processed, queryErr
		}
		rows.Close()
		if len(ids) == 0 {
			return processed, nil
		}
		for len(ids) > 0 {
			group := ids[:min(32, len(ids))]
			ids = ids[len(group):]
			userID := group[len(group)-1]
			if err = reconcileUsers(ctx, db, group); err != nil {
				return processed, fmt.Errorf("reconcile user %d: %w", userID, err)
			}
			processed += len(group)
			lastUserID = userID
			if options.Progress != nil {
				options.Progress(processed, lastUserID)
			}
		}
	}
}

func reconcileUser(ctx context.Context, db *pgxpool.Pool, userID int64) error {
	return reconcileUsers(ctx, db, []int64{userID})
}
func reconcileUsers(ctx context.Context, db *pgxpool.Pool, ids []int64) error {
	tx, err := db.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if _, err = tx.Exec(ctx, `select pg_advisory_xact_lock(hashtextextended('mcmods-user-statistics:'||uid::text,0)) from (select unnest($1::bigint[]) uid order by uid) ordered`, ids); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, reconcileUserLockSQL, ids); err != nil {
		return err
	}
	batch := &pgx.Batch{}
	for _, statement := range contentFactStatements {
		batch.Queue(statement, ids)
	}
	batch.Queue(retireMissingFacts, ids)
	batch.Queue(activityDailyBackfillSQL, ids)
	batch.Queue(activityTotalReconcileSQL, ids)
	if err = tx.SendBatch(ctx, batch).Close(); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// Match identities independently of owner. A reassignment is repaired by
// upsert, never translated into a deletion by the former owner’s pass.
const retireMissingFacts = `update user_content_creation_facts f set current_exists=false,deleted_at=coalesce(deleted_at,now()),updated_at=now()
 where user_id=any($1::bigint[]) and current_exists and not exists(
 select from mods where f.content_type='mod' and project_code=f.object_key
 union all select from modpacks where f.content_type='modpack' and public_id=f.object_key
 union all select from simple_projects where project_type=f.content_type and public_id=f.object_key
 union all select from minecraft_servers where f.content_type='server' and public_id=f.object_key
 union all select from community_posts where kind=f.content_type and public_id=f.object_key)`
const reconcileUserLockSQL = `select 1 from users where id=any($1::bigint[]) order by id for update`

var contentFactStatements = []string{
	`insert into user_content_creation_facts(content_type,object_key,user_id,review_status,current_exists,created_at)
	 select 'mod',project_code,submitted_by,review_status,true,created_at from mods where submitted_by=any($1::bigint[])
	 on conflict(content_type,object_key) do update set user_id=excluded.user_id,review_status=excluded.review_status,current_exists=true,deleted_at=null,updated_at=now()
 where (user_content_creation_facts.user_id,user_content_creation_facts.review_status,user_content_creation_facts.current_exists,user_content_creation_facts.deleted_at)
 is distinct from (excluded.user_id,excluded.review_status,excluded.current_exists,excluded.deleted_at)`,
	`insert into user_content_creation_facts(content_type,object_key,user_id,review_status,current_exists,created_at)
	 select 'modpack',public_id,submitted_by,review_status,true,created_at from modpacks where submitted_by=any($1::bigint[])
	 on conflict(content_type,object_key) do update set user_id=excluded.user_id,review_status=excluded.review_status,current_exists=true,deleted_at=null,updated_at=now()
 where (user_content_creation_facts.user_id,user_content_creation_facts.review_status,user_content_creation_facts.current_exists,user_content_creation_facts.deleted_at)
 is distinct from (excluded.user_id,excluded.review_status,excluded.current_exists,excluded.deleted_at)`,
	`insert into user_content_creation_facts(content_type,object_key,user_id,review_status,current_exists,created_at)
	 select project_type,public_id,submitted_by,review_status,true,created_at from simple_projects where submitted_by=any($1::bigint[])
	 on conflict(content_type,object_key) do update set user_id=excluded.user_id,review_status=excluded.review_status,current_exists=true,deleted_at=null,updated_at=now()
 where (user_content_creation_facts.user_id,user_content_creation_facts.review_status,user_content_creation_facts.current_exists,user_content_creation_facts.deleted_at)
 is distinct from (excluded.user_id,excluded.review_status,excluded.current_exists,excluded.deleted_at)`,
	`insert into user_content_creation_facts(content_type,object_key,user_id,review_status,current_exists,created_at)
	 select 'server',public_id,submitted_by,review_status,true,created_at from minecraft_servers where submitted_by=any($1::bigint[])
	 on conflict(content_type,object_key) do update set user_id=excluded.user_id,review_status=excluded.review_status,current_exists=true,deleted_at=null,updated_at=now()
 where (user_content_creation_facts.user_id,user_content_creation_facts.review_status,user_content_creation_facts.current_exists,user_content_creation_facts.deleted_at)
 is distinct from (excluded.user_id,excluded.review_status,excluded.current_exists,excluded.deleted_at)`,
	`insert into user_content_creation_facts(content_type,object_key,user_id,review_status,current_exists,created_at,deleted_at)
	 select kind,public_id,author_id,review_status,status='active',created_at,case when status='deleted' then updated_at end
	 from community_posts where author_id=any($1::bigint[])
	 on conflict(content_type,object_key) do update set user_id=excluded.user_id,review_status=excluded.review_status,
	 current_exists=excluded.current_exists,deleted_at=excluded.deleted_at,updated_at=now()
 where (user_content_creation_facts.user_id,user_content_creation_facts.review_status,user_content_creation_facts.current_exists,user_content_creation_facts.deleted_at)
 is distinct from (excluded.user_id,excluded.review_status,excluded.current_exists,excluded.deleted_at)`,
}

const activityDailyBackfillSQL = `with per_action_sources as (
	select event.user_id,(event.occurred_at at time zone 'UTC')::date stat_date,event.action_id,
		count(*) event_count,sum(event.markdown_added_bytes) added_bytes,sum(event.markdown_deleted_bytes) deleted_bytes,
		min(event.occurred_at) first_at,max(event.occurred_at) last_at
	from user_activity_events event where event.user_id=any($1::bigint[])
	group by event.user_id,(event.occurred_at at time zone 'UTC')::date,event.action_id
	union all
	select retained.user_id,retained.stat_date,retained.action_id,retained.event_count,retained.markdown_added_bytes,
		retained.markdown_deleted_bytes,retained.first_activity_at,retained.last_activity_at
	from user_statistics_retained_actions retained where retained.user_id=any($1::bigint[])
), per_action as (
	select source.user_id,source.stat_date,action.code,sum(source.event_count) event_count,sum(source.added_bytes) added_bytes,
		sum(source.deleted_bytes) deleted_bytes,min(source.first_at) first_at,max(source.last_at) last_at
	from per_action_sources source join activity_actions action on action.id=source.action_id
	group by source.user_id,source.stat_date,action.code
), rolled as (
	select user_id,stat_date,sum(event_count) action_count,coalesce(sum(event_count) filter(where code='view'),0) view_count,
		coalesce(sum(event_count) filter(where code='edit'),0) edit_count,
		coalesce(sum(event_count) filter(where code='create'),0) create_count,
		coalesce(sum(event_count) filter(where code='delete'),0) delete_count,
		sum(added_bytes) added_bytes,sum(deleted_bytes) deleted_bytes,jsonb_object_agg(code,event_count) action_counts,
		min(first_at) first_at,max(last_at) last_at
	from per_action group by user_id,stat_date
), stale_removed as (
	delete from user_statistics_daily daily where daily.user_id=any($1::bigint[])
		and not exists(select 1 from rolled where rolled.user_id=daily.user_id and rolled.stat_date=daily.stat_date)
	returning daily.stat_date
)
insert into user_statistics_daily(user_id,stat_date,action_count,view_count,edit_count,create_count,delete_count,
	markdown_added_bytes,markdown_deleted_bytes,action_counts,first_activity_at,last_activity_at)
select user_id,stat_date,action_count,view_count,edit_count,create_count,delete_count,
	added_bytes,deleted_bytes,action_counts,first_at,last_at from rolled
on conflict(user_id,stat_date) do update set
	action_count=excluded.action_count,view_count=excluded.view_count,edit_count=excluded.edit_count,
	create_count=excluded.create_count,delete_count=excluded.delete_count,
	markdown_added_bytes=excluded.markdown_added_bytes,markdown_deleted_bytes=excluded.markdown_deleted_bytes,
	action_counts=excluded.action_counts,first_activity_at=excluded.first_activity_at,
	last_activity_at=excluded.last_activity_at,updated_at=now()
 where (user_statistics_daily.action_count,user_statistics_daily.view_count,user_statistics_daily.edit_count,user_statistics_daily.create_count,user_statistics_daily.delete_count,user_statistics_daily.markdown_added_bytes,user_statistics_daily.markdown_deleted_bytes,user_statistics_daily.action_counts,user_statistics_daily.first_activity_at,user_statistics_daily.last_activity_at)
 is distinct from (excluded.action_count,excluded.view_count,excluded.edit_count,excluded.create_count,excluded.delete_count,excluded.markdown_added_bytes,excluded.markdown_deleted_bytes,excluded.action_counts,excluded.first_activity_at,excluded.last_activity_at)`

const activityTotalReconcileSQL = `insert into user_statistics_totals(user_id,action_count,view_count,edit_count,create_count,delete_count,
	markdown_added_bytes,markdown_deleted_bytes,action_counts,first_activity_at,last_activity_at,last_edit_at,last_comment_at)
with people as (select unnest($1::bigint[]) uid), totals as (
 select people.uid,amounts.* from people cross join lateral (
	select coalesce(sum(action_count),0) action_count,coalesce(sum(view_count),0) view_count,
		coalesce(sum(edit_count),0) edit_count,coalesce(sum(create_count),0) create_count,
		coalesce(sum(delete_count),0) delete_count,coalesce(sum(markdown_added_bytes),0) added_bytes,
		coalesce(sum(markdown_deleted_bytes),0) deleted_bytes,min(first_activity_at) first_at,max(last_activity_at) last_at
	from user_statistics_daily where user_id=people.uid) amounts
), per_action as (
	select daily.user_id uid,entry.key code,sum(entry.value::bigint) event_count
	from user_statistics_daily daily cross join lateral jsonb_each_text(daily.action_counts) entry
	where daily.user_id=any($1::bigint[]) group by daily.user_id,entry.key
), actions as (
	select uid,jsonb_object_agg(code,event_count) action_counts from per_action group by uid
), recent as (
	select uid,greatest(
		(select max(event.occurred_at) from user_activity_events event where event.user_id=people.uid and event.action_id=1),
		(select max(retained.last_activity_at) from user_statistics_retained_actions retained where retained.user_id=people.uid and retained.action_id=1)
	) last_edit_at,greatest(
		(select max(event.occurred_at) from user_activity_events event where event.user_id=people.uid and event.action_id=2 and event.object_type_id=8),
		(select max(retained.last_comment_at) from user_statistics_retained_actions retained where retained.user_id=people.uid)
	) last_comment_at from people
)
select totals.uid,totals.action_count,totals.view_count,totals.edit_count,totals.create_count,totals.delete_count,
	totals.added_bytes,totals.deleted_bytes,coalesce(actions.action_counts,'{}'::jsonb),totals.first_at,totals.last_at,recent.last_edit_at,recent.last_comment_at
from totals join recent using(uid) left join actions using(uid) order by totals.uid
on conflict(user_id) do update set action_count=excluded.action_count,view_count=excluded.view_count,
	edit_count=excluded.edit_count,create_count=excluded.create_count,delete_count=excluded.delete_count,
	markdown_added_bytes=excluded.markdown_added_bytes,markdown_deleted_bytes=excluded.markdown_deleted_bytes,
	action_counts=excluded.action_counts,first_activity_at=excluded.first_activity_at,last_activity_at=excluded.last_activity_at,
	last_edit_at=excluded.last_edit_at,last_comment_at=excluded.last_comment_at,updated_at=now()
 where (user_statistics_totals.action_count,user_statistics_totals.view_count,user_statistics_totals.edit_count,user_statistics_totals.create_count,user_statistics_totals.delete_count,user_statistics_totals.markdown_added_bytes,user_statistics_totals.markdown_deleted_bytes,user_statistics_totals.action_counts,user_statistics_totals.first_activity_at,user_statistics_totals.last_activity_at,user_statistics_totals.last_edit_at,user_statistics_totals.last_comment_at)
 is distinct from (excluded.action_count,excluded.view_count,excluded.edit_count,excluded.create_count,excluded.delete_count,excluded.markdown_added_bytes,excluded.markdown_deleted_bytes,excluded.action_counts,excluded.first_activity_at,excluded.last_activity_at,excluded.last_edit_at,excluded.last_comment_at)`
