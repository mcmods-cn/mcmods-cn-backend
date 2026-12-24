package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLineCountHandlesPhysicalLinesAndReadErrors(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "source")
	for _, tc := range []struct {
		data []byte
		want int
	}{
		{nil, 0}, {[]byte("\n\r\n"), 2}, {[]byte("a\nb"), 2},
		{append(bytes.Repeat([]byte("x"), 9<<20), '\n'), 1},
	} {
		if err := os.WriteFile(path, tc.data, 0o600); err != nil {
			t.Fatal(err)
		}
		if n, err := lineCount(path); err != nil || n != tc.want {
			t.Fatalf("lineCount(%d bytes) = %d, %v; want %d", len(tc.data), n, err, tc.want)
		}
	}
	for _, unreadable := range []string{dir, filepath.Join(dir, "missing")} {
		if _, err := lineCount(unreadable); err == nil || !strings.Contains(err.Error(), unreadable) {
			t.Errorf("expected a read error naming %s, got %v", unreadable, err)
		}
	}
}

func TestBlobAndWorktreeLineEndingsAreIndependent(t *testing.T) {
	lf, _ := scan(strings.NewReader(strings.Repeat("x", 65535) + "\ny\n"))
	win, _ := scan(strings.NewReader(strings.Repeat("x", 65535) + "\r\ny\r\n"))
	if lf.lf != win.lf || lf.crlf != win.sha || lf.sha == win.sha || lf.lines != win.lines {
		t.Fatal(lf, win)
	}
	role, ids, _ := legacyFields([]string{"p", "h", "API inventory"})
	if role != "API inventory" || ids != "" {
		t.Fatal(role, ids)
	}
	role, ids, _ = legacyFields([]string{"p", "h", "LEGACY-001, PERF-001"})
	if role != "" || ids != "LEGACY-001, PERF-001" {
		t.Fatal(role, ids)
	}
}
