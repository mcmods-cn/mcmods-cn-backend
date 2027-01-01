package database

import (
	"context"
	_ "embed"
	"errors"
	"github.com/jackc/pgx/v5"
)

const generation183Definition = "05d61187ce1a7ed7386bb4364d18d4a3b8f3487821cb371f7e3af0435a39dc91"

//go:embed community184.sql
var community184 string

func upgradeCommunity184(ctx context.Context, tx pgx.Tx, definition, recorded string) error {
	current, err := catalogFingerprint(ctx, tx, "public")
	if err != nil {
		return err
	}
	if definition != generation183Definition {
		return errors.New("community migration requires the released generation 183 definition")
	}
	if current != recorded {
		return errors.New("community migration requires the verified generation 183 baseline")
	}
	if _, err = tx.Exec(ctx, community184+"\n"+projectFiles185); err != nil {
		return err
	}
	current, err = catalogFingerprint(ctx, tx, "public")
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `update schema_metadata set generation=$1,definition_fingerprint=$2,catalog_fingerprint=$3 where singleton`, schemaGeneration, compiledDefinition(), current)
	return err
}
