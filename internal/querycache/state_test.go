package querycache

import (
	"context"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"

	"mcmods-cn-backend/internal/config"
)

func redisStateTestCache(t *testing.T) (*Cache, *miniredis.Miniredis) {
	t.Helper()
	server := miniredis.RunT(t)
	cache := New(config.RedisConfig{
		Enabled: true, Addr: server.Addr(), Prefix: "mcmods", Namespace: "test",
		PoolSize: 4, MinIdleConns: 1, DialTimeout: time.Second, ReadTimeout: time.Second, WriteTimeout: time.Second,
		TTL: time.Minute, PresenceEnabled: true, PresenceTTL: 2 * time.Minute,
		UnreadCounterEnabled: true, UnreadTTL: time.Minute,
	})
	t.Cleanup(func() { _ = cache.Close() })
	return cache, server
}

func TestPresenceTracksMultipleSessionsWithoutKeysScan(t *testing.T) {
	cache, _ := redisStateTestCache(t)
	ctx := context.Background()
	now := time.Now().UTC()
	cache.TouchUserPresence(ctx, 42, "session-a", now, 2*time.Minute)
	cache.TouchUserPresence(ctx, 42, "session-b", now, 2*time.Minute)
	cache.RemoveUserPresence(ctx, 42, "session-a", now, 2*time.Minute)
	if !cache.UsersOnline(ctx, []int64{42}, now, 2*time.Minute)[42] {
		t.Fatal("second session should keep user online")
	}
	cache.RemoveUserPresence(ctx, 42, "session-b", now, 2*time.Minute)
	if cache.UsersOnline(ctx, []int64{42}, now, 2*time.Minute)[42] {
		t.Fatal("user should be offline after all sessions leave")
	}
}

func TestUnreadInvalidationRebuildsBothCountsOnce(t *testing.T) {
	cache, _ := redisStateTestCache(t)
	ctx := t.Context()
	var loads int
	truth := UnreadSummary{Notifications: 2, Messages: 1}
	loader := func(context.Context) (UnreadSummary, error) {
		loads++
		return truth, nil
	}
	first, err := cache.LoadUnread(ctx, 9, loader)
	if err != nil || first.Total() != 3 {
		t.Fatalf("summary=%+v err=%v", first, err)
	}
	cache.InvalidateUnread(ctx, 9)
	truth.Messages = 0
	for range 2 {
		value, err := cache.LoadUnread(ctx, 9, loader)
		if err != nil || value != truth {
			t.Fatalf("summary=%+v want=%+v err=%v", value, truth, err)
		}
	}
	if loads != 2 {
		t.Fatalf("loaded %d times, want 2", loads)
	}
}

func TestAuditNEXT001LegacyUnreadDerivativeIsRebuilt(t *testing.T) {
	cache, redisServer := redisStateTestCache(t)
	ctx := context.Background()
	key := cache.prefix + "unread:user:9"
	redisServer.HSet(key, "notifications", "77", "messages", "0", "epoch", "0")
	cache.InvalidateUnread(ctx, 9)
	if redisServer.HGet(key, "version") != "" {
		t.Fatal("invalidation promoted an unverified legacy derivative")
	}
	value, err := cache.LoadUnread(ctx, 9, func(context.Context) (UnreadSummary, error) { return UnreadSummary{Notifications: 1}, nil })
	if err != nil || value.Notifications != 1 {
		t.Fatalf("legacy derivative reused: %+v err=%v", value, err)
	}
	if redisServer.HGet(key, "version") != "2" {
		t.Fatal("rebuilt unread derivative did not record its format")
	}
}

