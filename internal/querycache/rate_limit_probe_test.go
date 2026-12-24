package querycache

import (
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"

	"mcmods-cn-backend/internal/config"
)

func TestRateLimitProbeUsesOnlyOneExpiringNonBusinessKey(t *testing.T) {
	store := miniredis.RunT(t)
	cache := newSEC003SharedRateLimitCache(t, store.Addr(), "probe", true)
	ctx := t.Context()
	if decision := cache.ConsumeRateLimit(ctx, "auth", 2, time.Minute); !decision.Allowed {
		t.Fatal(decision)
	}
	for range 3 {
		if err := cache.CheckRateLimit(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if len(store.Keys()) != 2 || store.TTL(cache.prefix+"health:rate-limit") != 5*time.Second {
		t.Fatalf("probe left unexpected keys or TTL: %v", store.Keys())
	}
	store.FastForward(6 * time.Second)
	if len(store.Keys()) != 1 {
		t.Fatal("probe key did not expire")
	}
	if result := cache.ConsumeRateLimit(ctx, "auth", 2, time.Minute); !result.Allowed || result.Remaining != 0 || result.RetryAfter != 54*time.Second {
		t.Fatalf("probe consumed or refreshed a business window: %+v", result)
	}
	store.SetError("READONLY replica")
	if err := cache.CheckRateLimit(ctx); err == nil {
		t.Fatal("read-only Redis passed the writable probe")
	}
	if result := cache.ConsumeRateLimit(ctx, "auth", 2, time.Minute); result.Allowed || !result.Unavailable || result.RetryAfter != 5*time.Second {
		t.Fatal(result)
	}
	lease, claimed, err := cache.ClaimThrottleLease(ctx, "write", time.Minute)
	var rejection *RateLimitError
	if lease != nil || claimed || !errors.As(err, &rejection) || !rejection.Result.Unavailable || len(cache.claims) != 0 {
		t.Fatalf("write reservation during outage: lease=%v claimed=%v err=%v", lease, claimed, err)
	}
	store.SetError("")
	if err := cache.CheckRateLimit(ctx); err != nil {
		t.Fatal(err)
	}
	if result := cache.ConsumeRateLimit(ctx, "auth", 2, time.Minute); result.Allowed || result.Unavailable || result.RetryAfter != 54*time.Second {
		t.Fatalf("quota after recovery = %+v", result)
	}
}

func TestSharedRateLimitRejectsMissingExpiryAndInvalidCounter(t *testing.T) {
	store := miniredis.RunT(t)
	cache := newSEC003SharedRateLimitCache(t, store.Addr(), "invalid", true)
	for _, value := range []string{"14", "-2", "broken"} {
		if err := store.Set(cache.prefix+"limit:corrupt", value); err != nil {
			t.Fatal(err)
		}
		result := cache.ConsumeRateLimit(t.Context(), "corrupt", 5, time.Minute)
		if result.Allowed || !result.Unavailable || result.RetryAfter <= 0 || len(cache.limits) > 0 {
			t.Fatalf("corrupt counter %q = %+v", value, result)
		}
	}
	if cache.Metrics().Errors != 3 {
		t.Fatalf("missing Redis failure metrics: %+v", cache.Metrics())
	}
}

func TestRateLimitRotationReadsBothKeysAndOnlyWritesCurrent(t *testing.T) {
	store := miniredis.RunT(t)
	cache := newSEC003SharedRateLimitCache(t, store.Addr(), "rotation", true)
	ctx := t.Context()
	old := QuotaKey{Current: "old", Previous: "new"}
	current := QuotaKey{Current: "new", Previous: "old"}
	consume := func(key QuotaKey) RateLimitResult {
		return cache.ConsumeRateLimitPolicyWithKeys(ctx, key, 2, 2, time.Minute)
	}
	if result := consume(old); !result.Allowed || result.Remaining != 1 {
		t.Fatal(result)
	}
	store.FastForward(37 * time.Second)
	if result := consume(current); !result.Allowed || result.Remaining != 0 || result.RetryAfter != 23*time.Second {
		t.Fatalf("rotation reset quota or extended the fixed window: %+v", result)
	}
	for _, suffix := range []string{"old", "new"} {
		key := cache.prefix + "limit:" + suffix
		if count, err := store.Get(key); err != nil || count != "1" || store.TTL(key) != 23*time.Second {
			t.Fatalf("%s count=%s ttl=%s err=%v", suffix, count, store.TTL(key), err)
		}
	}
	if result := consume(old); result.Allowed || result.Unavailable {
		t.Fatalf("retiring primary bypassed the shared quota: %+v", result)
	}
	store.FastForward(23 * time.Second)
	if result := consume(current); !result.Allowed || result.Remaining != 1 {
		t.Fatalf("expired window remained active: %+v", result)
	}
	if err := store.Set(cache.prefix+"limit:old", "broken"); err != nil {
		t.Fatal(err)
	}
	if result := consume(current); result.Allowed || !result.Unavailable {
		t.Fatalf("corrupt retiring counter was ignored: %+v", result)
	}
}

func TestRateLimitRotationPreservesReservationsAndLocalFallback(t *testing.T) {
	store := miniredis.RunT(t)
	ctx := t.Context()
	local := New(config.RedisConfig{})
	redis := newSEC003SharedRateLimitCache(t, store.Addr(), "lease-rotation", true)
	old := QuotaKey{Current: "old", Previous: "new"}
	current := QuotaKey{Current: "new", Previous: "old"}
	for _, cache := range []*Cache{local, redis} {
		if result := cache.ConsumeRateLimitPolicyWithKeys(ctx, old, 1, 1, time.Minute); !result.Allowed {
			t.Fatal(result)
		}
		if result := cache.ConsumeRateLimitPolicyWithKeys(ctx, current, 1, 1, time.Minute); result.Allowed || result.Unavailable {
			t.Fatalf("counter reset on rotation: %+v", result)
		}
		lease, claimed, err := cache.ClaimThrottleLeaseWithKeys(ctx, old, time.Minute)
		if err != nil || !claimed {
			t.Fatalf("initial claim=%t err=%v", claimed, err)
		}
		if _, claimed, err = cache.ClaimThrottleLeaseWithKeys(ctx, current, time.Minute); err != nil || claimed {
			t.Fatalf("claim bypassed previous key: claimed=%t err=%v", claimed, err)
		}
		if err := lease.Release(ctx); err != nil {
			t.Fatal(err)
		}
		if _, claimed, err = cache.ClaimThrottleLeaseWithKeys(ctx, current, time.Minute); err != nil || !claimed {
			t.Fatalf("valid retry after release: claimed=%t err=%v", claimed, err)
		}
		if _, claimed, err = cache.ClaimThrottleLeaseWithKeys(ctx, old, time.Minute); err != nil || claimed {
			t.Fatalf("old primary bypassed current reservation: claimed=%t err=%v", claimed, err)
		}
	}
}

func TestRateWindowsChargeAllDimensionsAcrossBatchesAndRotation(t *testing.T) {
	store := miniredis.RunT(t)
	cache := newSEC003SharedRateLimitCache(t, store.Addr(), "dimensions", true)
	checks := make([]RateWindow, 19)
	for i := range checks {
		key := strconv.Itoa(i)
		checks[i] = RateWindow{Key: QuotaKey{Current: "old" + key, Previous: "new" + key}, Limit: 1, Window: time.Minute}
	}
	for i, r := range cache.ConsumeRateWindows(t.Context(), checks) {
		if !r.Allowed {
			t.Fatal(i, r)
		}
	}
	store.FastForward(12 * time.Second)
	for i := range checks {
		key := &checks[i].Key
		key.Current, key.Previous = key.Previous, key.Current
	}
	for i, r := range cache.ConsumeRateWindows(t.Context(), checks) {
		if r.Allowed || r.Unavailable || r.RetryAfter <= 0 {
			t.Fatal(i, r)
		}
	}
	if r := cache.ConsumeRateLimit(t.Context(), checks[18].Key.Current, 1, time.Minute); r.Allowed || r.Unavailable {
		t.Fatal("last dimension was skipped after denial", r)
	}
}
