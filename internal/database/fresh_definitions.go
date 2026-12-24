package database

import "strings"

// Omit retired relations, legacy data checks and superseded index definitions
// before any statements reach PostgreSQL. Releases 172-176 keep their exact
// fragments for reproduction and upgrade tests.
func freshDefinitions(source []string) []string {
	retired := []string{"create table catalog_import_capabilities (", "insert into catalog_package_capabilities select distinct", "drop table catalog_import_capabilities",
		"create index idx_favorite_modpack_export_items_task_result ", "drop index idx_favorite_modpack_export_items_task_result",
		"create table if not exists user_registration_attempts ", "create index if not exists idx_user_registration_attempts_ip",
		"create index idx_favorite_items_entity ", "create index if not exists idx_catalog_import_jobs_running_heartbeat",
		"create index idx_content_revisions_aggregate ", "create index if not exists idx_user_statistics_daily_range",
		"drop index idx_favorite_items_entity,", "drop table user_registration_attempts",
		"alter table users drop constraint users_username_key",
		"drop index outbox_unsettled", "update dead_letter_events set operation_id=", "alter table dead_letter_events ",
		"insert into processed_events(consumer,event_id,event_type)", "lock table mod_content_sections ", "do $$ declare ordinal_groups",
	}
	out := make([]string, 0, len(source))
statementLoop:
	for _, stmt := range source {
		if stmt == `create index outbox_unsettled on nats_outbox(check_after,id) where consumed_at is null and status='published'` {
			continue
		}
		for _, prefix := range retired {
			if strings.HasPrefix(stmt, prefix) {
				continue statementLoop
			}
		}
		switch {
		case strings.HasPrefix(stmt, "alter table moderation_actions drop constraint "):
			continue
		case strings.HasPrefix(stmt, "create table moderation_actions "):
			stmt = strings.Replace(stmt, "unique(action_type,target_type,target_public_id,idempotency_key)", "unique(report_id,action_type,idempotency_key)", 1)
		case strings.HasPrefix(stmt, "create table if not exists users ("):
			stmt = strings.NewReplacer("username text not null unique", "username text not null", "email text not null unique", "email text not null").Replace(stmt)
		case strings.HasPrefix(stmt, "create table if not exists dead_letter_events ("):
			stmt = strings.Replace(stmt, "unique(event_id,failure_stage)", `operation_id text not null check(operation_id<>''),delivery_id text not null default '',unique(event_id,failure_stage)`, 1)
		}
		out = append(out, stmt)
	}
	return out
}
