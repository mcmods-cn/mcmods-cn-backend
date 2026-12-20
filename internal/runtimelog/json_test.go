package runtimelog

import (
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"
)

func TestJSONRedactionAndRing(t *testing.T) {
	for _, format := range []string{"text", "json"} {
		store := NewStore(3)
		logger := NewLogger(store, format)
		logger.Warn("task failed", "error", errors.New("dial postgres://p:leak@db/x"), "cookie", "leak", slog.Group("data", "Authorization", "Bearer leak"), "raw", "https://a?code=leak", "trace_id", "abcd")
		logger.Error("token=leak", "payload", map[string]string{"hidden": "leak"})
		entries := store.Entries()
		if len(entries) != 2 || entries[0].Level != "warn" || entries[1].Level != "error" {
			t.Fatal(entries)
		}
		for _, e := range entries {
			if strings.Contains(e.Line, "leak") || format == "json" && !json.Valid([]byte(e.Line)) {
				t.Fatal(e)
			}
		}
	}
}
