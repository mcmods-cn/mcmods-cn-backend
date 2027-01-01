package database

import (
	"context"
	"errors"
	"fmt"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// notificationVisibilitySchemaStatements installs transaction-based visibility.
// xid8 records the top-level transaction, including writes inside savepoints.
// Snapshot visibility, rather than sequence allocation or statement time,
// determines which notification revision a read-all request actually observed.
func notificationVisibilitySchemaStatements() []string {
	return []string{
		`create table if not exists realtime_connection_leases (
		lease_id text primary key,user_id bigint not null references users(id) on delete cascade,
		session_hash text not null,expires_at timestamptz not null)`,
		`create index if not exists idx_realtime_connection_leases_expiry on realtime_connection_leases(expires_at)`,
		`create or replace function stamp_notification_revision() returns trigger language plpgsql as $$
		begin new.revision_xid := pg_current_xact_id(); return new; end $$`,
		`create or replace trigger trg_notifications_revision before insert or update on notifications
		for each row execute function stamp_notification_revision()`,
	}
}

// A logical restore copies ordinary columns but creates a new physical tuple.
// A restored xid must never be compared with a snapshot of the new cluster.
func notificationIncarnationStatements() []string {
	return []string{
		`create table notification_incarnation(singleton boolean primary key default true check(singleton),
 cluster_id bigint not null, relation_oid oid not null, installed_xid xid not null)`,
		`insert into notification_incarnation(cluster_id,relation_oid,installed_xid)
 select system_identifier,'notification_incarnation'::regclass,pg_current_xact_id()::xid from pg_control_system()`,
	}
}

const sameNotificationIncarnationSQL = `select cluster_id=(select system_identifier from pg_control_system()) and relation_oid=tableoid and installed_xid=xmin
 from notification_incarnation where singleton`

// The session migration lock is held across pages. A committed page exchanges
// source watermarks for equivalent explicit reads in one statement. Remaining
// watermarks are the durable checkpoint, including after a process restart.
func prepareReceiptPages(ctx context.Context, c *pgxpool.Conn, gen int) error {
	batch := 0
	err := pgx.BeginFunc(ctx, c, func(tx pgx.Tx) error {
		if gen >= 177 {
			var same bool
			if err := tx.QueryRow(ctx, sameNotificationIncarnationSQL).Scan(&same); err != nil {
				return err
			}
			if same {
				return nil
			}
		}
		if err := checkUpgradeSource(ctx, tx, gen); err != nil {
			return err
		}
		if err := verifyFKTriggers(ctx, tx); err != nil {
			return err
		}
		var broadcasts int64
		if err := tx.QueryRow(ctx, "select count(*) from notifications where recipient_id is null").Scan(&broadcasts); err != nil {
			return err
		}
		batch = int(max(1, min(256, 8192/(broadcasts+1))))
		return nil
	})
	if err != nil || batch == 0 {
		return err
	}
	for {
		var n int
		err = c.QueryRow(ctx, `with page as (
 select user_id from notification_read_watermarks order by user_id limit $1 for update
 ), consumed as (delete from notification_read_watermarks w using page where w.user_id=page.user_id returning w.*),
 materialized_reads as (
 insert into notification_receipts(user_id,notification_id,read_at,read_revision_xid)
 select w.user_id,n.id,w.read_at,n.revision_xid from consumed w
 cross join lateral (
 select id,updated_at,revision_xid from notifications where recipient_id=w.user_id and id<=w.max_notification_id
 union all select id,updated_at,revision_xid from notifications where recipient_id is null and id<=w.max_notification_id) n
 where n.updated_at<=w.read_at and (w.visibility_snapshot is null or pg_visible_in_snapshot(n.revision_xid,w.visibility_snapshot))
 on conflict(notification_id,user_id) do update set read_revision_xid=excluded.read_revision_xid,read_at=excluded.read_at
 where notification_receipts.read_at is not null and notification_receipts.read_revision_xid is distinct from excluded.read_revision_xid)
 select count(*) from consumed`, batch).Scan(&n)
		if err != nil || n < batch {
			return err
		}
	}
}

func ensureNotificationIncarnation(ctx context.Context, tx pgx.Tx, repair bool) error {
	var same bool
	if err := tx.QueryRow(ctx, sameNotificationIncarnationSQL).Scan(&same); err != nil {
		return err
	}
	if same {
		return nil
	}
	if !repair {
		return errors.New("notification restore requires offline db-initialize before serving traffic")
	}
	return rebaseNotificationReceipts(ctx, tx)
}
func rebaseNotificationReceipts(ctx context.Context, tx pgx.Tx) error {
	// Materialize only revisions visible to each source watermark. Explicit
	// unread overrides survive. All replacements and the new anchor commit together.
	for _, sql := range []string{
		`lock table notifications,notification_receipts,notification_read_watermarks in access exclusive mode`,
		`delete from notification_receipts r using notifications n where n.id=r.notification_id
 and r.read_at is not null and r.read_revision_xid<>n.revision_xid`,
		`insert into notification_receipts(user_id,notification_id,read_at)
 select w.user_id,n.id,w.read_at from notification_read_watermarks w join notifications n
 on (n.recipient_id is null or n.recipient_id=w.user_id) and n.id<=w.max_notification_id and n.updated_at<=w.read_at
 where w.visibility_snapshot is null or pg_visible_in_snapshot(n.revision_xid,w.visibility_snapshot)
 on conflict do nothing`,
		`delete from notification_read_watermarks`,
		`update notifications set revision_xid=pg_current_xact_id()`,
		`update notification_receipts set read_revision_xid=case when read_at is not null then pg_current_xact_id() end`,
		`update notification_incarnation set cluster_id=(select system_identifier from pg_control_system()),relation_oid=tableoid,installed_xid=pg_current_xact_id()::xid`,
	} {
		if _, err := tx.Exec(ctx, sql); err != nil {
			return err
		}
	}
	return nil
}

func checkUpgradeSource(ctx context.Context, tx pgx.Tx, gen int) error {
	if gen < 177 {
		return checkLegacyCatalog(ctx, tx, gen, gen < 176)
	}
	var definition, recorded string
	if err := tx.QueryRow(ctx, "select definition_fingerprint,catalog_fingerprint from schema_metadata where singleton").Scan(&definition, &recorded); err != nil {
		return err
	}
	expected := map[int]string{
		177: "f9dd6a3f66d67007922576c1ee583af3a2e59183420a370435697665faf40a56",
		178: generation178Definition, 179: generation179Definition, 180: generation180Definition,
		181: generation181Definition, 182: generation182Definition, 183: generation183Definition, 184: generation184Definition,
		schemaGeneration: compiledDefinition(),
	}
	if definition != expected[gen] {
		return fmt.Errorf("generation %d definition is incompatible", gen)
	}
	fp, err := sourceFingerprint181(ctx, tx, gen, true, false)
	if err != nil {
		return err
	}
	if fp != recorded {
		return errors.New("database catalog differs from its installed baseline")
	}
	return nil
}
