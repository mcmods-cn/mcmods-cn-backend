package database

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// SHA-256 of the released generation 172 DDL including schemaMetadataDDL.
const generation172Definition = "9f860add623943cee7ee7376b8acadaa4de49ef38050b723fd6f29311679bafc"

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
	if generation != 172 {
		// The ordinary baseline check handles current and unsupported versions.
		return nil
	}
	if definition != generation172Definition {
		return fmt.Errorf("database schema generation 172 definition is incompatible with generation %d", schemaGeneration)
	}
	current, err := catalogFingerprint(ctx, tx, "public")
	if err != nil {
		return err
	}
	if current != recorded {
		return fmt.Errorf("generation 172 database catalog differs from its installed baseline")
	}
	for index, statement := range generation173UpgradeStatements() {
		if _, err = tx.Exec(ctx, statement); err != nil {
			return fmt.Errorf("upgrade schema generation 172 statement %d: %w", index+1, err)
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
