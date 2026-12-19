// Package repairbackup persists the pre-change state required by database repairs.
package repairbackup

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
)

// WriteExclusiveJSON returns success only after both the new file and its
// directory entry are durable. Existing backups are never overwritten.
func WriteExclusiveJSON(path string, value any) (err error) {
	file, err := createBackup(path)
	if err != nil {
		return fmt.Errorf("create exclusive backup: %w", err)
	}
	if file.Name() != path {
		defer func() {
			if err != nil {
				err = errors.Join(err, os.Remove(file.Name()))
			}
		}()
	}
	if err := json.NewEncoder(file).Encode(value); err != nil {
		return errors.Join(fmt.Errorf("encode backup: %w", err), file.Close())
	}
	if err := file.Sync(); err != nil {
		return errors.Join(fmt.Errorf("sync backup: %w", err), file.Close())
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("close backup: %w", err)
	}
	return publishBackup(file.Name(), path)
}

// CheckPrivate requires an owner-only regular backup, without following links.
func CheckPrivate(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("backup is not a regular file")
	}
	return checkPermissions(path, info)
}
