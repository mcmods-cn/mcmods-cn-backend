package database

// Existing producers (including recipient fanout) already have unique,
// deterministic event keys. Use those for operations unless explicitly set.
func generation176Statements() []string { return deliveryAndJobDDL() }

func deliveryAndJobDDL() []string {
	return []string{
		// Permission history remains immutable until the configured retention
		// deadline. A blanket DELETE guard used to abort every subsequent batch.
		`create function guard_permission_history() returns trigger language plpgsql as $$
		declare policy jsonb; days integer;
		begin
			if TG_OP='DELETE' then
				execute format('select value from %I.system_settings where key=$1',TG_TABLE_SCHEMA)
					into policy using 'logs.retention';
				days := coalesce((policy#>>'{categoryDays,permission_change}')::integer,1095);
				if days<=0 then days:=coalesce((policy->>'defaultDays')::integer,180); end if;
				if days<=0 then days:=180; end if;
				if coalesce((policy->>'enabled')::boolean,true)
					and old.created_at < now()-make_interval(days=>least(days,3650)) then
					return old;
				end if;
			end if;
			raise exception 'permission_audit_logs is append-only during retention';
		end $$`,
		`drop trigger trg_permission_audit_logs_immutable on permission_audit_logs`,
		`create trigger trg_permission_audit_logs_immutable before update or delete on permission_audit_logs
			for each row execute function guard_permission_history()`,
		`alter table mod_metadata_import_jobs add column run_token bigint not null default 0 check(run_token>=0)`,
		`create index metadata_import_stale on mod_metadata_import_jobs(updated_at,public_id) where status in ('queued','running')`,
		`alter table comments add column request_digest bytea`,
		`create table ai_request_keys(actor_id bigint not null,request_key text not null check(length(request_key) between 1 and 128),
 request_digest bytea not null,task_uid text not null,created_at timestamptz not null default now(),primary key(actor_id,request_key))`,
		`create function bind_outbox_operation() returns trigger language plpgsql as $$
 begin
 if TG_OP='INSERT' then new.operation_id:=coalesce(new.operation_id,new.event_id);
 elsif new.operation_id<>old.operation_id or new.event_id<>old.event_id then raise exception 'immutable outbox identity'; end if;
 return new;
 end $$`,
		`create trigger outbox_operation before insert or update of event_id,operation_id on nats_outbox for each row execute function bind_outbox_operation()`,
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
