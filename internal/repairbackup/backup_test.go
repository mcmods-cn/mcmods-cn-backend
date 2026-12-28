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

func TestF03FailedEncodeDoesNotPublish(t *testing.T) {
	dir := t.TempDir()
	if e := WriteExclusiveJSON(filepath.Join(dir, "backup"), make(chan int)); e == nil {
		t.Fatal("unsupported value")
	}
	if entries, e := os.ReadDir(dir); e != nil || len(entries) != 0 {
		t.Fatal("partial backup left behind")
	}
}
func TestWriteExclusiveJSONCreatesPrivateBackup(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "private.json")
	if err := WriteExclusiveJSON(path, map[string]int{"attempt": 1}); err != nil {
		t.Fatal(err)
	}
	if err := CheckPrivate(path); err != nil {
		t.Fatal(err)
	}
	if err := WriteExclusiveJSON(path, map[string]int{"attempt": 2}); !errors.Is(err, os.ErrExist) {
		t.Fatalf("collision returned %v", err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "{\"attempt\":1}\n" {
		t.Fatalf("backup changed: %q, %v", data, err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 {
		t.Fatalf("unexpected backup artifacts: %v, %v", entries, err)
	}
}
