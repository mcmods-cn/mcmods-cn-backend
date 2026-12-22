package httpapi

import (
	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
	"strings"
	"unicode"
	"unicode/utf8"
)

// ZIP names must be safe on both Unix and Windows: sharing a sanitized archive
// does not control which operating system will eventually extract it.
func portableArchiveEntryName(raw string, maximumDepth int) (string, bool) {
	name := strings.ReplaceAll(norm.NFC.String(raw), "\\", "/")
	if !utf8.ValidString(raw) || name == "" || strings.HasPrefix(name, "/") || strings.ContainsAny(name, ":\x00") {
		return "", false
	}
	parts := strings.Split(strings.TrimSuffix(name, "/"), "/")
	if len(parts)-1 > maximumDepth {
		return "", false
	}
	for _, part := range parts {
		if !portableSegment(part) || !portableSegment(norm.NFKC.String(part)) {
			return "", false
		}
	}
	return strings.Join(parts, "/"), true
}

func portableSegment(part string) bool {
	if part == "" || strings.HasSuffix(part, ".") || strings.HasSuffix(part, " ") || strings.ContainsAny(part, "<>:\"/\\|?*") || strings.IndexFunc(part, unicode.IsControl) >= 0 {
		return false
	}
	name, _, _ := strings.Cut(strings.ToUpper(part), ".")
	name = strings.TrimRight(name, " ")
	switch name {
	case "CON", "PRN", "AUX", "NUL", "CONIN$", "CONOUT$", "CLOCK$":
		return false
	}
	return !(len(name) == 4 && (name[:3] == "COM" || name[:3] == "LPT") && name[3] >= '0' && name[3] <= '9')
}
func portableArchiveKey(name string) string {
	return norm.NFKC.String(cases.Fold().String(norm.NFKC.String(name)))
}
