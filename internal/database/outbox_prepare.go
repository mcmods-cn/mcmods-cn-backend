package database

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// The session mutex spans the short compatibility transaction, restartable
// batches, concurrent index build and final transactional schema switch.
// Only an explicit operator installation can enter this path.
func operatorInstall(ctx context.Context, pool *pgxpool.Pool, action schemaAction) (result error) {
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, DiscardSession(conn)) }()
	started := time.Now()
	if _, err = conn.Exec(ctx, `select set_config('search_path','public, pg_temp',false),set_config('IntervalStyle','postgres',false),
 set_config('quote_all_identifiers','off',false),pg_advisory_lock(hashtext('mcmods-cn-schema-migrations'))`); err != nil {
		return err
	}
	slog.Info("operator schema lock acquired", "elapsed", time.Since(started))
	if deadline, ok := ctx.Deadline(); ok {
		// Index preparation runs outside the final transaction on this
		// dedicated session, which is discarded before returning to the pool.
		ms := min(int64(2147483647), max(int64(1), time.Until(deadline).Milliseconds()))
		if _, err = conn.Exec(ctx, "select set_config('statement_timeout',$1,false)", fmt.Sprintf("%dms", ms)); err != nil {
			return err
		}
	}
	var installed bool
	if err = conn.QueryRow(ctx, `select to_regclass('public.schema_metadata') is not null`).Scan(&installed); err != nil {
		return err
	}
	if installed {
		var gen int
		if err = conn.QueryRow(ctx, `select generation from schema_metadata where singleton`).Scan(&gen); err != nil {
			return err
		}
		if gen >= 172 && gen < 179 {
			if err = pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
				if gen < 176 {
					var staged bool
					if err := tx.QueryRow(ctx, "select to_regclass('public.operation_backfill') is not null").Scan(&staged); err != nil {
						return err
					}
					if err := checkLegacyCatalog(ctx, tx, gen, staged); err != nil {
						return err
					}
				}
				return preflight181(ctx, tx, gen)
			}); err != nil {
				return err
			}
		}
		if gen >= 172 && gen <= 176 {
			if gen < 176 {
				if err = prepareOperationColumns(ctx, conn, gen); err != nil {
					return err
				}
			}
			if err = classifyLegacyDeliveries(ctx, conn, gen); err != nil {
				return err
			}
		}
		if gen >= 172 && gen < 181 {
			if err = prepareSearch181(ctx, conn, gen); err != nil {
				return err
			}
		}
		if gen >= 172 && gen <= schemaGeneration && (action == installOrUpgrade || gen < 181) {
			if err = prepareReceiptPages(ctx, conn, gen); err != nil {
				return err
			}
		}
	}
	return initialize(ctx, conn, action)
}

func checkLegacyCatalog(ctx context.Context, tx pgx.Tx, gen int, staged bool) error {
	var recorded, definition string
	if err := tx.QueryRow(ctx, `select catalog_fingerprint,definition_fingerprint from schema_metadata where singleton and generation=$1`, gen).Scan(&recorded, &definition); err != nil {
		return err
	}
	expected := map[int]string{172: generation172Definition, 173: generation173Definition, 174: generation174Definition,
		175: "0abc51409db422697e4e350450e4293c6dcdaf84c3d04eda1d6791515471c988", 176: generation176Definition}
	if expected[gen] != definition {
		return fmt.Errorf("database schema generation %d definition is incompatible", gen)
	}
	if staged {
		if err := tx.QueryRow(ctx, `select fingerprint from operation_backfill where singleton`).Scan(&recorded); err != nil {
			return err
		}
	}
	current, err := sourceFingerprint181(ctx, tx, gen, staged, staged)
	if err != nil {
		return err
	}
	if current != recorded {
		return fmt.Errorf("generation %d database catalog differs from its installed baseline", gen)
	}
	return nil
}

