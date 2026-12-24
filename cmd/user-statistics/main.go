package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"mcmods-cn-backend/internal/config"
	"mcmods-cn-backend/internal/database"
	"mcmods-cn-backend/internal/userstats"
)

func parseScope(flags *flag.FlagSet, args []string) (userstats.Options, error) {
	var options userstats.Options
	all := flags.Bool("all", false, "explicitly recalibrate all users")
	flags.Int64Var(&options.AfterID, "after", 0, "resume after committed internal user ID with -all")
	flags.Func("user", "single public user ID", func(value string) error {
		if strings.TrimSpace(value) == "" {
			return fmt.Errorf("an explicit user ID cannot be empty")
		}
		options.UserPublicID = value
		return nil
	})
	flags.IntVar(&options.BatchSize, "batch-size", 200, "number of users loaded per batch")
	if err := flags.Parse(args); err != nil {
		return options, err
	}
	if flags.NArg() != 0 {
		return options, fmt.Errorf("unexpected positional argument; select one user with -user <public ID>")
	}
	if *all == (options.UserPublicID != "") || options.AfterID < 0 || (!*all && options.AfterID != 0) {
		return options, fmt.Errorf("choose -user or -all with optional -after")
	}
	// The progress callback and the database loop must use the same batch
	// size, including when the caller requests the default with zero.
	return userstats.NormalizeOptions(options)
}

func main() {
	options, err := parseScope(flag.CommandLine, os.Args[1:])
	if err != nil {
		log.Fatal(err)
	}
	parent, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(parent, 2*time.Hour)
	defer cancel()
	last := options.AfterID
	options.Progress = func(n int, id int64) {
		last = id
		if n%options.BatchSize == 0 {
			log.Printf("committed=%d after=%d", n, id)
		}
	}
	cfg := config.Load()
	db, err := database.ConnectMaintenance(ctx, cfg)
	if err != nil {
		log.Fatal(err)
	}
	defer db.Close()
	processed, err := userstats.Reconcile(ctx, db, options)
	log.Printf("committed=%d after=%d", processed, last)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("reconciled %d user(s)\n", processed)
}
