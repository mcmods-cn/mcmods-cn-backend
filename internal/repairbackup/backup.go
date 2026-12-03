// Package repairbackup persists the pre-change state required by database repairs.
package repairbackup

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

// WriteExclusiveJSON returns success only after both the new file and its
// directory entry are durable. Existing backups are never overwritten.
func WriteExclusiveJSON(path string, value any) error {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("create exclusive backup: %w", err)
	}
	if err := json.NewEncoder(file).Encode(value); err != nil {
		file.Close()
		return fmt.Errorf("encode backup: %w", err)
	}
	if err := file.Sync(); err != nil {
		file.Close()
		return fmt.Errorf("sync backup: %w", err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("close backup: %w", err)
	}
	directory, err := os.Open(filepath.Dir(path))
	if err != nil {
		return fmt.Errorf("open backup directory: %w", err)
	}
	defer directory.Close()
	if err := directory.Sync(); err != nil {
		return fmt.Errorf("sync backup directory: %w", err)
	}
	return nil
}
