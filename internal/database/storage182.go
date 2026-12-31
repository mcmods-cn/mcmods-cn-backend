package database

import (
	"context"
	_ "embed"
	"errors"
	"github.com/jackc/pgx/v5"
)

const generation181Definition = "57aaae6337663c1996796944cbe57c6a0bf1069e5713062a97ae440b909f29b6"

//go:embed storage182.sql
var storage182 string

func upgradeStorage182(ctx context.Context, tx pgx.Tx, definition, recorded string) error {
	current, err := catalogFingerprint(ctx, tx, "public")
	if err != nil {
		return err
	}
	if definition != generation181Definition || current != recorded {
		return errors.New("storage migration requires the verified generation 181 baseline")
	}
	if _, err = tx.Exec(ctx, storage182+"\n"+runtime183+"\n"+community184+"\n"+projectFiles185); err != nil {
		return err
	}
	current, err = catalogFingerprint(ctx, tx, "public")
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `update schema_metadata set generation=$1,definition_fingerprint=$2,catalog_fingerprint=$3 where singleton`, schemaGeneration, compiledDefinition(), current)
	return err
}
