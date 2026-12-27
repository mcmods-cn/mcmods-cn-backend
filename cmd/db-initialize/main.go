// Command db-initialize installs, upgrades or checks the supported database baseline.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	"mcmods-cn-backend/internal/config"
	"mcmods-cn-backend/internal/database"
	"mcmods-cn-backend/internal/progression"
)

func main() {
	if len(os.Args) == 2 && os.Args[1] == "-schema-info" {
		fmt.Printf(`{"generation":%d,"definition":"%s"}`+"\n", database.SchemaGeneration(), database.SchemaDefinition())
		return
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, os.Args[1:])
	stop()
	if errors.Is(err, flag.ErrHelp) {
		return
	}
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("database baseline generation %d is ready", database.SchemaGeneration())
}

// The operator command chooses its own action. DB_SCHEMA_MODE controls only
// normal application startup, so a verify-only deployment can still install.
func run(parent context.Context, args []string) error {
	flags := flag.NewFlagSet("db-initialize", flag.ContinueOnError)
	bootstrapAdmin := flags.Bool("bootstrap-admin", false, "create the initial administrator on a verified installation only. Run db-initialize separately to install or upgrade")
	source := flags.Int("source-generation", -1, "require this installed generation before changing schema (zero for new database)")
	verify := flags.Bool("verify", false, "check the installed schema in a read-only transaction without installing or upgrading")
	timeout := flags.Duration("timeout", 30*time.Minute, "maximum time for connection, schema checks and data migration")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("db-initialize does not accept positional arguments")
	}
	if *verify && *bootstrapAdmin {
		return errors.New("-verify cannot be combined with -bootstrap-admin")
	}
	if *timeout <= 0 {
		return errors.New("timeout must be positive")
	}
	cfg := config.Load()
	if _, err := cfg.DB.EffectiveName(); err != nil {
		return fmt.Errorf("invalid database configuration: %w", err)
	}
	ctx, cancel := context.WithTimeout(parent, *timeout)
	defer cancel()
	db, err := database.ConnectMaintenance(ctx, cfg)
	if err != nil {
		return fmt.Errorf("connect database: %w", err)
	}
	defer db.Close()
	var installed bool
	if err = db.QueryRow(ctx, "select to_regclass('public.schema_metadata') is not null").Scan(&installed); err != nil {
		return database.RedactedError("inspect baseline", err)
	}
	var generation int
	if installed {
		if err = db.QueryRow(ctx, "select generation from public.schema_metadata where singleton").Scan(&generation); err != nil {
			return database.RedactedError("read baseline", err)
		}
	}
	if *source >= 0 && generation != *source {
		return errors.New("unapproved database source generation")
	}
	log.Printf("database generation %d, target %d", generation, database.SchemaGeneration())
	switch {
	case *verify:
		err = database.VerifySchema(ctx, db)
		if err == nil {
			err = progression.VerifyPolicies(ctx, db)
		}
	case *bootstrapAdmin:
		err = database.BootstrapInstalledAdmin(ctx, db)
	default:
		err = database.InitializeOrUpgrade(ctx, db)
	}
	return err
}
