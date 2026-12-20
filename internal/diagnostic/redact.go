package diagnostic

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"regexp"
	"strings"
)

// Drop the whole diagnostic on a match. Quoted values, multiline cookies,
// nested JSON and DSNs cannot safely be split on whitespace or punctuation.
var sensitive = regexp.MustCompile("(?i)(authorization|cookie|passwd|password|secret|token|signature|api[-_]?key|private[-_ ]?key|credential|session[-_]?id|oauth|access[-_]?key|dsn|mail[-_]?body|payload|request[-_]?body|refresh[-_]?token)")
var inline = regexp.MustCompile("(?i)([a-z][a-z0-9+.-]*://[^ ]+|[?&][^ ]+=|bearer[ ]+|basic[ ]+[a-z0-9+/]{8}|(code|state|sig|email|body|query|pwd)[\\x22' ]*[:=]|eyJ[a-z0-9_-]+\\.[a-z0-9_-]+\\.|sk-[a-z0-9_-]{8}|[^ ]+@[^ ]+\\.[^ ]+|SQLSTATE [0-9A-Z]{5})")

func SensitiveKey(name string) bool {
	switch strings.ToLower(name) {
	case "body", "email", "query", "url", "input", "headers", "user_agent", "code_verifier":
		return true
	}
	return sensitive.MatchString(name)
}
func Safe(message string) string {
	if sensitive.MatchString(message) || inline.MatchString(message) {
		return "[redacted]"
	}
	return Text(message, 4096)
}

type Trace struct {
	ID      string `json:"trace_id"`
	Span    string `json:"span_id"`
	Request string `json:"request_id"`
}
type traceKey struct{}

func From(ctx context.Context) Trace { v, _ := ctx.Value(traceKey{}).(Trace); return v }
func validID(v string, n int) bool {
	if len(v) != n || strings.Trim(v, "0") == "" {
		return false
	}
	_, err := hex.DecodeString(v)
	return err == nil
}
func newID(n int) string { b := make([]byte, n); rand.Read(b); return hex.EncodeToString(b) }
func WithTrace(ctx context.Context, id, request string) context.Context {
	if !validID(id, 32) {
		id = newID(16)
	}
	if !validID(request, 32) {
		request = newID(16)
	}
	return context.WithValue(ctx, traceKey{}, Trace{id, newID(8), request})
}
func RequestTrace(ctx context.Context, header, request string) context.Context {
	p := strings.Split(header, "-")
	var id string
	if len(p) == 4 && p[0] == "00" && validID(p[1], 32) && validID(p[2], 16) && (p[3] == "00" || p[3] == "01") {
		id = p[1]
	}
	return WithTrace(ctx, id, request)
}

// JSON normalizes structured diagnostics at the persistence boundary. Preserve
// integer IDs without passing through float64. Never return raw malformed input.
func JSON(value any) []byte {
	raw, err := json.Marshal(value)
	if err != nil {
		return []byte("{}")
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	var body any
	if d.Decode(&body) != nil {
		return []byte("{}")
	}
	var clean func(any) any
	clean = func(v any) any {
		switch val := v.(type) {
		case string:
			return Safe(val)
		case []any:
			for i, child := range val {
				val[i] = clean(child)
			}
		case map[string]any:
			for k, child := range val {
				if SensitiveKey(k) || Safe(k) != k {
					delete(val, k)
					continue
				}
				val[k] = clean(child)
			}
		}
		return v
	}
	out, err := json.Marshal(clean(body))
	if err != nil {
		return []byte("{}")
	}
	return out
}
