package repairbackup

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestWriteExclusiveJSONPreservesExistingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "before.json")
	const original = "{\"original\":true}\n"
	if err := os.WriteFile(path, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := WriteExclusiveJSON(path, map[string]int{"attempt": 2}); !errors.Is(err, os.ErrExist) {
		t.Fatalf("overwrite error = %v", err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != original {
		t.Fatalf("original backup changed: %q, %v", data, err)
	}
}
