package httpapi

import (
	"context"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Retain operational evidence while unsettled. Completed operations keep
// replay keys beyond the lifetime of their full response or message body.
func historyPolicies() []retentionPolicy {
	return []retentionPolicy{
		retentionTable("event_client_details", "created_at", "ctid", 30, " and not legal_hold", ""),
		retentionTable("anti_abuse_review_history", "reviewed_at", "ctid", 90, " and not legal_hold and note<>''",
			`update anti_abuse_review_history set note='' where ctid in(table due)`),
		retentionTable("anti_abuse_review_history", "reviewed_at", "ctid", 365, " and not legal_hold and actor_id is not null",
			`update anti_abuse_review_history set actor_id=null where ctid in(table due)`),
		retentionTable("yggdrasil_tokens", "expires_at", "id", 7, "", ""),
		retentionTable("yggdrasil_tokens", "revoked_at", "id", 7, " and status='revoked'", ""),
		retentionTable("request_receipts", "completed_at", "ctid", 90, " and result is not null",
			`update request_receipts set result=null where ctid in(table due)`),
		retentionTable("outbox_archive", "archived_at", "event_id", 90, ` and payload_digest is null
 and exists(select from nats_outbox o where o.event_id=t.event_id and o.status='published' and o.consumed_at is not null
 and not exists(select from dead_letter_events d where d.event_id=t.event_id or d.operation_id=o.operation_id)
 and not exists(select from processed_events p where p.consumer='notification.email' and p.event_id=o.operation_id and p.event_type<>'accepted'))`,
			`update outbox_archive set payload_digest=sha256(convert_to(jsonb_build_array(payload,trace_id)::text,'UTF8')),payload='null',trace_id='' where event_id in(table due)`),
		{"personal_notifications", `select n.id from notifications n
 left join notification_receipts receipt on receipt.notification_id=n.id and receipt.user_id=n.recipient_id
 left join notification_read_watermarks watermark on watermark.user_id=n.recipient_id
 where n.recipient_id is not null and n.updated_at<now()-interval '365 days' and not ` + notificationUnreadPredicateSQL + `
 order by n.updated_at,n.id limit 1000 for update of n skip locked`,
			`, removed as (delete from notifications where id in(table due) returning source_event_id,recipient_id,project_update_event_id)
 insert into notification_replay_keys select * from removed where source_event_id is not null or project_update_event_id is not null on conflict do nothing`,
			`select min(updated_at) from notifications where recipient_id is not null and updated_at<now()-interval '365 days'`},
		{"broadcast_mail_operations", `select o.operation_id from broadcast_mail_status b join broadcast_mail_operations o using(notification_id)
 join processed_events p on p.consumer='notification.email' and p.event_id=o.operation_id and p.event_type='accepted'
 where b.producer_finished_at<now()-interval '90 days' and p.processed_at<now()-interval '90 days'
 order by b.producer_finished_at,b.notification_id,o.operation_id limit 1000 for update of b,o skip locked`,
			`, removed as (delete from broadcast_mail_operations where operation_id in(table due) returning notification_id)
 update broadcast_mail_status b set accepted_archived=accepted_archived+r.n
 from (select notification_id,count(*) n from removed group by 1) r where r.notification_id=b.notification_id`,
			`select min(producer_finished_at) from broadcast_mail_status b where producer_finished_at<now()-interval '90 days'
 and exists(select from broadcast_mail_operations o where o.notification_id=b.notification_id)`},
		// The ordinary DELETE triggers subtract the live contribution. Restore
		// exactly the same delta in this transaction and retain reconstruction data.
		{"content_view_daily", `select ctid from content_view_daily where view_date<current_date-365
 order by view_date,object_route_id,counter_shard limit 1000 for update skip locked`,
			`, removed as (delete from content_view_daily where ctid in(table due) returning object_route_id,counter_shard,views),
 totals as materialized (select object_route_id,counter_shard,sum(views)::bigint n from removed group by 1,2),
 saved as (insert into archived_views(object_route_id,counter_shard,views) select * from totals order by 1,2
 on conflict(object_route_id,counter_shard) do update set views=archived_views.views+excluded.views)
 select adjust_content_popularity_view_total(object_route_id,counter_shard,n) from totals order by object_route_id,counter_shard`,
			`select min(view_date)::timestamptz from content_view_daily where view_date<current_date-365`},
		{"content_unique_views", `select ctid from content_unique_views where last_seen_at<now()-interval '365 days'
 order by last_seen_at,object_route_id,viewer_hash limit 1000 for update skip locked`,
			`, removed as (delete from content_unique_views where ctid in(table due) returning object_route_id,counted),
 totals as materialized (select object_route_id,count(*) n from removed where counted group by 1),
 saved as (insert into archived_views(object_route_id,counter_shard,unique_views) select object_route_id,0,n from totals order by 1
 on conflict(object_route_id,counter_shard) do update set unique_views=archived_views.unique_views+excluded.unique_views)
 select adjust_content_popularity_lifetime_facts(object_route_id,n,0,0,0,0,0,0,0) from totals order by object_route_id`,
			`select min(last_seen_at) from content_unique_views where last_seen_at<now()-interval '365 days'`},
	}
}

func settlePendingWallets(ctx context.Context, c *pgxpool.Conn) error {
	_, err := c.Exec(ctx, `select settle_deleted_bounty_refunds(user_id,currency_id) from (
 select w.user_id,w.currency_id from user_currency_balances w
 where balance<100000000000000 and (exists(select from community_bounty_refund_claims r
 where (r.user_id,r.currency_id)=(w.user_id,w.currency_id)) or exists(select from currency_reward_claims r
 where (r.user_id,r.currency_id)=(w.user_id,w.currency_id) and r.remaining>0))
 order by user_id,currency_id limit 16 for update skip locked) ready`)
	return err
}
