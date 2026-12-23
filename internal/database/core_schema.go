package database

const generation176Definition = "c1aca3da6821b77c18d5b171487c0bf3db1b6f3339d9e9cf6d237fcc8450f6a4"

func coreSchemaStatements() []string {
	statements := append(activityProjectionStatements(),
		`create table metrics_lease(singleton boolean primary key check(singleton),owner text not null,expires_at timestamptz not null)`,
		`create trigger bot_policy_version after insert or update or delete or truncate on anti_abuse_bot_rules
 for each statement execute function bump_settings_runtime_version()`,
		`create index fingerprint_ip_action on anti_abuse_content_fingerprints(ip_hash,action,created_at desc,id desc) where ip_hash<>''`,
		`create index fingerprint_retention on anti_abuse_content_fingerprints(created_at,id)`,
		`create index challenge_retention on anti_abuse_challenges(expires_at,id)`,
	)
	statements = append(statements, coreConstraintsStatements()...)
	statements = append(statements, catalogProjectionsStatements()...)
	statements = append(statements, importProjectionsStatements()...)
	statements = append(statements, searchProjectionsStatements()...)
	statements = append(statements, mediaSchemaStatements()...)
	statements = append(statements, storageLifecycleStatements()...)
	statements = append(statements, identitySchemaStatements()...)
	statements = append(statements, mediaPublicationStatements()...)
	statements = append(statements,
		`create index idx_comments_status_review_page on comments(status,created_at,public_id)`,
		`create index idx_favorite_modpack_export_previews_expiry on favorite_modpack_export_previews(expires_at,id)`,
		`drop index idx_favorite_modpack_export_items_task_result`,
		`create index idx_favorite_modpack_export_items_task_order on favorite_modpack_export_items(task_id,id)`,
		`alter table stickers add column sanitizer_version integer not null default 1 check(sanitizer_version>0)`,
		`alter table comment_log_attachment_jobs drop constraint comment_log_attachment_jobs_status_check,
            add check(status in ('queued','processing','completed','failed','paused'))`,
	)
	statements = append(statements, adminOperationsStatements()...)
	statements = append(statements, communitySettlementStatements()...)
	statements = append(statements, notificationDeliveryStatements()...)
	statements = append(statements, notificationIncarnationStatements()...)
	statements = append(statements, automationAccountingStatements()...)
	return append(statements, projectEditingStatements()...)
}
