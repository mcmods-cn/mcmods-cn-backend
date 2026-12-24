package database

func notificationDeliveryStatements() []string {
	return []string{
		`alter table notification_read_watermarks add column broadcast_count bigint check(broadcast_count>=0)`,
		`alter table realtime_connection_leases add column slot integer not null unique check(slot between 0 and 2047)`,
		`create index realtime_by_user on realtime_connection_leases(user_id)`,
		`create index realtime_by_session on realtime_connection_leases(session_hash)`,
		`drop index idx_realtime_connection_leases_expiry`,
		`alter table realtime_connection_leases set (fillfactor=70)`,
		// Each live lease owns exactly one of 2048 slots. Lock only the two
		// quota domains (always in this order). VOLATILE statements get fresh
		// READ COMMITTED snapshots after waiting for another replica.
		`create function acquire_realtime_lease(lease text,uid bigint,sess text,ttl_ms bigint,capacity int,user_cap int,session_cap int)
        returns boolean language plpgsql volatile as $$
        declare candidate int; start_slot int; since timestamptz;
        begin
            perform pg_advisory_xact_lock(hashtextextended('realtime.user.'||uid,0));
            perform pg_advisory_xact_lock(hashtextextended('realtime.session.'||sess,0));
            since:=clock_timestamp();
            if (select count(*) from realtime_connection_leases where user_id=uid and expires_at>since)>=user_cap or
               (select count(*) from realtime_connection_leases where session_hash=sess and expires_at>since)>=session_cap then
                return false;
            end if;
            start_slot:=(hashtextextended(lease,0)&2147483647)%capacity;
            for i in 0..capacity-1 loop
                candidate:=(start_slot+i)%capacity;
                if exists(select from realtime_connection_leases where slot=candidate and expires_at>since) then continue; end if;
                insert into realtime_connection_leases(slot,lease_id,user_id,session_hash,expires_at)
                values(candidate,lease,uid,sess,clock_timestamp()+ttl_ms*interval '1 millisecond')
                on conflict(slot) do update set lease_id=excluded.lease_id,user_id=excluded.user_id,
                  session_hash=excluded.session_hash,expires_at=excluded.expires_at
                where realtime_connection_leases.expires_at<=clock_timestamp();
                if found then return true; end if;
            end loop;
            return false;
        end $$`,
		`create index smtp_review_page on processed_events(processed_at,event_id)
 where consumer='notification.email' and event_type in ('reconcile_required','smtp.attempt')`,
		`create table broadcast_mail_status(notification_id bigint primary key, cancelled_at timestamptz, enqueued bigint not null default 0)`,
		`create table broadcast_mail_operations(operation_id text primary key,notification_id bigint not null references broadcast_mail_status(notification_id) on delete cascade)`,
		`create index broadcast_operations_notice on broadcast_mail_operations(notification_id,operation_id)`,
		`alter table user_follows add column generation uuid not null default gen_random_uuid()`,
		`create index notification_actor_preview on notification_actors(notification_id,created_at desc,actor_id desc)`,
		`alter table notifications add column actor_count bigint not null default 0,add column last_email_at timestamptz`,
	}
}
