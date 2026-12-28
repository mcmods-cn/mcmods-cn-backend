package httpapi

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"mcmods-cn-backend/internal/database"
	"mcmods-cn-backend/internal/lifecycle"
)

// One bounded pass per worker election. Release the connection between
// passes, including during backoff. Never run this work on the request path.
func (s *Server) StartRetention(ctx context.Context) {
	lifecycle.Go(ctx, func() {
		timer := time.NewTimer(0)
		defer timer.Stop()
		for {
			select {
			case <-lifecycle.Stopping(ctx):
				return
			case <-timer.C:
				delay := 5 * time.Minute
				lifecycle.Run(ctx, func() {
					if err := s.retentionPass(ctx); err != nil {
						slog.Warn("retention pass failed", "error", err)
						delay = 30 * time.Second
					}
				})
				timer.Reset(delay)
			}
		}
	})
}

type retentionPolicy struct{ category, due, mutate, oldest string }

// Identifiers and predicates are schema constants, never operator input.
func retentionTable(table, stamp, key string, days int, guard, mutation string) retentionPolicy {
	where := fmt.Sprintf("%s<statement_timestamp()-make_interval(days=>%d)", stamp, days) + guard
	due := "select " + key + " from " + table + " t where " + where + " order by " + stamp + "," + key + " limit 1000 for update skip locked"
	if mutation == "" {
		mutation = "delete from " + table + " where " + key + " in(table due)"
	}
	return retentionPolicy{table, due, mutation, "select min(" + stamp + ") from " + table + " t where " + where}
}
func archivePopularity(kind, stamp string, days int) retentionPolicy {
	table := "content_popularity_" + kind
	where := stamp + fmt.Sprintf("<(now() at time zone 'UTC')::date-%d", days)
	return retentionPolicy{table,
		"select * from " + table + " where " + where + " order by " + stamp + ",object_route_id limit 1000 for update skip locked",
		fmt.Sprintf(`insert into popularity_archive(kind,observed,object_route_id,record)
 select '%s',%s,object_route_id,to_jsonb(d) from due d
 on conflict(kind,observed,object_route_id) do update set record=excluded.record`, kind, stamp),
		"select min(" + stamp + ")::timestamp at time zone 'UTC' from " + table + " where " + where}
}

func (s *Server) retentionPolicies() []retentionPolicy {
	cfg := s.cfg.AntiAbuse
	policies := []retentionPolicy{
		retentionTable("anti_abuse_challenges", "expires_at", "id", 1, "", ""),
		retentionTable("email_verification_codes", "expires_at", "id", 7, " and (consumed_at is null or consumed_at<now()-interval '7 days')", ""),
		retentionTable("auth_sessions", "expires_at", "id", 30, " and (revoked_at is null or revoked_at<now()-interval '30 days')", ""),
		retentionTable("oss_multipart_sessions", "updated_at", "id", 30, ` and status in ('completed','aborted') and original_name<>'' and lease_expires_at is null
 and expires_at<now()-interval '30 days' and dead_at is null
 and (abort_activity_intent='{}' or abort_activity_intent @> '{"actorDeleted":true}'
 or (abort_activity_intent @> '{"queued":true}' and not exists(select from activity_event_outbox a where a.user_id=t.owner_id)))
 and not exists(select from oss_upload_capabilities c where (c.bucket,c.endpoint,c.object_key)=(t.bucket,t.endpoint,t.object_key) and c.max_expires_at>=now()-interval '30 days')
 and not exists(select from oss_object_deletion_outbox d where (d.bucket,d.endpoint,d.object_key)=(t.bucket,t.endpoint,t.object_key) and deleted_at is null)`,
			`update oss_multipart_sessions set original_name='',content_type='',size_bytes=0,sha256=repeat('0',64),source='',category='',last_error='',abort_activity_intent='{}' where id in(table due)`),
		retentionTable("nats_outbox", "consumed_at", "id", 30, ` and status='published' and consumed_at is not null and payload<>'null'::jsonb
 and check_after is null and locked_at is null
 and not exists(select from dead_letter_events d where d.event_id=t.event_id or d.operation_id=t.operation_id)
 and (not `+database.NotificationEmailIntentSQL+` or exists(select from processed_events p
  where p.consumer='notification.email' and p.event_id=t.operation_id and p.event_type='accepted'))
 and not exists(select from processed_events p where p.consumer='notification.email' and p.event_id=t.operation_id and p.event_type<>'accepted')
 and not exists(select from nats_outbox r where r.operation_id=t.operation_id and r.consumed_at is null)`,
			`insert into outbox_archive(event_id,payload,trace_id) select event_id,payload,trace_id from nats_outbox where id in(table due)`),
		archivePopularity("events_daily", "event_date", 120),
		archivePopularity("daily_snapshots", "metric_date", 365),
	}
	policies = append(policies, historyPolicies()...)
	if cfg.EventRetentionDays >= 7 {
		policies = append(policies, retentionTable("anti_abuse_events", "created_at", "id", cfg.EventRetentionDays, "", ""))
	}
	if cfg.FingerprintRetentionDays >= 1 {
		policies = append(policies, retentionTable("anti_abuse_content_fingerprints", "created_at", "id", cfg.FingerprintRetentionDays, "", ""))
	}
	return policies
}

