package httpapi

import (
	"archive/zip"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestTempBudgetReservesBeforeWriteAndReleasesOnce(t *testing.T) {
	root := t.TempDir()
	t.Setenv("TMPDIR", "relative")
	if _, _, err := reserveTemp(1); err == nil {
		t.Fatal("accepted relative scratch directory")
	}
	t.Setenv("TMPDIR", root)
	t.Setenv("TMP_MAX_BYTES", "17")
	t.Setenv("TMP_MIN_FREE_BYTES", "1")
	dir, release, err := reserveTemp(16)
	if err != nil || dir != root {
		t.Fatalf("reserve: %q %v", dir, err)
	}
	defer release()
	if _, _, err = reserveTemp(2); !errors.Is(err, errTempBudget) {
		t.Fatalf("in-flight reservation: %v", err)
	}
	release()
	release()
	if _, _, err = reserveTemp(18); !errors.Is(err, errTempBudget) {
		t.Fatalf("double release: %v", err)
	}
	t.Setenv("TMP_MIN_FREE_BYTES", "9223372036854775807")
	if _, _, err = reserveTemp(1); !errors.Is(err, errTempBudget) {
		t.Fatalf("free disk margin: %v", err)
	}
}

func TestArchiveBudgetAcrossFilesAndMalformedEntries(t *testing.T) {
	t.Setenv("TMP_MAX_EXPANDED_BYTES", "6")
	var b logExpansionBudget
	raw := makeTestLogZip(t, map[string]string{"ok.log": "abcd"})
	if _, _, err := b.sanitizeLogZip(raw); err != nil {
		t.Fatal(err)
	}
	if _, _, err := b.sanitizeLogZip(raw); err == nil {
		t.Fatal("accepted second archive above request limit")
	}
	if _, _, err := b.sanitizeLogFile("ok.txt", "text/plain", []byte("ab")); err != nil {
		t.Fatal(err)
	}
	b = logExpansionBudget{entries: maxLogArchiveFiles - 1}
	if _, _, err := b.sanitizeLogZip(makeTestLogZip(t, map[string]string{"a.log": "a", "b.log": "b"})); err == nil {
		t.Fatal("ignored batch entry cap")
	}
	if err := validateReportEvidenceZIP(makeTestLogZip(t, map[string]string{"a.log": "abcd", "b.log": "abcd"})); err == nil {
		t.Fatal("ignored report expansion cap")
	}
	if _, err := readExportZIPFile(nil, 1); err == nil {
		t.Fatal("nil entry dereferenced")
	}
	link := &zip.File{FileHeader: zip.FileHeader{Name: "symlink"}}
	link.SetMode(os.ModeSymlink | 0777)
	for _, file := range []*zip.File{nil, link, {FileHeader: zip.FileHeader{Name: "a", Flags: 1}}, {FileHeader: zip.FileHeader{Name: "a/../file"}}, {FileHeader: zip.FileHeader{Name: "bad", UncompressedSize64: ^uint64(0)}}} {
		if _, err := validateExportZIP([]*zip.File{file}); err == nil {
			t.Fatalf("accepted malformed export member: %v", file)
		}
	}
	t.Setenv("TMP_MAX_EXPANDED_BYTES", "100")
	for _, name := range []string{"/manifest.json", "../unexpected", "Manifest.json", "a/../b"} {
		filename := filepath.Join(t.TempDir(), "test.zip")
		if err := os.WriteFile(filename, makeTestLogZip(t, map[string]string{"manifest.json": "{}", name: "{}"}), 0600); err != nil {
			t.Fatal(err)
		}
		if readJSONFromArchive(filename, []string{"manifest.json"}, &struct{}{}) == nil {
			t.Fatalf("accepted unsafe or duplicate entry %q", name)
		}
	}
	for _, name := range []string{"..", "/", "C:bad", "."} {
		if got := safeTemporaryArchiveName(name, ".zip"); got != "modpack.zip" {
			t.Fatalf("unsafe scratch name %q", got)
		}
	}
}
