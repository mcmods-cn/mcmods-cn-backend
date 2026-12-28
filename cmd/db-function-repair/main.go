// Command db-function-repair inspects, explicitly repairs, or restores the
// four projection trigger functions in the current installation. It never resets schema
// or modifies business rows. Apply and restore require an exact target and a
// new, private backup file before any transaction can commit.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"time"

	"mcmods-cn-backend/internal/config"
	"mcmods-cn-backend/internal/database"
	"mcmods-cn-backend/internal/repairbackup"
)

func main() {
	if err := run(); err != nil {
		log.Printf("database function repair failed: %v", err)
		os.Exit(1)
	}
}

func run() error {
	apply := flag.Bool("apply", false, "apply the four reviewed functions and comment bindings")
	digest := flag.String("restore-sha256", "", "independently trusted SHA-256 of the private restore artifact")
	restorePath := flag.String("restore", "", "restore definitions from a trusted backup produced by this command")
	confirmedDatabase := flag.String("confirm-database", "", "exact database name required for apply or restore")
	backupPath := flag.String("backup", "", "new private backup file required before apply or restore")
	flag.Parse()
	if flag.NArg() != 0 || (*apply && *restorePath != "") {
		return errors.New("use inspection, -apply, or -restore; these modes cannot be combined")
	}
	change := *apply || *restorePath != ""
	if change && (*confirmedDatabase == "" || *backupPath == "") {
		return errors.New("apply or restore requires -confirm-database and a new -backup file")
	}
	if !change && (*confirmedDatabase != "" || *backupPath != "") {
		return errors.New("inspection does not use confirmation or backup flags")
	}
	cfg := config.Load()
	databaseName, err := cfg.DB.EffectiveName()
	if err != nil {
		return errors.New("invalid database target configuration")
	}
	if change && databaseName != *confirmedDatabase {
		return errors.New("confirmation does not match the configured database target")
	}
	var restore *database.ProjectionFunctionBackup
	if *restorePath != "" {
		if len(*digest) != 64 {
			return errors.New("restore requires an independent -restore-sha256")
		}
		backup, err := readBackup(*restorePath, *digest)
		if err != nil {
			return err
		}
		restore = &backup
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	pool, err := database.ConnectMaintenance(ctx, cfg)
	if err != nil {
		return err
	}
	defer pool.Close()
	if !change {
		backup, changed, err := database.InspectProjectionFunctions(ctx, pool)
		if err != nil {
			return err
		}
		fmt.Printf("generation=%d checked_functions=%d functions_requiring_repair=%d checked_comment_triggers=%d comment_bindings_require_repair=%t; no changes applied\n",
			backup.Generation, len(backup.Functions), changed, len(backup.CommentTriggers), len(backup.CommentTriggers) != 3)
		return nil
	}
	if err := database.ChangeProjectionFunctions(ctx, pool, *confirmedDatabase, restore,
		func(backup database.ProjectionFunctionBackup) error { return writeBackup(*backupPath, backup) }); err != nil {
		return err
	}
	if restore != nil {
		fmt.Println("four projection functions and comment bindings restored; legacy definitions may differ from startup baseline, run db-initialize -verify")
	} else {
		fmt.Println("four projection functions and comment bindings repaired; business rows and schema generation unchanged")
	}
	return nil
}

func writeBackup(path string, backup database.ProjectionFunctionBackup) error {
	if err := repairbackup.WriteExclusiveJSON(path, backup); err != nil {
		return fmt.Errorf("function backup: %w", err)
	}
	return nil
}

func readBackup(path string, trusted string) (database.ProjectionFunctionBackup, error) {
	var backup database.ProjectionFunctionBackup
	file, err := repairbackup.OpenPrivate(path)
	if err != nil {
		return backup, errors.New("cannot open the selected function backup")
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > 1<<20 {
		return backup, errors.New("function backup must be a regular file no larger than 1 MiB")
	}
	raw, err := io.ReadAll(io.LimitReader(file, 1<<20+1))
	if err != nil || int64(len(raw)) != info.Size() {
		return backup, errors.New("function backup read failed or size changed")
	}
	if fmt.Sprintf("%x", sha256.Sum256(raw)) != trusted {
		return backup, errors.New("function backup digest mismatch")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&backup); err != nil {
		return backup, errors.New("invalid function backup JSON")
	}
	var extra json.RawMessage
	if err := decoder.Decode(&extra); err != io.EOF {
		return backup, errors.New("function backup must contain exactly one JSON document")
	}
	return backup, nil
}
