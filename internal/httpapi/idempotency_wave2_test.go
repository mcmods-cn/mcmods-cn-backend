package httpapi

import (
	"bytes"
	"net/http/httptest"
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
