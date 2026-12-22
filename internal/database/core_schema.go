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
	return append(statements, notificationIncarnationStatements()...)
}
