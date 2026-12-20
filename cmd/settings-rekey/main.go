// Command settings-rekey verifies or re-encrypts live settings after a key rollout.
package main

import (
	"context"
	"flag"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	"mcmods-cn-backend/internal/config"
	"mcmods-cn-backend/internal/database"
)

func main() {
	apply := flag.Bool("apply", false, "replace settings encrypted by the previous key after old writers have drained")
	timeout := flag.Duration("timeout", time.Minute, "positive time budget for the entire operation")
	flag.Parse()
	if flag.NArg() != 0 || *timeout <= 0 {
		log.Fatal("settings-rekey requires a positive timeout and accepts no positional arguments")
	}
	cfg := config.Load()
	if err := cfg.ValidateSettingsRotation(*apply); err != nil {
		log.Fatal(err)
	}
	parent, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	ctx, cancel := context.WithTimeout(parent, *timeout)
	usage, err := run(ctx, cfg, *apply)
	cancel()
	stop()
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("encrypted=%d previous_before=%d applied=%t", usage.Encrypted, usage.Previous, *apply)
}

func run(ctx context.Context, cfg config.Config, apply bool) (database.SettingsKeyUsage, error) {
	db, err := database.ConnectMaintenance(ctx, cfg)
	if err != nil {
		return database.SettingsKeyUsage{}, err
	}
	defer db.Close()
	return database.RotateSettings(ctx, db, cfg, apply)
}