func (p retentionPolicy) statement() string {
	sql := "with due as (" + p.due + ") "
	switch p.category {
	case "nats_outbox":
		return sql + ", archived as (" + p.mutate + ` returning event_id) update nats_outbox set trace_id='',payload='null',last_error='' where event_id in(table archived)`
	case "content_popularity_daily_snapshots", "content_popularity_events_daily":
		stamp := "event_date"
		if p.category == "content_popularity_daily_snapshots" {
			stamp = "metric_date"
		}
		return sql + ", archived as (" + p.mutate + " returning observed,object_route_id) delete from " + p.category + " where (" + stamp + ",object_route_id) in(table archived)"
	}
	return sql + p.mutate
}

func (s *Server) retentionPass(parent context.Context) error {
	ctx, cancel := context.WithTimeout(parent, 25*time.Second)
	defer cancel()
	return database.WithAdvisoryLock(ctx, s.db, "mcmods-retention", false, func(c *pgxpool.Conn) error {
		policies := s.retentionPolicies()
		var result error
		totals := map[string]int64{}
		for round := 0; round < 12 && len(policies) > 0; round++ {
			next := make([]retentionPolicy, 0, len(policies))
			for _, p := range policies {
				if !lifecycle.CanClaim(ctx) {
					return errors.Join(result, ctx.Err())
				}
				tag, err := c.Exec(ctx, p.statement())
				if err != nil {
					result = errors.Join(result, fmt.Errorf("%s: %w", p.category, err))
					continue
				}
				totals[p.category] += tag.RowsAffected()
				_, err = c.Exec(ctx, `insert into retention_runs(category,oldest_expired,removed) values($1,(`+p.oldest+`),$2)
 on conflict(category) do update set last_run=now(),oldest_expired=excluded.oldest_expired,removed=excluded.removed`, p.category, totals[p.category])
				result = errors.Join(result, err)
				if tag.RowsAffected() == 1000 {
					next = append(next, p)
				}
			}
			if round == 0 {
				result = errors.Join(result, pruneQuotaReservations(ctx, c), s.retireCatalogMedia(ctx, c), settlePendingWallets(ctx, c))
			}
			policies = next
		}
		return result
	})
}

func pruneQuotaReservations(ctx context.Context, c *pgxpool.Conn) error {
	rows, err := c.Query(ctx, `select distinct user_id from (select user_id from oss_user_upload_quota_reservations where expires_at<=now() order by expires_at,user_id limit 1000) expired order by user_id`)
	if err != nil {
		return err
	}
	users, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return err
	}
	for _, id := range users {
		if !lifecycle.CanClaim(ctx) {
			return ctx.Err()
		}
		if err = pgx.BeginFunc(ctx, c, func(tx pgx.Tx) error {
			if _, err := lockOSSUserQuotaTx(ctx, tx, id); err != nil {
				return err
			}
			return cleanupExpiredOSSUserQuotaReservationsTx(ctx, tx, id)
		}); err != nil {
			return err
		}
	}
	return nil
}
