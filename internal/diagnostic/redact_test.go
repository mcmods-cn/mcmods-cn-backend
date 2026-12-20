package diagnostic

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestStoredDiagnosticsDoNotExposeSerializedErrors(t *testing.T) {
	raw := JSON(map[string]any{"id": int64(9007199254740993), "password": "leak", "details": []any{map[string]string{"reason": "Bearer leak", "nested": "access_token=leak"}, "postgres://hidden:leak@host/x", "ok"}})
	if !json.Valid(raw) || strings.Contains(string(raw), "leak") || !strings.Contains(string(raw), "9007199254740993") || !strings.Contains(string(raw), "ok") {
		t.Fatal(string(raw))
	}
	if string(JSON(json.RawMessage("{broken"))) != "{}" {
		t.Fatal("malformed raw input")
	}
}
