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
				if remove := os.Remove(file.Name()); remove != nil && !os.IsNotExist(remove) {
					err = errors.Join(err, remove)
				}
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
	f, err := OpenPrivate(path)
	if err != nil {
		return err
	}
	return f.Close()
}

// OpenPrivate validates the same handle that will supply the bytes.
func OpenPrivate(path string) (*os.File, error) {
	prior, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !prior.Mode().IsRegular() {
		return nil, errors.New("private file must be regular")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err == nil && (!info.Mode().IsRegular() || !os.SameFile(prior, info)) {
		err = errors.New("private file identity changed")
	}
	if err == nil {
		err = checkPermissions(f, info)
	}
	if err != nil {
		return nil, errors.Join(err, f.Close())
	}
	return f, nil
}

// CreatePrivate reserves the final path exclusively before a maintenance
// operation can mutate data. The caller must sync and close the report.
func CreatePrivate(path string) (*os.File, error) { return createPrivate(path) }
