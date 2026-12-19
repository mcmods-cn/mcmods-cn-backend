package database

// Existing producers (including recipient fanout) already have unique,
// deterministic event keys. Use those for operations unless explicitly set.
func generation176UpgradeStatements() []string {
	return []string{
		`alter table comments add column request_digest bytea`,
		`create table ai_request_keys(actor_id bigint not null,request_key text not null check(length(request_key) between 1 and 128),
 request_digest bytea not null,task_uid text not null,created_at timestamptz not null default now(),primary key(actor_id,request_key))`,
		`alter table nats_outbox add column operation_id text, add column delivery_id text not null default '',
 add column consumed_at timestamptz, add column check_after timestamptz`,
		`update nats_outbox set operation_id=event_id`,
		`create function bind_outbox_operation() returns trigger language plpgsql as $$
 begin
 if TG_OP='INSERT' then new.operation_id:=coalesce(new.operation_id,new.event_id);
 elsif new.operation_id<>old.operation_id or new.event_id<>old.event_id then raise exception 'immutable outbox identity'; end if;
 return new;
 end $$`,
		`create trigger outbox_operation before insert or update of event_id,operation_id on nats_outbox for each row execute function bind_outbox_operation()`,
		`alter table nats_outbox alter column operation_id set not null, add check(operation_id<>''),add unique(subject,operation_id)`,
		`create index outbox_unsettled on nats_outbox(check_after,id) where consumed_at is null and status='published'`,
		`alter table dead_letter_events add column operation_id text,add column delivery_id text not null default ''`,
		`update dead_letter_events set operation_id=event_id`,
		`create trigger dead_letter_operation before insert or update of event_id,operation_id on dead_letter_events for each row execute function bind_outbox_operation()`,
		`alter table dead_letter_events alter column operation_id set not null,add check(operation_id<>'')`,
		`create table nats_instances(instance_id text primary key, role text not null, desired_revision text not null,
 applied_revision text not null, state text not null, failure_code text not null, generation bigint not null, connected boolean not null,
 last_success_at timestamptz, heartbeat_at timestamptz not null default now())`,
		`create index catalog_import_stale on catalog_import_jobs(coalesce(heartbeat_at,updated_at),id) where status in ('validating','importing')`,
		`create index pending_email_reconciliation on processed_events(processed_at,event_id)
 where consumer='notification.email' and event_type in ('smtp.attempt','reconcile_required')`,
	}
}

func SchemaGeneration() int { return schemaGeneration }
