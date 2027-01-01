package database

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// SHA-256 of the released generation 172 DDL including schemaMetadataDDL.
const generation172Definition = "9f860add623943cee7ee7376b8acadaa4de49ef38050b723fd6f29311679bafc"

const generation173Definition = "74b34a554c133d608e5da561ec4ee999c3e31482759c94cf1d69609e57b9589d"

const generation174Definition = "118bc25e51ba1af11cc59a9bf395712bde07b660fffc52f086157a6ae93761fd"

func generation175UpgradeStatements() []string { return taskAndSectionDDL() }

func taskAndSectionDDL() []string {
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

func generation174UpgradeStatements() []string { return commentContextAndFanoutDDL() }

func commentContextAndFanoutDDL() []string {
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
	case 184:
		if err := checkUpgradeSource(ctx, tx, generation); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, projectFiles185); err != nil {
			return err
		}
		current, err := catalogFingerprint(ctx, tx, "public")
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `update schema_metadata set generation=$1,definition_fingerprint=$2,catalog_fingerprint=$3 where singleton`, schemaGeneration, compiledDefinition(), current)
		return err
	case 183:
		return upgradeCommunity184(ctx, tx, definition, recorded)
	case 182:
		return upgradeRuntime183(ctx, tx, definition, recorded)
	case 181:
		return upgradeStorage182(ctx, tx, definition, recorded)
	case 172:
		expected = generation172Definition
		statements = append(generation173UpgradeStatements(), generation174UpgradeStatements()...)
	case 173:
		expected = generation173Definition
		statements = generation174UpgradeStatements()
	case 174:
		expected = generation174Definition
	case 180:
		expected = generation180Definition
	case 179:
		expected = generation179Definition
	case 178:
		expected = generation178Definition
	case 177:
		expected = "f9dd6a3f66d67007922576c1ee583af3a2e59183420a370435697665faf40a56"
	case 176:
		expected = generation176Definition
	case 175:
		expected = "0abc51409db422697e4e350450e4293c6dcdaf84c3d04eda1d6791515471c988"
	default:
		// The ordinary baseline check handles current and unsupported versions.
		return nil
	}
	if definition != expected {
		return fmt.Errorf("database schema generation %d definition is incompatible with generation %d", generation, schemaGeneration)
	}
	var staged bool
	if generation < 176 {
		if err := tx.QueryRow(ctx, `select to_regclass('public.operation_backfill') is not null`).Scan(&staged); err != nil {
			return err
		}
	}
	if staged {
		if err := tx.QueryRow(ctx, `select fingerprint from operation_backfill where singleton and phase='ready'`).Scan(&recorded); err != nil {
			return err
		}
	}
	current, err := sourceFingerprint181(ctx, tx, generation, generation >= 177 || staged, staged)
	if err != nil {
		return err
	}
	if current != recorded {
		return fmt.Errorf("generation %d database catalog differs from its installed baseline", generation)
	}
	if err = verifyFKTriggers(ctx, tx); err != nil {
		return err
	}
	// Only the explicit offline operator gets the remaining migration budget.
	// The service's ordinary five-minute statement and lock limits stay intact.
	if deadline, ok := ctx.Deadline(); ok {
		ms := min(int64(2147483647), max(int64(1), time.Until(deadline).Milliseconds()))
		if _, err = tx.Exec(ctx, "select set_config('statement_timeout',$1,true)", fmt.Sprintf("%dms", ms)); err != nil {
			return err
		}
	}
	started := time.Now()
	var beforeLSN string
	var beforeBytes int64
	if err = tx.QueryRow(ctx, "select pg_current_wal_insert_lsn()::text,pg_database_size(current_database())").Scan(&beforeLSN, &beforeBytes); err != nil {
		return err
	}
	if err = preflight181(ctx, tx, generation); err != nil {
		return err
	}
	if err = adoptSearch181(ctx, tx, generation); err != nil {
		return err
	}
	statements = append(statements, legacyEvidenceDDL)
	if generation < 175 {
		statements = append(statements, generation175UpgradeStatements()...)
	}
	if generation < 176 {
		if !staged {
			return fmt.Errorf("outbox preparation incomplete")
		}
		statements = append(statements,
			`drop trigger operation_dual_write on nats_outbox`, `drop trigger operation_dual_write on dead_letter_events`,
			`drop function prepare_operation_identity()`,
			`alter table nats_outbox alter column operation_id set not null,add constraint nats_outbox_subject_operation_id_key unique using index pending_operation_identity`,
			`alter table nats_outbox drop constraint operation_present`,
			`alter table dead_letter_events alter column operation_id set not null`,
			`alter table dead_letter_events drop constraint operation_present`,
			`drop table operation_backfill`)
		for _, statement := range generation176Statements() {
			if strings.HasPrefix(statement, "alter table dead_letter_events") || strings.HasPrefix(statement, "update dead_letter_events") {
				continue
			}
			statements = append(statements, statement)
		}
	}
	if generation < 177 {
		statements = append(statements, `drop index if exists idx_fk_community_post_project_refs_community_post_proj_cefd4ba1,
 idx_fk_community_post_resource_refs_community_post_res_f5cb87dc,idx_fk_simple_project_parent_refs_simple_project_paren_4a05d95c,
 idx_fk_user_drafts_user_drafts_user_id_fkey_283a2c58,
 idx_fk_community_post_translations_community_post_tran_82f8f1f2,
 idx_fk_realtime_connection_leases_realtime_connection__727712af,
 idx_fk_anti_abuse_restrictions_anti_abuse_restrictions_e4dc1b32,
 idx_fk_reports_reports_claimed_by_fkey_f05206f3,
 idx_fk_moderation_actions_moderation_actions_report_id_7d921b56,
 idx_fk_ban_records_ban_records_user_id_fkey_9a27bda7,
 idx_fk_mod_gallery_images_mod_gallery_images_oss_file__50d61237,
 idx_fk_modpack_gallery_images_modpack_gallery_images_o_69df0ca5,
 idx_fk_game_resource_aliases_game_resource_aliases_res_ed146eec`)
		statements = append(statements, prepareCore181)
		for _, q := range coreSchemaStatements() {
			statements = append(statements, virtualExcerpts181(q))
		}
	} else {
		statements = append(statements, replaceStoredExcerpts181()...)
	}
	if generation < 178 {
		// The creator/target index covers the old single-column FK index.
		statements = append(statements, `drop index if exists idx_fk_catalog_import_jobs_catalog_import_jobs_created_ab902537`)
		statements = append(statements, drainMetadata181)
		for _, stmt := range importPipelineStatements() {
			if strings.HasPrefix(stmt, "insert into catalog_package_capabilities select distinct") {
				stmt = preserveCapabilities181
			}
			statements = append(statements, stmt)
		}
	}
	if generation < 179 {
		statements = append(statements, projectWorkflowUpgradeDDL()...)
	}
	if generation < 180 {
		statements = append(statements, prepareCatalog181)
		for _, q := range catalogAndServerDDL() {
			if strings.HasPrefix(q, "create function catalog_") || q == "drop index idx_minecraft_servers_search" {
				continue
			}
			stagedIndex := false
			for _, idx := range searchIndexes181(generation) {
				if strings.HasPrefix(q, "create index "+idx.name+" ") {
					stagedIndex = true
					break
				}
			}
			if stagedIndex {
				continue
			}
			statements = append(statements, q)
		}
	}
	statements = append(statements, currentForeignKeyIndexes())
	for index, statement := range statements {
		step := time.Now()
		if _, err = tx.Exec(ctx, statement); err != nil {
			return fmt.Errorf("upgrade schema generation %d statement %d (%.65s): %w", generation, index+1, statement, err)
		}
		if time.Since(step) > time.Second {
			slog.Info("offline schema operation", "source", generation, "step", index+1, "elapsed", time.Since(step))
		}
	}
	// A pre-anchor database may itself be a logical restore. Resolve source
	// snapshots once while the operator has the migration lock.
	if generation < 177 {
		err = rebaseNotificationReceipts(ctx, tx)
	} else {
		err = ensureNotificationIncarnation(ctx, tx, true)
	}
	if err != nil {
		return err
	}
	if err = finish181(ctx, tx, generation); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, storage182+"\n"+runtime183+"\n"+community184+"\n"+projectFiles185); err != nil {
		return err
	}
	var codes, kinds []string
	for _, p := range seedPermissions {
		codes = append(codes, p.Code)
		kinds = append(kinds, p.AccessType)
	}
	if _, err = tx.Exec(ctx, `update permissions p set access_type=v.kind from unnest($1::text[],$2::text[]) v(code,kind) where p.code=v.code and p.access_type<>v.kind`, codes, kinds); err != nil {
		return err
	}
	current, err = catalogFingerprint(ctx, tx, "public")
	if err != nil {
		return err
	}
	var walBytes, growth int64
	if err = tx.QueryRow(ctx, `select pg_wal_lsn_diff(pg_current_wal_insert_lsn(),$1::pg_lsn)::bigint,pg_database_size(current_database())-$2::bigint`, beforeLSN, beforeBytes).Scan(&walBytes, &growth); err != nil {
		return err
	}
	slog.Info("schema cutover", "from", generation, "elapsed", time.Since(started), "cluster_wal_bytes", walBytes, "database_growth_bytes", growth)
	_, err = tx.Exec(ctx, `update public.schema_metadata set generation=$1,definition_fingerprint=$2,catalog_fingerprint=$3
		where singleton`, schemaGeneration, definitionFingerprint(schemaInstallationStatements()), current)
	return err
}
