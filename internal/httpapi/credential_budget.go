package httpapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"golang.org/x/sync/semaphore"
	"mcmods-cn-backend/internal/security"
)

var (
	credentialRejected, loginAuditFailures, loginUpdateFailures, loginAvatarFailures, deliveryFailures atomic.Uint64
	errCredentialBusy                                                                                  = errors.New("credential budget exhausted")
	credentialSlots                                                                                    = semaphore.NewWeighted(credentialLimit)
	credentialLimit                                                                                    = credentialCapacity()
	credentialImpossible                                                                               atomic.Uint64
)

// Reserve at most half the memory limit for Argon2. One normal invocation
// uses 64 MiB and two lanes. Older, larger encodings consume multiple units.
func credentialMemoryLimit() int64 {
	limit := debug.SetMemoryLimit(-1)
	if runtime.GOOS == "linux" {
		for _, file := range []string{"/sys/fs/cgroup/memory.max", "/sys/fs/cgroup/memory/memory.limit_in_bytes"} {
			b, e := os.ReadFile(file)
			if e == nil {
				if n, e := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64); e == nil && n > 0 {
					limit = min(limit, n)
				}
			}
		}
	}
	return limit / (128 << 20)
}
func credentialCapacity() int64 {
	return max(1, min(8, int64((runtime.GOMAXPROCS(0)+1)/2), credentialMemoryLimit()))
}
func reserveCredential(ctx context.Context, encoded string) (func(), bool) {
	units := int64(1)
	if parts := strings.Split(encoded, "$"); len(parts) == 5 {
		var mem, it uint32
		var lanes uint8
		if _, err := fmt.Sscanf(parts[2], "m=%d,t=%d,p=%d", &mem, &it, &lanes); err == nil {
			if int64(mem)*1024 > credentialMemoryLimit()*(64<<20) {
				credentialImpossible.Add(1)
				return nil, false
			}
			units = max(units, (int64(mem)+65535)/65536, (int64(lanes)+1)/2)
		}
	}
	wait, cancel := context.WithTimeout(ctx, 150*time.Millisecond)
	defer cancel()
	// Legacy records can take exclusive ownership of a small CPU pool.
	units = min(units, credentialLimit)
	if credentialSlots.Acquire(wait, units) != nil {
		credentialRejected.Add(1)
		return nil, false
	}
	return func() { credentialSlots.Release(units) }, true
}
func verifyCredential(ctx context.Context, password, encoded string) (bool, bool) {
	release, ok := reserveCredential(ctx, encoded)
	if !ok {
		return false, false
	}
	defer release()
	return security.VerifyPassword(password, encoded), true
}
func hashCredential(ctx context.Context, password string) (string, bool, error) {
	release, ok := reserveCredential(ctx, "")
	if !ok {
		return "", false, errCredentialBusy
	}
	defer release()
	hash, err := security.HashPassword(password)
	return hash, true, err
}
func writeCredentialBusy(w http.ResponseWriter) {
	writeAPIError(w, 503, "AUTH_BUSY", "认证服务繁忙，请稍后重试", 1, nil)
}
func decodeAuthJSON(r *http.Request, target any) error {
	r.Body = http.MaxBytesReader(nil, r.Body, 16<<10)
	return decodeJSON(r, target)
}
