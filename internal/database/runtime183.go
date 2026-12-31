package database

import (
	"context"
	_ "embed"
	"errors"
	"github.com/jackc/pgx/v5"
)

const generation182Definition = "7d62197618bda9beca7f6b03e3919c1be46556afee0e3b6c79319f05151c7bed"

//go:embed runtime183.sql
var runtime183 string

func upgradeRuntime183(ctx context.Context, tx pgx.Tx, definition, recorded string) error {
	current, err := catalogFingerprint(ctx, tx, "public")
	if err != nil {
		return err
	}
	if definition != generation182Definition {
		return errors.New("runtime migration requires the released generation 182 definition")
	}
	if current != recorded {
		return errors.New("runtime migration requires the verified generation 182 baseline")
	}
	if _, err = tx.Exec(ctx, runtime183+"\n"+community184+"\n"+projectFiles185); err != nil {
		return err
	}
	current, err = catalogFingerprint(ctx, tx, "public")
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `update schema_metadata set generation=$1,definition_fingerprint=$2,catalog_fingerprint=$3 where singleton`, schemaGeneration, compiledDefinition(), current)
	return err
}