func prepareOperationColumns(ctx context.Context, c *pgxpool.Conn, gen int) error {
	tx, err := c.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var staged bool
	if err = tx.QueryRow(ctx, `select to_regclass('public.operation_backfill') is not null`).Scan(&staged); err != nil {
		return err
	}
	if err = checkLegacyCatalog(ctx, tx, gen, staged); err != nil {
		return err
	}
	if !staged {
		// Reject known unsafe roots before making even a compatibility change.
		if gen < 175 {
			if _, err = tx.Exec(ctx, generation175UpgradeStatements()[8]); err != nil {
				return err
			}
		}
		var estimated int64
		if err = tx.QueryRow(ctx, `select sum(greatest(0,reltuples))::bigint from pg_class where oid in ('nats_outbox'::regclass,'dead_letter_events'::regclass)`).Scan(&estimated); err != nil {
			return err
		}
		slog.Info("preparing outbox upgrade", "estimated_rows", estimated, "batch_size", 1000)
		if _, err = tx.Exec(ctx, `create table operation_backfill(singleton boolean primary key default true check(singleton),
 fingerprint text not null,phase text not null,through_id bigint not null default 0);
 alter table nats_outbox add column operation_id text,add column delivery_id text not null default '',
 add column consumed_at timestamptz,add column check_after timestamptz;
 alter table dead_letter_events add column operation_id text,add column delivery_id text not null default '';
 create function prepare_operation_identity() returns trigger language plpgsql as $$
 begin new.operation_id:=new.event_id;return new;end $$;
 create trigger operation_dual_write before insert or update on nats_outbox for each row execute function prepare_operation_identity();
 create trigger operation_dual_write before insert or update on dead_letter_events for each row execute function prepare_operation_identity();
 alter table nats_outbox add constraint operation_present check(operation_id is not null) not valid,
 add constraint nats_outbox_operation_id_check check(operation_id<>'') not valid;
 alter table dead_letter_events add constraint operation_present check(operation_id is not null) not valid,
 add constraint dead_letter_events_operation_id_check check(operation_id<>'') not valid`); err != nil {
			return err
		}
		fp, e := sourceFingerprint181(ctx, tx, gen, true, true)
		if e != nil {
			return e
		}
		if _, err = tx.Exec(ctx, `insert into operation_backfill(fingerprint,phase) values($1,'nats_outbox')`, fp); err != nil {
			return err
		}
	}
	if err = tx.Commit(ctx); err != nil {
		return err
	}
	for _, step := range []struct{ table, next string }{{"nats_outbox", "dead_letter_events"}, {"dead_letter_events", "index"}} {
		table := pgx.Identifier{step.table}.Sanitize()
		for {
			var n int
			err = c.QueryRow(ctx, `with pending as (select id from `+table+` where id>(select through_id from operation_backfill where phase=$1) and operation_id is null order by id limit 1000 for update),
 moved as (update `+table+` set operation_id=event_id where id in(select id from pending) returning id),
 progress as (update operation_backfill set through_id=coalesce((select max(id) from moved),0),
 phase=case when exists(select from moved) then phase else $2 end where phase=$1)
 select count(*) from moved`, step.table, step.next).Scan(&n)
			if err != nil {
				return err
			}
			if n == 0 {
				break
			}
		}
		if err = validateOperationColumn(ctx, c, gen, step.table); err != nil {
			return err
		}
	}
	var definition *string
	var valid bool
	err = c.QueryRow(ctx, `select pg_get_indexdef(indexrelid),indisvalid and indisready from pg_index where indexrelid=to_regclass('public.pending_operation_identity')`).Scan(&definition, &valid)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if definition != nil {
		if *definition != "CREATE UNIQUE INDEX pending_operation_identity ON public.nats_outbox USING btree (subject, operation_id)" {
			return errors.New("unexpected staged index definition")
		}
		if !valid {
			if _, err = c.Exec(ctx, `drop index concurrently public.pending_operation_identity`); err != nil {
				return err
			}
		}
	}
	if !valid {
		if _, err = c.Exec(ctx, `create unique index concurrently pending_operation_identity on public.nats_outbox(subject,operation_id)`); err != nil {
			return err
		}
	}
	_, err = c.Exec(ctx, `update operation_backfill set phase='ready'`)
	return err
}

func validateOperationColumn(ctx context.Context, c *pgxpool.Conn, gen int, table string) error {
	return pgx.BeginFunc(ctx, c, func(tx pgx.Tx) error {
		if err := checkLegacyCatalog(ctx, tx, gen, true); err != nil {
			return err
		}
		// Validate both checks while readers and writers are still allowed.
		// The final ACCESS EXCLUSIVE phase only promotes the proven NOT NULL.
		if _, err := tx.Exec(ctx, "alter table "+pgx.Identifier{table}.Sanitize()+
			" validate constraint operation_present, validate constraint "+pgx.Identifier{table + "_operation_id_check"}.Sanitize()); err != nil {
			return err
		}
		fp, err := sourceFingerprint181(ctx, tx, gen, true, true)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `update operation_backfill set fingerprint=$1`, fp)
		return err
	})
}

// NotificationEmailIntentSQL identifies provider delivery, including direct
// messages and older producer-specific event names. The outbox alias is t.
const NotificationEmailIntentSQL = `(t.subject='notifications' and
 (t.event_type in ('notification.email.requested','notification.email','notification.direct_message_email.requested')
 or coalesce(t.payload->>'action','')='email'))`

// Never republish retired envelopes. The ordinary reconciler sends unknown
// deliveries to operator review. SMTP uncertainty remains explicitly fenced.
func classifyLegacyDeliveries(ctx context.Context, c *pgxpool.Conn, gen int) error {
	tx, err := c.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err = checkLegacyCatalog(ctx, tx, gen, gen < 176); err != nil {
		return err
	}
	if err = tx.Commit(ctx); err != nil {
		return err
	}
	var after int64
	for {
		var last *int64
		err = c.QueryRow(ctx, `with candidates as (
 select t.id,t.operation_id,t.subject,`+NotificationEmailIntentSQL+` as email
 from nats_outbox t where t.id>$1 and t.status='published' and t.delivery_id='' and t.consumed_at is null and t.check_after is null
 and not exists(select from dead_letter_events d where d.event_id=t.event_id)
 order by t.id limit 1000 for update of t
 ),batch as (
 select c.*,case when email then
   (select processed_at from processed_events where consumer='notification.email' and event_id=c.operation_id and event_type='accepted')
 when subject='notifications' then coalesce(
   (select max(processed_at) from processed_events where event_id=c.operation_id and
    consumer in ('notifications.system','notifications.comment_direct','notifications.comment_watch','notifications.follow')),
   (select created_at from notifications where source_event_id=c.operation_id))
 end receipt from candidates c
 ),uncertain as (
 insert into processed_events(consumer,event_id,event_type)
 select 'notification.email',operation_id,'reconcile_required' from batch
 where receipt is null and email
 on conflict do nothing
 ),moved as (update nats_outbox o set consumed_at=b.receipt,check_after=case when b.receipt is null then statement_timestamp() end
 from batch b where b.id=o.id returning o.id)
 select max(id) from moved`, after).Scan(&last)
		if err != nil || last == nil {
			return err
		}
		after = *last
	}
}