func TestUnreadReconciliationRepairsDrift(t *testing.T) {
	cache, _ := redisStateTestCache(t)
	ctx := context.Background()
	_, err := cache.LoadUnread(ctx, 11, func(context.Context) (UnreadSummary, error) {
		return UnreadSummary{Notifications: 9, Messages: 4}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	drifted, err := cache.ReconcileUnread(ctx, 11, UnreadSummary{Notifications: 2, Messages: 1})
	if err != nil || !drifted {
		t.Fatalf("reconcile drifted=%v err=%v", drifted, err)
	}
	value, err := cache.LoadUnread(ctx, 11, func(context.Context) (UnreadSummary, error) {
		return UnreadSummary{Notifications: 2, Messages: 2}, nil
	})
	if err != nil || value.Notifications != 2 || value.Messages != 2 {
		t.Fatalf("unexpected reconciled value %+v err=%v", value, err)
	}
	metrics := cache.Metrics()
	if metrics.UnreadCalibrations != 1 || metrics.UnreadDrifts != 1 {
		t.Fatalf("unexpected reconciliation metrics %+v", metrics)
	}
}

func TestUnreadReconciliationCandidatesRotateOnlyLiveServedEntries(t *testing.T) {
	cache := New(config.RedisConfig{UnreadTTL: time.Minute})
	ctx := context.Background()
	for _, userID := range []int64{30, 10, 20} {
		if _, err := cache.LoadUnread(ctx, userID, func(context.Context) (UnreadSummary, error) {
			return UnreadSummary{Notifications: userID}, nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	cache.mu.Lock()
	expired := cache.unread[20]
	expired.expiresAt = time.Now().Add(-time.Second)
	cache.unread[20] = expired
	cache.mu.Unlock()

	first := cache.UnreadReconciliationCandidates(1)
	second := cache.UnreadReconciliationCandidates(1)
	if len(first) != 1 || len(second) != 1 || first[0] != 10 || second[0] != 30 {
		t.Fatalf("rotating candidates first=%v second=%v", first, second)
	}
	if third := cache.UnreadReconciliationCandidates(10); len(third) != 2 || third[0] != 10 || third[1] != 30 {
		t.Fatalf("wrapped candidates=%v", third)
	}
	cache.mu.Lock()
	_, retainedExpired := cache.unread[20]
	cache.mu.Unlock()
	if retainedExpired {
		t.Fatal("expired unread derivative remained a reconciliation candidate")
	}
}

func TestUnreadColdLoadCannotRefillAfterCommit(t *testing.T) {
	for _, shared := range []bool{false, true} {
		t.Run(map[bool]string{false: "local", true: "shared"}[shared], func(t *testing.T) {
			reader := New(config.RedisConfig{UnreadTTL: time.Minute})
			writer := reader
			if shared {
				reader, _ = redisStateTestCache(t)
				writer = New(reader.Config())
				t.Cleanup(func() { _ = writer.Close() })
			}
			ctx := t.Context()
			taken, release := make(chan struct{}), make(chan struct{})
			calls := 0
			done := make(chan UnreadSummary, 1)
			go func() {
				value, err := reader.LoadUnread(ctx, 72, func(context.Context) (UnreadSummary, error) {
					calls++
					if calls == 1 {
						close(taken)
						<-release
						return UnreadSummary{}, nil
					}
					return UnreadSummary{Messages: 1}, nil
				})
				if err != nil {
					t.Error(err)
				}
				done <- value
			}()
			<-taken
			writer.InvalidateUnread(ctx, 72)
			close(release)
			if got := <-done; got.Messages != 1 {
				t.Fatalf("returned superseded snapshot %+v", got)
			}
			value, err := reader.LoadUnread(ctx, 72, func(context.Context) (UnreadSummary, error) { return UnreadSummary{Messages: 1}, nil })
			if err != nil || value.Messages != 1 {
				t.Fatalf("stored stale snapshot %+v error=%v", value, err)
			}
			if _, err = reader.ReconcileUnread(ctx, 72, UnreadSummary{}); err != nil {
				t.Fatal(err)
			}
			value, err = reader.LoadUnread(ctx, 72, func(context.Context) (UnreadSummary, error) { return UnreadSummary{Messages: 2}, nil })
			if err != nil || value.Messages != 2 {
				t.Fatalf("reconciliation restored an old snapshot %+v error=%v", value, err)
			}
		})
	}
}

func TestRedisKeysAreEnvironmentNamespaced(t *testing.T) {
	cache, redisServer := redisStateTestCache(t)
	cache.Set(context.Background(), "session:hashed", []byte("value"), time.Minute)
	if !redisServer.Exists("mcmods:test:session:hashed") {
		t.Fatalf("expected namespaced key, got %v", redisServer.Keys())
	}
}

func TestWave7UnreadBatchFencesAndPartialFailure(t *testing.T) {
	cache, server := redisStateTestCache(t)
	ctx := context.Background()
	truth := map[int64]UnreadSummary{}
	for id := int64(1); id <= 101; id++ {
		truth[id] = UnreadSummary{Messages: id}
		if _, err := cache.LoadUnread(ctx, id, func(context.Context) (UnreadSummary, error) { return truth[id], nil }); err != nil {
			t.Fatal(err)
		}
	}
	truth[3] = UnreadSummary{Messages: 200}
	a, b, c := cache.unreadKeys(1), cache.unreadKeys(2), cache.unreadKeys(3)
	server.Del(b[1])
	server.Set(b[1], "wrong-type")
	server.Set(c[2], "reserved")
	results := cache.ReconcileUnreadBatch(ctx, truth)
	if len(results) != 101 || results[2].Err == nil || !results[3].Drifted || results[3].Err != nil || results[1].Err != nil || results[1].Drifted {
		t.Fatal(results[1], results[2], results[3])
	}
	if !server.Exists(a[1]) || server.Exists(c[1]) || server.Exists(c[2]) {
		t.Fatal("wrong derivative invalidated")
	}
}
