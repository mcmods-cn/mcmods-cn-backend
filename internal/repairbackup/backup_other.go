//go:build !windows

package repairbackup

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

func createBackup(path string) (*os.File, error) {
	return os.CreateTemp(filepath.Dir(path), ".repair-*.tmp")
}
func createPrivate(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
}

func publishBackup(staged, path string) error {
	if err := os.Link(staged, path); err != nil {
		return fmt.Errorf("publish backup without replacement: %w", err)
	}
	if err := os.Remove(staged); err != nil {
		return fmt.Errorf("published backup, staging cleanup failed: %w", err)
	}
	directory, err := os.Open(filepath.Dir(path))
	if err != nil {
		return fmt.Errorf("backup published, durability unknown opening directory: %w", err)
	}
	if err := directory.Sync(); err != nil {
		return errors.Join(fmt.Errorf("backup published, durability unknown syncing directory: %w", err), directory.Close())
	}
	return directory.Close()
}

func checkPermissions(_ *os.File, info os.FileInfo) error {
	if info.Mode().Perm() != 0o600 {
		return errors.New("backup must have mode 0600")
	}
	return nil
}
