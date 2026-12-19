package security

import (
	"bytes"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
)

// YggdrasilKeys keeps exactly one signer. The overlap key only needs
// verification material, so no retired private key needs to be deployed.
func YggdrasilKeys(current, previous string) (*rsa.PrivateKey, *rsa.PublicKey, error) {
	privateBlock := decodeKeyBlock(current)
	var signer *rsa.PrivateKey
	if privateBlock != nil {
		switch privateBlock.Type {
		case "RSA PRIVATE KEY":
			if key, err := x509.ParsePKCS1PrivateKey(privateBlock.Bytes); err == nil {
				signer = key
			}
		case "PRIVATE KEY":
			if key, err := x509.ParsePKCS8PrivateKey(privateBlock.Bytes); err == nil {
				signer, _ = key.(*rsa.PrivateKey)
			}
		}
	}
	if signer == nil || signer.N.BitLen() < 2048 || signer.Validate() != nil {
		return nil, nil, errors.New("YGGDRASIL_PRIVATE_KEY_BASE64 must contain a base64-encoded PEM RSA private key of at least 2048 bits")
	}
	if previous == "" {
		return signer, nil, nil
	}
	var verifier *rsa.PublicKey
	if block := decodeKeyBlock(previous); block != nil && block.Type == "PUBLIC KEY" {
		if key, err := x509.ParsePKIXPublicKey(block.Bytes); err == nil {
			verifier, _ = key.(*rsa.PublicKey)
		}
	}
	if verifier == nil || verifier.N.BitLen() < 2048 || verifier.E < 3 || verifier.E%2 == 0 || verifier.N.Cmp(signer.N) == 0 {
		return nil, nil, errors.New("YGGDRASIL_PUBLIC_KEY_BASE64_PREVIOUS must contain a distinct base64-encoded PKIX PEM RSA public key of at least 2048 bits")
	}
	return signer, verifier, nil
}

func decodeKeyBlock(encoded string) *pem.Block {
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		raw, err = base64.RawStdEncoding.DecodeString(encoded)
	}
	raw = bytes.TrimSpace(raw)
	if err != nil || !bytes.HasPrefix(raw, []byte("-----BEGIN ")) || bytes.Count(raw, []byte("-----BEGIN ")) != 1 {
		return nil
	}
	block, rest := pem.Decode(raw)
	if block == nil || len(block.Headers) != 0 || len(bytes.TrimSpace(rest)) != 0 {
		return nil
	}
	return block
}
