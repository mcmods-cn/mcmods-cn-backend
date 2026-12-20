package httpapi

import (
	"crypto"
	"crypto/rsa"
	"crypto/sha1" // #nosec G505 -- verify the wire signature mandated by Yggdrasil.
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"mcmods-cn-backend/internal/config"
)

func TestYggdrasilRotationPublishesOnlyVerificationMaterial(t *testing.T) {
	cfg := config.Config{Env: "development", ReplicaCount: 2, Yggdrasil: config.YggdrasilConfig{
		Enabled: true, PublicBaseURL: "https://auth.example.test/", TextureBaseURL: "https://media.example.test/",
		TokenTTL: time.Hour, JoinTTL: time.Minute, MaxTokens: 2, TextureMaxBytes: 1 << 20,
	}}
	if s := newYggdrasilService(cfg); s.disabledReason == nil || s.privateKey != nil {
		t.Fatal("shared service generated a temporary signer")
	}
	makeKey := func() string {
		t.Helper()
		key, err := generateYggdrasilPrivateKey()
		if err != nil {
			t.Fatal(err)
		}
		return key
	}
	cfg.Yggdrasil.PrivateKeyBase64 = makeKey()
	old := newYggdrasilService(cfg)
	if old.disabledReason != nil {
		t.Fatal(old.disabledReason)
	}
	cfg.Yggdrasil.PreviousPublicKeyBase64 = base64.StdEncoding.EncodeToString([]byte(old.publicKeyPEM))
	if newYggdrasilService(cfg).disabledReason == nil {
		t.Fatal("same key accepted as its own previous verifier")
	}
	cfg.Yggdrasil.PrivateKeyBase64 = makeKey()
	server := &Server{cfg: cfg}
	_, next := server.yggdrasilRuntimeSnapshot()
	if next.disabledReason != nil {
		t.Fatal(next.disabledReason)
	}
	w := httptest.NewRecorder()
	server.yggdrasilMetadata(w, httptest.NewRequest(http.MethodGet, "/", nil))
	var metadata struct {
		SignaturePublickey  string
		SignaturePublickeys []string
	}
	if err := json.Unmarshal(w.Body.Bytes(), &metadata); err != nil {
		t.Fatal(err)
	}
	if len(metadata.SignaturePublickeys) != 2 || metadata.SignaturePublickey != next.publicKeyPEM || metadata.SignaturePublickeys[0] != next.publicKeyPEM ||
		metadata.SignaturePublickeys[1] != old.publicKeyPEM || strings.Contains(w.Body.String(), cfg.Yggdrasil.PrivateKeyBase64) {
		t.Fatal("public key order or metadata confidentiality violated")
	}
	const value = "synthetic-texture-property"
	digest := sha1.Sum([]byte(value)) // #nosec G401 -- wire signature test.
	for i, signer := range []*yggdrasilService{next, old} {
		encoded, err := signer.signPropertyValue(value)
		if err != nil {
			t.Fatal(err)
		}
		signature, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil {
			t.Fatal(err)
		}
		for j, public := range metadata.SignaturePublickeys {
			block, _ := pem.Decode([]byte(public))
			if block == nil {
				t.Fatal("invalid public PEM")
			}
			key, err := x509.ParsePKIXPublicKey(block.Bytes)
			if err != nil {
				t.Fatal(err)
			}
			if ok := rsa.VerifyPKCS1v15(key.(*rsa.PublicKey), crypto.SHA1, digest[:], signature) == nil; ok != (i == j) {
				t.Fatalf("signer %d verified under key %d = %t", i, j, ok)
			}
		}
	}
	cfg.Yggdrasil.PreviousPublicKeyBase64 = cfg.Yggdrasil.PrivateKeyBase64
	if newYggdrasilService(cfg).disabledReason == nil {
		t.Fatal("private material accepted as a previous public verifier")
	}
}
