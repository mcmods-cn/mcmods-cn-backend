package querycache

import (
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"mcmods-cn-backend/internal/config"
)

func TestRealtimeLeaseReportsAdmissionScope(t *testing.T) {
	for _, backend := range []string{"local", "redis"} {
		t.Run(backend, func(t *testing.T) {
			cfg := config.RedisConfig{}
			if backend == "redis" {
				cfg.Enabled = true
				cfg.Addr = miniredis.RunT(t).Addr()
			}
			c := New(cfg)
			defer c.Close()
			acquire := func(actor int64, session, scope string) *RealtimeLease {
				t.Helper()
				lease, limit := c.AcquireRealtimeLease(t.Context(), actor, session, 3, 2, 1, time.Minute)
				if limit.Backend != backend || limit.Scope != scope || limit.Unavailable || limit.Allowed != (scope == "") || (lease != nil) != limit.Allowed || (!limit.Allowed && limit.RetryAfter <= 0) {
					t.Fatalf("expected %s/%s, got %+v", backend, scope, limit)
				}
				return lease
			}
			first := acquire(1, "a", "")
			acquire(1, "a", "session")
			acquire(1, "b", "")
			acquire(1, "c", "user")
			acquire(2, "d", "")
			acquire(3, "e", "global")
			first.Release(t.Context())
			acquire(1, "a", "")
		})
	}
}
