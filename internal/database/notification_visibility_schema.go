package database

import (
	"context"
	"errors"
	"github.com/jackc/pgx/v5"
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

func ensureNotificationIncarnation(ctx context.Context, tx pgx.Tx, repair bool) error {
	var same bool
	if err := tx.QueryRow(ctx, `select cluster_id=(select system_identifier from pg_control_system()) and relation_oid=tableoid and installed_xid=xmin
 from notification_incarnation where singleton`).Scan(&same); err != nil {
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
