package security

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"

	"golang.org/x/crypto/argon2"
)

const (
	MinPasswordBytes     = 8
	MaxPasswordBytes     = 1024
	passwordSaltBytes    = 16
	passwordKeyBytes     = 32
	argon2Time           = uint32(3)
	argon2MemoryKiB      = uint32(64 * 1024)
	argon2Threads        = uint8(2)
	argon2Version        = argon2.Version
	maxArgon2MemoryKiB   = uint32(256 * 1024)
	maxArgon2Iterations  = uint32(10)
	maxArgon2Parallelism = uint8(16)
)

// ValidPasswordLength is the byte-length policy for newly chosen passwords.
func ValidPasswordLength(password string) bool {
	return len(password) >= MinPasswordBytes && len(password) <= MaxPasswordBytes
}

func HashPassword(password string) (string, error) {
	salt := make([]byte, passwordSaltBytes)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	key := argon2.IDKey([]byte(password), salt, argon2Time, argon2MemoryKiB, argon2Threads, passwordKeyBytes)
	return fmt.Sprintf(
		"argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s",
		argon2Version,
		argon2MemoryKiB,
		argon2Time,
		argon2Threads,
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(key),
	), nil
}

type passwordHash struct {
	memory, iterations uint32
	threads            uint8
	salt, expected     []byte
}

// UsablePasswordHash recognizes exactly the encodings accepted by the login
// verifier, without running Argon2 or treating a disabled marker as a password.
func UsablePasswordHash(encoded string) bool {
	_, ok := parsePasswordHash(encoded)
	return ok
}

func parsePasswordHash(encoded string) (passwordHash, bool) {
	parts := strings.Split(encoded, "$")
	if len(parts) != 5 || parts[0] != "argon2id" {
		return passwordHash{}, false
	}
	var version int
	var memory, iterations uint32
	var threads uint8
	if _, err := fmt.Sscanf(parts[1], "v=%d", &version); err != nil || version != argon2Version {
		return passwordHash{}, false
	}
	if _, err := fmt.Sscanf(parts[2], "m=%d,t=%d,p=%d", &memory, &iterations, &threads); err != nil ||
		memory < 8*1024 || memory > maxArgon2MemoryKiB ||
		iterations == 0 || iterations > maxArgon2Iterations ||
		threads == 0 || threads > maxArgon2Parallelism {
		return passwordHash{}, false
	}
	salt, err := base64.RawStdEncoding.DecodeString(parts[3])
	if err != nil || len(salt) < 8 || len(salt) > 64 {
		return passwordHash{}, false
	}
	expected, err := base64.RawStdEncoding.DecodeString(parts[4])
	if err != nil || len(expected) < 16 || len(expected) > 64 {
		return passwordHash{}, false
	}
	return passwordHash{memory, iterations, threads, salt, expected}, true
}

func VerifyPassword(password string, encoded string) bool {
	hash, ok := parsePasswordHash(encoded)
	if !ok {
		return false
	}
	keyLength := uint32(len(hash.expected)) // #nosec G115 -- decoded key length is validated to the range 16..64 above.
	actual := argon2.IDKey([]byte(password), hash.salt, hash.iterations, hash.memory, hash.threads, keyLength)
	return subtle.ConstantTimeCompare(actual, hash.expected) == 1
}

func HashCode(code string) (string, error) {
	if strings.TrimSpace(code) == "" {
		return "", errors.New("empty code")
	}
	return HashPassword(code)
}

func VerifyCode(code string, encoded string) bool {
	return VerifyPassword(code, encoded)
}
