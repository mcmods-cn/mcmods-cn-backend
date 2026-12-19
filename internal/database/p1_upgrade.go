package database

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// SHA-256 of the released generation 172 DDL including schemaMetadataDDL.
const generation172Definition = "9f860add623943cee7ee7376b8acadaa4de49ef38050b723fd6f29311679bafc"

const generation173Definition = "74b34a554c133d608e5da561ec4ee999c3e31482759c94cf1d69609e57b9589d"

const generation174Definition = "118bc25e51ba1af11cc59a9bf395712bde07b660fffc52f086157a6ae93761fd"

func generation175UpgradeStatements() []string {
	return []string{
		`alter table ai_tasks add column if not exists retry_of_task_uid text`,
		`create unique index if not exists idx_ai_tasks_business_retry on ai_tasks(retry_of_task_uid) where retry_of_task_uid is not null`,
		`alter table notification_translations add column if not exists source_fingerprint bytea`,
		`alter table seed_crawler_candidates add column if not exists bound_draft_id text, add column if not exists processing_run_id bigint, add column if not exists processing_owner text, add column if not exists processing_day date,add column if not exists generated_translations jsonb,add column if not exists generated_source_locale text`,
		`do $$ begin if not exists(select 1 from pg_attribute where attrelid='seed_crawler_translation_tasks'::regclass and attname='paid_attempt' and not attisdropped) then
			alter table seed_crawler_translation_tasks add column paid_attempt integer not null default 0;
			update seed_crawler_translation_tasks set paid_attempt=attempts where status in ('failed','running','completed') and attempts>0;
			end if; end $$`,
		`alter table seed_crawler_translation_tasks add column if not exists attempt_reserved_tokens bigint not null default 0 check(attempt_reserved_tokens>=0)`,
		`create table if not exists seed_translation_receipts(
			revision_id bigint not null references content_revisions(id) on delete cascade,locale text not null,
			candidate_id bigint not null,source_locale text not null,source_hash text not null,attempt integer not null,translated jsonb not null,
			primary key(revision_id,locale))`,
		`lock table mod_content_sections in share row exclusive mode`,
		`do $$ declare ordinal_groups bigint; key_groups bigint; begin
			select count(*) into ordinal_groups from (select 1 from mod_content_sections where parent_id is null
				group by version_id,ordinal having count(*)>1) duplicates;
			select count(*) into key_groups from (select 1 from mod_content_sections where parent_id is null and status='active' and system_key<>''
				group by version_id,system_key having count(*)>1) duplicates;
			if ordinal_groups+key_groups>0 then
				raise exception 'duplicate root sections: % ordinal groups, % active system key groups',ordinal_groups,key_groups;
			end if;
		end $$`,
		`create unique index if not exists idx_mod_content_sections_root_ordinal on mod_content_sections(version_id,ordinal) where parent_id is null`,
		`create unique index if not exists idx_mod_content_sections_root_key on mod_content_sections(version_id,system_key) where parent_id is null and status='active' and system_key<>''`,
	}
}

func generation174UpgradeStatements() []string {
	return []string{
		`create index idx_comments_report_context_before on comments(target_type,target_id,coalesce(target_version_id,0),created_at desc,id)
			where status in ('published','deleted')`,
		`create index idx_comments_report_context_after on comments(target_type,target_id,coalesce(target_version_id,0),created_at,id)
			where status in ('published','deleted')`,
		`insert into processed_events(consumer,event_id,event_type)
			select 'notifications.system',source_event_id,'notifications.system' from notifications
			where recipient_id is null and kind='system' and source_event_id is not null on conflict do nothing`,
		// The published email intent survives an administrator deleting the in-app notification.
		`create table broadcast_email_fanouts (
			notification_id bigint primary key, source_event_key text not null, last_user_id bigint not null default 0,
			through_user_id bigint not null, title text not null, body text not null
		)`,
	}
}

func generation173UpgradeStatements() []string {
	statements := ReviewAuthorizationStatements()
	statements = append(statements, communityP1UpgradeStatements()...)
	statements = append(statements, catalogP1RepairStatements()...)
	statements = append(statements, creatorRenameSearchStatements()...)
	return append(statements, foreignKeyIndexStatement())
}

// Called under the same installation lock and transaction as the final check.
func upgradePreviousSchema(ctx context.Context, tx pgx.Tx) error {
	var generation int
	var definition, recorded string
	if err := tx.QueryRow(ctx, `select generation,definition_fingerprint,catalog_fingerprint
		from public.schema_metadata where singleton and (select count(*) from public.schema_metadata)=1
		for update`).Scan(&generation, &definition, &recorded); err != nil {
		return fmt.Errorf("read schema metadata for upgrade: %w", err)
	}
	var expected string
	var statements []string
	switch generation {
	case 172:
		expected = generation172Definition
		statements = append(generation173UpgradeStatements(), generation174UpgradeStatements()...)
	case 173:
		expected = generation173Definition
		statements = generation174UpgradeStatements()
	case 174:
		expected = generation174Definition
	case 175:
		expected = "0abc51409db422697e4e350450e4293c6dcdaf84c3d04eda1d6791515471c988"
	default:
		// The ordinary baseline check handles current and unsupported versions.
		return nil
	}
	if definition != expected {
		return fmt.Errorf("database schema generation %d definition is incompatible with generation %d", generation, schemaGeneration)
	}
	current, err := catalogFingerprint(ctx, tx, "public")
	if err != nil {
		return err
	}
	if current != recorded {
		return fmt.Errorf("generation %d database catalog differs from its installed baseline", generation)
	}
	if generation < 175 {
		statements = append(statements, generation175UpgradeStatements()...)
	}
	// Only verified pre-176 databases lack these columns. New installations
	// get the complete outbox in the original CREATE TABLE.
	statements = append(statements,
		`alter table nats_outbox add column operation_id text, add column delivery_id text not null default '',
 add column consumed_at timestamptz, add column check_after timestamptz`,
		`update nats_outbox set operation_id=event_id`,
		`alter table nats_outbox alter column operation_id set not null, add check(operation_id<>''),add unique(subject,operation_id)`,
	)
	statements = append(statements, generation176Statements()...)
	for index, statement := range statements {
		if _, err = tx.Exec(ctx, statement); err != nil {
			return fmt.Errorf("upgrade schema generation %d statement %d: %w", generation, index+1, err)
		}
	}
	current, err = catalogFingerprint(ctx, tx, "public")
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `update public.schema_metadata set generation=$1,definition_fingerprint=$2,catalog_fingerprint=$3
		where singleton`, schemaGeneration, definitionFingerprint(schemaInstallationStatements()), current)
	return err
}
