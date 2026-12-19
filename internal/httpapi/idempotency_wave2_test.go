package httpapi

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func randomHex(n int) string {
	s, err := secureHex(n)
	if err != nil {
		panic(err)
	}
	return s
}
func TestRequestKeyAndBodyDigest(t *testing.T) {
	r := httptest.NewRequest("POST", "/", nil)
	if k, err := requestKey(r, ""); k != "" || err != nil {
		t.Fatal(k, err)
	}
	r.Header.Set("Idempotency-Key", "one")
	if k, err := requestKey(r, "one"); k != "one" || err != nil {
		t.Fatal(k, err)
	}
	if _, err := requestKey(r, "two"); err == nil {
		t.Fatal("ambiguous key")
	}
	a := createCommentRequest{Body: "A"}
	b := a
	b.Body = "B"
	if bytes.Equal(a.digest(), b.digest()) {
		t.Fatal("different content shares a receipt")
	}
}

func TestWriteKeysRejectAmbiguityBeforeBusinessMutation(t *testing.T) {
	s := &Server{}
	for _, tc := range []struct {
		handler http.HandlerFunc
		body    string
	}{
		{s.resolveUnifiedReport, `{"conclusion":"valid","idempotencyKey":"first"}`},
		{s.reopenUnifiedReport, `{"reason":"evidence","idempotencyKey":"first"}`},
	} {
		r := httptest.NewRequest("POST", "/", strings.NewReader(tc.body))
		r.Header.Set("Idempotency-Key", "other")
		w := httptest.NewRecorder()
		tc.handler(w, r)
		if w.Code != 400 || !strings.Contains(w.Body.String(), "idempotency") {
			t.Fatalf("inconsistent report key HTTP %d: %s", w.Code, w.Body.String())
		}
	}
	for _, bad := range []string{"first\r", "\nfirst", "first\x00", strings.Repeat("x", 129)} {
		r := httptest.NewRequest("POST", "/", nil)
		if _, err := requestKey(r, bad); err == nil {
			t.Fatalf("accepted %q", bad)
		}
		if _, ok := economyIdempotencyKey(httptest.NewRecorder(), r, bad); ok {
			t.Fatal("unsafe economy key")
		}
	}
	r := httptest.NewRequest("POST", "/", nil)
	r.Header.Add("Idempotency-Key", "first")
	r.Header.Add("Idempotency-Key", "first")
	if _, err := requestKey(r, "first"); err == nil {
		t.Fatal("duplicate header accepted")
	}
}
