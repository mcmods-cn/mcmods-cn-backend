package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEscapedPipesAndAccumulatedErrors(t *testing.T) {
	path := filepath.Join(t.TempDir(), "table.md")
	text := "|BUG-111|" + strings.Repeat("x|", 10) + "go test \\| tee \\| cat|x|x|x|\n|BUG-112|oops|\n|BUG-113|oops|\n"
	if err := os.WriteFile(path, []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
	entries, _, problems := scanLedger(path)
	if len(problems) != 2 || !strings.Contains(entries["BUG-111"].ValidationCommand, "tee") {
		t.Fatal(entries, problems)
	}
}
