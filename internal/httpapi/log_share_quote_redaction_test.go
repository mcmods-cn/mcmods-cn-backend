package httpapi

import (
	"strings"
	"testing"
)

func TestLogRedactionIncludesQuotedSecretFields(t *testing.T) {
	for _, test := range []struct{ name, input, secret string }{
		{"JSON password", `{"password":"synthetic quoted password"}`, "synthetic quoted password"},
		{"JSON token", `{"access_token":"synthetic-token"}`, "synthetic-token"},
		{"JSON escaped token", `{"api_key":"synthetic\"quoted token"}`, `synthetic\"quoted token`},
		{"single quoted key and value", `'client_secret' = 'synthetic secret with spaces'`, "synthetic secret with spaces"},
		{"bare key quoted value", `password="synthetic quoted password"`, "quoted password"},
		{"existing bare token", `access_token=synthetic-token`, "synthetic-token"},
		{"OAuth query", `https://example.invalid/callback?code=synthetic-code&state=synthetic-state`, "synthetic-code"},
		{"signed query", `https://example.invalid/file?X-Amz-Signature=synthetic-signature`, "synthetic-signature"},
	} {
		t.Run(test.name, func(t *testing.T) {
			redacted, counts := redactLogText(test.input)
			if strings.Contains(redacted, test.secret) || !strings.Contains(redacted, "❄") || len(counts) == 0 {
				t.Fatal("synthetic secret was not fully redacted")
			}
		})
	}
	redacted, _ := redactLogText(`{"level":"info","message":"synthetic useful log line"}`)
	if !strings.Contains(redacted, "synthetic useful log line") {
		t.Fatal("ordinary log text was removed")
	}
}

func TestLogShareRemovesOAuthAndCDNSignatureQueryValues(t *testing.T) {
	for _, key := range []string{"code", "state", "access_token", "refresh_token", "session_id", "X-Amz-Signature", "X-Goog-Signature", "sig"} {
		raw := "https://fixture.invalid/path?keep=visible&" + key + "=private-test-value&other=untouched"
		redacted, _ := redactLogText(raw)
		if strings.Contains(redacted, "private-test-value") || !strings.Contains(redacted, "keep=visible") || !strings.Contains(redacted, "other=untouched") {
			t.Errorf("%s: %s", key, redacted)
		}
	}
}
