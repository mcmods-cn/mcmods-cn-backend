package querycache

import (
	"context"
	"github.com/alicebob/miniredis/v2"
	"mcmods-cn-backend/internal/config"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestF03SharedUnreadLeaseAndCommittedGeneration(t *testing.T) {
	store := miniredis.RunT(t)
	var calls atomic.Int32
	load := func(context.Context) (UnreadSummary, error) {
		calls.Add(1)
		time.Sleep(80 * time.Millisecond)
		return UnreadSummary{Messages: 3}, nil
	}
	var wg sync.WaitGroup
	var last *Cache
	for range 3 {
		c := New(config.RedisConfig{Enabled: true, UnreadCounterEnabled: true, PoolSize: 2, Addr: store.Addr()})
		last = c
		t.Cleanup(func() { _ = c.Close() })
		wg.Go(func() {
			v, err := c.LoadUnreadVersion(t.Context(), 7, "2-3", load)
			if err != nil || v.Messages != 3 {
				t.Error(err, v)
			}
		})
	}
	wg.Wait()
	if calls.Load() != 1 {
		t.Fatal("duplicate SQL", calls.Load())
	}
	// No DEL. A revision advanced by the write transaction must still fence this hash.
	v, e := last.LoadUnreadVersion(t.Context(), 7, "2-4", func(context.Context) (UnreadSummary, error) { return UnreadSummary{}, nil })
	if e != nil || v.Total() != 0 {
		t.Fatal(e, v)
	}
}
func TestF03OpenCircuitOneHotGeneration(t *testing.T) {
	store := miniredis.RunT(t)
	c := New(config.RedisConfig{Enabled: true, PoolSize: 2, Addr: store.Addr()})
	defer c.Close()
	c.queryRetryAt = time.Now().Add(time.Minute)
	var calls atomic.Int32
	var wg sync.WaitGroup
	for range 24 {
		wg.Go(func() {
			v, e := c.GetOrLoad(t.Context(), "public-source:v1:tags:dataset:17", func(context.Context) ([]byte, error) {
				calls.Add(1)
				time.Sleep(100 * time.Millisecond)
				return []byte("v"), nil
			})
			if e != nil || string(v) != "v" {
				t.Error(e)
			}
		})
	}
	wg.Wait()
	if calls.Load() != 1 {
		t.Fatal("hot miss calls", calls.Load())
	}
}

func TestF03PresenceCardinalityAndExpiry(t *testing.T) {
	store := miniredis.RunT(t)
	c := New(config.RedisConfig{Enabled: true, PresenceEnabled: true, PoolSize: 2, Addr: store.Addr()})
	defer c.Close()
	now := time.Now()
	for i := range 75 {
		c.TouchUserPresence(t.Context(), 7, strconv.Itoa(i), now.Add(time.Duration(i)*time.Second), time.Hour)
	}
	key, _ := c.redisKey("presence:user:7:sessions")
	if n, err := c.redis.ZCard(t.Context(), key).Result(); err != nil || n != 64 {
		t.Fatal(n, err)
	}
	if store.TTL(key) > 30*time.Minute {
		t.Fatal("unbounded TTL")
	}
	store.FastForward(31 * time.Minute)
	if store.Exists(key) {
		t.Fatal("idle user retained")
	}
}
