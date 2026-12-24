// Command db-index-repair restores the canonical tag prefix index. It reads an
// explicit URL from the environment, never dotenv or deployment defaults.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"mcmods-cn-backend/internal/database"
	"mcmods-cn-backend/internal/repairbackup"
)

func main() {
	if err := run(); err != nil {
		log.Printf("tag prefix index repair failed: %v", err)
		os.Exit(1)
	}
}

func run() error {
	apply := flag.Bool("apply", false, "restore the canonical tag prefix index concurrently")
	confirmed := flag.String("confirm-database", "", "exact database name required for apply")
	repairInvalid := flag.Bool("repair-invalid", false, "rebuild only a reviewed invalid index with no active build")
	backup := flag.String("backup", "", "new private metadata file required before an index change")
	flag.Parse()
	if flag.NArg() != 0 || (!*apply && (*confirmed != "" || *repairInvalid || *backup != "")) || (*apply && (*confirmed == "" || *backup == "")) {
		return errors.New("use inspection, or -apply with -confirm-database and new -backup; repair-invalid requires apply")
	}
	connectionURL := os.Getenv("MCMODS_INDEX_REPAIR_DATABASE_URL")
	if connectionURL == "" {
		return errors.New("explicit MCMODS_INDEX_REPAIR_DATABASE_URL is required; defaults are never used")
	}
	cfg, err := pgxpool.ParseConfig(connectionURL)
	if err != nil {
		return errors.New("invalid explicit database target configuration")
	}
	if *apply && cfg.ConnConfig.Database != *confirmed {
		return errors.New("database confirmation does not match the explicit configured target")
	}
	cfg.ConnConfig.RuntimeParams["timezone"] = "UTC"
	cfg.MaxConns, cfg.MinConns = 1, 0
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return errors.New("cannot initialize the explicit database connection")
	}
	defer pool.Close()
	if err := pool.Ping(ctx); err != nil {
		return errors.New("cannot connect to the explicit database target")
	}
	if *apply {
		log.Print("Online index repair permits readiness probes. Schedule I/O capacity and avoid deployments until full catalog verification succeeds.")
		if err := database.ApplyCatalogTagPrefixIndex(ctx, pool, *confirmed, *repairInvalid, func(metadata database.CatalogTagPrefixIndexBackup) error {
			return persistMetadata(*backup, metadata)
		}); err != nil {
			return err
		}
		fmt.Println("canonical tag prefix index verified")
		return nil
	}
	state, err := database.InspectCatalogTagPrefixIndex(ctx, pool)
	if err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(state)
}

func persistMetadata(path string, metadata database.CatalogTagPrefixIndexBackup) error {
	if err := repairbackup.WriteExclusiveJSON(path, metadata); err != nil {
		return fmt.Errorf("prior index metadata: %w", err)
	}
	return nil
}
