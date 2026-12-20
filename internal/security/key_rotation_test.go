package security

import (
	"bytes"
	"testing"
	"time"
)

func TestDualReadSingleWritePreservesTokenChecks(t *testing.T) {
	const old, current = "old-test-token-secret-at-least-32-bytes", "current-test-token-secret-at-least-32-bytes"
	c, err := NewClaims("rotate001", "user", "user@example.test", 5, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{old, current} {
		token, err := SignToken(key, c)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := ParseToken(current, token, old); err != nil || got.SessionID != c.SessionID {
			t.Fatalf("valid token not accepted during overlap: %v", err)
		}
		if _, err := ParseToken(current, token); (err == nil) != (key == current) {
			t.Fatal("unexpected validity after retirement")
		}
		if _, err := ParseToken(old, token); (err == nil) != (key == old) {
			t.Fatal("wrong signing key")
		}
	}
	header := map[string]string{"alg": "HS256", "typ": "JWT"}
	for _, token := range []string{
		makeTokenForTest(t, old, header, withTokenTimes(c, 1, 2)),
		makeTokenForTest(t, old, header, withTokenAuthVersion(c, 0)),
		makeTokenForTest(t, old, map[string]string{"alg": "none", "typ": "JWT"}, c),
		makeTokenForTest(t, "", header, c),
	} {
		for _, prior := range []string{old, ""} {
			if _, err := ParseToken(current, token, prior); err == nil {
				t.Fatal("rotation accepted invalid token")
			}
		}
	}
}

func TestDualReadSingleWriteEncryptedSettings(t *testing.T) {
	const old, current = "old-test-settings-secret-at-least-32-bytes", "current-test-settings-secret-at-least-32-bytes"
	payload := []byte(`{"enabled":true}`)
	for _, key := range []string{old, current} {
		stored, err := EncryptSetting(key, payload)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := DecryptSetting(current, stored, old); err != nil || !bytes.Equal(got, payload) {
			t.Fatalf("valid envelope rejected: %v", err)
		}
		if _, err := DecryptSetting(old, stored); (err == nil) != (key == old) {
			t.Fatal("unexpected settings writer")
		}
		if _, err := DecryptSetting(current, stored); (err == nil) != (key == current) {
			t.Fatal("unexpected validity after retirement")
		}
	}
	other, err := EncryptSetting("unrelated-test-settings-secret-at-least-32", payload)
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range [][]byte{payload, other, []byte(`{"_encryption":"aes-gcm-v1","nonce":"x","ciphertext":"y"}`)} {
		if _, err := DecryptSetting(current, bad, old); err == nil {
			t.Fatal("invalid encrypted setting accepted")
		}
	}
}
