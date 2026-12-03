package database

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// SHA-256 of the released generation 172 DDL including schemaMetadataDDL.
const generation172Definition = "9f860add623943cee7ee7376b8acadaa4de49ef38050b723fd6f29311679bafc"

const generation173Definition = "74b34a554c133d608e5da561ec4ee999c3e31482759c94cf1d69609e57b9589d"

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
