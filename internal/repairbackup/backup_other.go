//go:build !windows

package repairbackup

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

func createBackup(path string) (*os.File, error) {
	return createPrivate(path)
}
func createPrivate(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
}

func publishBackup(_, path string) error {
	directory, err := os.Open(filepath.Dir(path))
	if err != nil {
		return fmt.Errorf("open backup directory: %w", err)
	}
	if err := directory.Sync(); err != nil {
		return errors.Join(fmt.Errorf("sync backup directory: %w", err), directory.Close())
	}
	return directory.Close()
}

func checkPermissions(_ *os.File, info os.FileInfo) error {
	if info.Mode().Perm() != 0o600 {
		return errors.New("backup must have mode 0600")
	}
	return nil
}
