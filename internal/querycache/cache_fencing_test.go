package querycache

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"

	"mcmods-cn-backend/internal/config"
)

func TestSharedFillCommitFenceAndPeerInvalidation(t *testing.T) {
	a, _ := redisStateTestCache(t)
	b := New(a.cfg)
	defer b.Close()
	ctx := t.Context()
	const key = "user-card:metrics:v1:7"
	old := func(context.Context) ([]byte, error) { return []byte("old"), nil }
	for _, c := range []*Cache{a, b} {
		if _, err := c.GetOrLoad(ctx, key, old); err != nil {
			t.Fatal(err)
		}
	}
	a.Delete(ctx, key)
	started, release := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		_, err := b.GetOrLoad(ctx, key, func(ctx context.Context) ([]byte, error) { close(started); <-release; return old(ctx) })
		done <- err
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("peer retained old L1")
	}
	a.Delete(ctx, key)
	fresh := func(context.Context) ([]byte, error) { return []byte("new"), nil }
	if _, err := a.GetOrLoad(ctx, key, fresh); err != nil {
		t.Fatal(err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	for _, c := range []*Cache{a, b} {
		v, err := c.GetOrLoad(ctx, key, old)
		if err != nil || string(v) != "new" {
			t.Fatal(string(v), err)
		}
	}
}

func TestExplicitWriteAndPrefixDeleteFenceInFlightFill(t *testing.T) {
	c, _ := redisStateTestCache(t)
	ctx := t.Context()
	key, _ := c.redisKey("q:test")
	for _, write := range []bool{true, false} {
		c.Delete(ctx, "q:test")
		_, _, owner := c.sharedFill(ctx, key)
		if owner == nil {
			t.Fatal("no reservation")
		}
		if write {
			if !c.SetShared(ctx, "q:test", []byte("new"), time.Minute) {
				t.Fatal("write failed")
			}
		} else {
			c.InvalidatePrefix(ctx, "q:")
		}
		if owner.commit(ctx, []byte("stale"), time.Minute) {
			t.Fatal("old owner committed")
		}
		if got, hit := c.Get(ctx, "q:test"); hit != write || hit && string(got) != "new" {
			t.Fatal(hit, string(got))
		}
	}
}

func TestContendedFillWaitsForLease(t *testing.T) {
	a, _ := redisStateTestCache(t)
	b := New(a.cfg)
	defer b.Close()
	ctx := t.Context()
	entered, done := make(chan struct{}), make(chan error, 1)
	go func() {
		_, err := a.GetOrLoad(ctx, "hot", func(context.Context) ([]byte, error) {
			close(entered)
			time.Sleep(250 * time.Millisecond)
			return []byte("ok"), nil
		})
		done <- err
	}()
	<-entered
	v, err := b.GetOrLoad(ctx, "hot", func(context.Context) ([]byte, error) { return nil, errors.New("duplicate origin") })
	if err != nil || string(v) != "ok" || b.Metrics().FillWaitHits != 1 {
		t.Fatal(err, string(v))
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestUnreadReleasesOnlyConnectionAndRejectsExpiredFence(t *testing.T) {
	store := miniredis.RunT(t)
	c := New(config.RedisConfig{Enabled: true, UnreadCounterEnabled: true, PoolSize: 1, Addr: store.Addr()})
	defer c.Close()
	calls := 0
	v, err := c.LoadUnread(t.Context(), 7, func(ctx context.Context) (UnreadSummary, error) {
		calls++
		if err := c.redis.Ping(ctx).Err(); err != nil {
			return UnreadSummary{}, err
		}
		store.FastForward(11 * time.Second)
		return UnreadSummary{Messages: int64(calls)}, nil
	})
	if err != nil || calls != 2 || v.Messages != 2 {
		t.Fatal(err, calls, v)
	}
	calls = 0
	v, err = c.LoadUnread(t.Context(), 8, func(ctx context.Context) (UnreadSummary, error) {
		calls++
		store.SetError("ERR write disabled")
		return UnreadSummary{Messages: 8}, nil
	})
	store.SetError("")
	if err != nil || calls != 1 || v.Messages != 8 {
		t.Fatal(err, calls, v)
	}
}

func TestUnreadEpochBumpAfterEvictionDoesNotResurrectHashes(t *testing.T) {
	c, store := redisStateTestCache(t)
	ctx := t.Context()
	keys := c.unreadKeys(12)
	old := func(context.Context) (UnreadSummary, error) { return UnreadSummary{Messages: 1}, nil }
	if _, err := c.LoadUnread(ctx, 12, old); err != nil {
		t.Fatal(err)
	}
	// Only the global key was evicted. A blind INCR would restart at one.
	store.HSet(keys[1], "epoch", "1")
	store.Del(keys[0])
	next := c.BumpUnreadEpoch(ctx)
	if next == 1 || c.unreadDirty(12) {
		t.Fatal("reused old epoch", next)
	}
	fresh := func(context.Context) (UnreadSummary, error) { return UnreadSummary{Messages: 2}, nil }
	if v, err := c.LoadUnread(ctx, 12, fresh); err != nil || v.Messages != 2 {
		t.Fatal(v, err)
	}
	if n := c.BumpUnreadEpoch(ctx); n != next+1 {
		t.Fatalf("epoch lost integer precision: %d -> %d", next, n)
	}
}

func TestUnreadInvalidationsRepairAfterCanceledCommit(t *testing.T) {
	c, store := redisStateTestCache(t)
	ctx := t.Context()
	canceled, stop := context.WithCancel(ctx)
	stop()
	load := func(context.Context) (UnreadSummary, error) { return UnreadSummary{Messages: 1}, nil }
	if _, err := c.LoadUnread(ctx, 3, load); err != nil {
		t.Fatal(err)
	}
	store.SetError("ERR offline")
	c.InvalidateUnread(canceled, 3)
	c.BumpUnreadEpoch(canceled)
	if !c.unreadDirty(4) || c.Metrics().UnreadInvalidationFailures < 2 {
		t.Fatal("missed global repair")
	}
	store.SetError("")
	fresh := func(context.Context) (UnreadSummary, error) { return UnreadSummary{Messages: 9}, nil }
	if v, err := c.LoadUnread(ctx, 3, fresh); err != nil || v.Messages != 9 {
		t.Fatal(v, err)
	}
	for end := time.Now().Add(3 * time.Second); c.unreadDirty(3) && time.Now().Before(end); {
		time.Sleep(10 * time.Millisecond)
	}
	if c.unreadDirty(3) {
		t.Fatal("repair stalled")
	}
	if v, err := c.LoadUnread(ctx, 3, fresh); err != nil || v.Messages != 9 {
		t.Fatal(v, err)
	}
}

func TestClusterDistributionAndRotation(t *testing.T) {
	c := New(config.RedisConfig{Mode: "cluster", Enabled: true, Addrs: []string{"127.0.0.1:1"}})
	defer c.Close()
	tag := func(k string) string { a, _, _ := strings.Cut(k, "}"); return a }
	tags := map[string]bool{}
	for i := range 100 {
		k, _ := c.redisKey(fmt.Sprintf("query:{x}:%d", i))
		if tag(k) != tag(fillKey(k)) {
			t.Fatal("fill crossed slots")
		}
		tags[tag(k)] = true
	}
	if len(tags) < 80 {
		t.Fatal(len(tags))
	}
	old, _ := c.quotaRedisKeys("limit:", QuotaKey{Current: "one"}.WithBucket("user"))
	both, _ := c.quotaRedisKeys("limit:", QuotaKey{Current: "two", Previous: "one"}.WithBucket("user"))
	if old[0] != both[1] || tag(both[0]) != tag(both[1]) {
		t.Fatal(old, both)
	}
}

func TestCancelWaiterAndAdmissionBudgets(t *testing.T) {
	c := New(config.RedisConfig{})
	ctx, cancel := context.WithCancel(t.Context())
	entered, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	load := func(ctx context.Context) ([]byte, error) {
		if calls.Add(1) == 1 {
			close(entered)
		}
		<-release
		return []byte("ok"), ctx.Err()
	}
	done := make(chan error, 1)
	go func() { _, err := c.GetOrLoad(ctx, "k", load); done <- err }()
	<-entered
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("canceled waiter blocked")
	}
	close(release)
	if _, err := c.GetOrLoad(t.Context(), "k", load); err != nil || calls.Load() != 1 {
		t.Fatal(err, calls.Load())
	}
	for i := range 64 {
		c.setLocalTTL(fmt.Sprint(i), make([]byte, maxLocalValueBytes), time.Minute)
	}
	c.setLocalTTL("large", make([]byte, maxLocalValueBytes+1), time.Minute)
	if _, hit := c.getLocal("large"); hit || c.localBytes > maxLocalBytes {
		t.Fatal(c.localBytes)
	}
	for i := range maxLocalClaims {
		c.claims[fmt.Sprint(i)] = time.Now().Add(time.Minute)
	}
	c.claimOwners["0"] = "original"
	c.ClaimThrottle(t.Context(), "sample", time.Second)
	var exhausted *RateLimitError
	if _, ok, err := c.ClaimThrottleLease(t.Context(), "extra", time.Second); !errors.As(err, &exhausted) || exhausted.Result.RetryAfter < 50*time.Second || ok || c.claimOwners["0"] != "original" {
		t.Fatal(ok, err)
	}
}

func TestCircuitAndAtomicRealtimeRelease(t *testing.T) {
	c, store := redisStateTestCache(t)
	c.pauseQueries(context.DeadlineExceeded)
	for range 2 {
		c.pauseQueries(errors.New("down"))
	}
	if !c.canQueryRedis() {
		t.Fatal("early open")
	}
	c.pauseQueries(errors.New("down"))
	if c.canQueryRedis() {
		t.Fatal("no circuit")
	}
	c.queryRetryAt = time.Now().Add(-time.Second)
	if !c.canQueryRedis() || c.canQueryRedis() {
		t.Fatal("half-open probe count")
	}
	c.pauseQueries(nil)
	if !c.canQueryRedis() || c.Metrics().QueryCircuitCloses != 1 {
		t.Fatal("did not close")
	}
	lease, r := c.AcquireRealtimeLease(t.Context(), 9, "sid", 1, 1, 1, time.Minute)
	if !r.Allowed {
		t.Fatal(r)
	}
	key := c.prefix + "realtime:leases:user:9"
	store.Del(key)
	store.Set(key, "wrong type")
	lease.Release(t.Context())
	if lease.released.Load() || !store.Exists(c.prefix+"realtime:leases:all") {
		t.Fatal("partial release")
	}
	store.Del(key)
	lease.Release(t.Context())
	if !lease.released.Load() || store.Exists(c.prefix+"realtime:leases:all") || store.Exists(c.prefix+"realtime:leases:session:sid") {
		t.Fatal("retry failed")
	}
}
