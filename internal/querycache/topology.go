package querycache

import (
	"context"
	"errors"
	"math/rand/v2"
	"time"

	"github.com/redis/go-redis/v9"
	"golang.org/x/sync/singleflight"

	"mcmods-cn-backend/internal/config"
)

func redisClient(c config.RedisConfig) (redis.UniversalClient, error) {
	trust, err := c.TLSConfig()
	if err != nil {
		return nil, err
	}
	if c.PoolTimeout <= 0 {
		c.PoolTimeout = 100 * time.Millisecond
	}
	if c.DialAttempts <= 0 {
		c.DialAttempts = 1
	}
	if c.DialTimeout <= 0 {
		c.DialTimeout = 200 * time.Millisecond
	}
	if c.ReadTimeout <= 0 {
		c.ReadTimeout = 200 * time.Millisecond
	}
	if c.WriteTimeout <= 0 {
		c.WriteTimeout = 200 * time.Millisecond
	}
	switch c.Mode {
	case "cluster":
		if c.DB != 0 || len(c.Addrs) == 0 {
			return nil, errors.New("invalid Redis cluster configuration")
		}
		// MOVED schedules a topology refresh. Do not let the redirect loop
		// replay INCR/EVAL on ambiguous connection loss.
		return redis.NewClusterClient(&redis.ClusterOptions{
			Addrs: c.Addrs, MaxRedirects: -1,
			Username: c.Username, Password: c.Password, TLSConfig: trust,
			PoolSize: c.PoolSize, MaxActiveConns: c.PoolSize, MinIdleConns: c.MinIdleConns, PoolTimeout: c.PoolTimeout,
			ContextTimeoutEnabled: true, MaxRetries: -1, DialerRetries: c.DialAttempts,
			DialTimeout: c.DialTimeout, ReadTimeout: c.ReadTimeout, WriteTimeout: c.WriteTimeout,
		}), nil
	case "sentinel":
		if c.MasterName == "" || len(c.Addrs) == 0 {
			return nil, errors.New("invalid Redis sentinel configuration")
		}
		return redis.NewFailoverClient(&redis.FailoverOptions{
			DB: c.DB, MasterName: c.MasterName, SentinelAddrs: c.Addrs, SentinelUsername: c.SentinelUsername, SentinelPassword: c.SentinelPassword,
			Username: c.Username, Password: c.Password, TLSConfig: trust,
			PoolSize: c.PoolSize, MaxActiveConns: c.PoolSize, MinIdleConns: c.MinIdleConns, PoolTimeout: c.PoolTimeout,
			ContextTimeoutEnabled: true, MaxRetries: -1, DialerRetries: c.DialAttempts,
			DialTimeout: c.DialTimeout, ReadTimeout: c.ReadTimeout, WriteTimeout: c.WriteTimeout,
		}), nil
	case "", "standalone":
		return redis.NewClient(&redis.Options{
			Addr: c.Addr, DB: c.DB,
			Username: c.Username, Password: c.Password, TLSConfig: trust,
			PoolSize: c.PoolSize, MaxActiveConns: c.PoolSize, MinIdleConns: c.MinIdleConns, PoolTimeout: c.PoolTimeout,
			ContextTimeoutEnabled: true, MaxRetries: -1, DialerRetries: c.DialAttempts,
			DialTimeout: c.DialTimeout, ReadTimeout: c.ReadTimeout, WriteTimeout: c.WriteTimeout,
		}), nil
	}
	return nil, errors.New("unknown Redis mode")
}

func jitterTTL(ttl time.Duration) time.Duration {
	// Never extend a caller's maximum staleness.
	if ttl < 10*time.Millisecond {
		return ttl
	}
	return ttl - rand.N(ttl/10)
}

func (c *Cache) canQueryRedis() bool {
	if c.redis == nil {
		return false
	}
	c.circuitMu.Lock()
	defer c.circuitMu.Unlock()
	if c.queryRetryAt.IsZero() {
		return true
	}
	if c.probe || time.Now().Before(c.queryRetryAt) {
		return false
	}
	c.probe = true
	return true
}

func (c *Cache) pauseQueries(err error) {
	c.circuitMu.Lock()
	defer c.circuitMu.Unlock()
	c.probe = false
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return
	}
	if err == nil || errors.Is(err, redis.Nil) {
		if !c.queryRetryAt.IsZero() {
			c.metrics.closes.Add(1)
		}
		c.failures = 0
		c.queryRetryAt = time.Time{}
		return
	}
	c.failures++
	if c.failures >= 3 {
		if c.queryRetryAt.IsZero() {
			c.metrics.opens.Add(1)
		}
		c.queryRetryAt = time.Now().Add(750*time.Millisecond + rand.N(250*time.Millisecond))
	}
}

func coalesce(ctx context.Context, g *singleflight.Group, key string, load func(context.Context) (any, error)) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	result := g.DoChan(key, func() (any, error) {
		work, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		return load(work)
	})
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case r := <-result:
		return r.Val, r.Err
	}
}

var ErrLoadBusy = errors.New("cache origin concurrency exhausted")

func (c *Cache) acquireLoad(ctx context.Context) error {
	timer := time.NewTimer(250 * time.Millisecond)
	defer timer.Stop()
	select {
	case c.loads <- struct{}{}:
		return nil
	case <-timer.C:
		return ErrLoadBusy
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *Cache) releaseLoad() { <-c.loads }

// SettingsVersion coalesces simultaneous authoritative reads without keeping
// a stale version pointer on each replica after a peer's commit.
// ForgetSettingsVersion stops new readers joining a pre-commit lookup.
func (c *Cache) ForgetSettingsVersion() {
	if c != nil {
		c.group.Forget("\x00version:settings")
	}
}

func (c *Cache) SettingsVersion(ctx context.Context, load func(context.Context) (int64, error)) (int64, error) {
	v, err := coalesce(ctx, &c.group, "\x00version:settings", func(ctx context.Context) (any, error) {
		if err := c.acquireLoad(ctx); err != nil {
			return nil, err
		}
		defer c.releaseLoad()
		return load(ctx)
	})
	version, _ := v.(int64)
	return version, err
}

// A unique, expiring lease is also the write fence. DEL removes both keys
// in the same slot. Never let an expired or canceled owner release its successor.
type fillReservation struct {
	cache      *Cache
	key, token string
}

func fillKey(k string) string { return k + "\x00fill" }

const lookupAndReserve = `local v=redis.call('GET',KEYS[1])
if v then return {1,v} end
if redis.call('SET',KEYS[2],ARGV[1],'NX','PX',ARGV[2]) then return {0} end
return {-1,redis.call('PTTL',KEYS[2])}`

func (c *Cache) sharedFill(ctx context.Context, key string) ([]byte, bool, *fillReservation) {
	token, err := newRealtimeLeaseID()
	if err != nil {
		c.pauseQueries(nil)
		return nil, false, nil
	}
	const lease = 2 * time.Second
	until := time.Now().Add(lease)
	waiting := false
	for {
		start := time.Now()
		row, err := c.redis.Eval(ctx, lookupAndReserve, []string{key, fillKey(key)}, token, lease.Milliseconds()).Slice()
		c.recordRedisResult(start, err)
		c.pauseQueries(err)
		if err != nil || len(row) == 0 {
			c.metrics.localFallbacks.Add(1)
			return nil, false, nil
		}
		switch row[0] {
		case int64(1):
			if waiting {
				c.metrics.waitHits.Add(1)
			}
			c.metrics.redisHits.Add(1)
			return []byte(row[1].(string)), true, nil
		case int64(0):
			c.metrics.redisMisses.Add(1)
			if waiting {
				c.metrics.contended.Add(1)
			}
			return nil, false, &fillReservation{c, key, token}
		}
		waiting = true
		remaining := min(time.Until(until), time.Duration(row[1].(int64))*time.Millisecond)
		if remaining <= 0 {
			c.metrics.contended.Add(1)
			return nil, false, nil
		}
		delay := min(remaining, 25*time.Millisecond+rand.N(40*time.Millisecond))
		select {
		case <-ctx.Done():
			return nil, false, nil
		case <-time.After(delay):
		}
	}
}

func (r *fillReservation) commit(ctx context.Context, value []byte, ttl time.Duration) bool {
	started := time.Now()
	ok, err := r.cache.redis.Eval(ctx, `if redis.call('GET',KEYS[2])~=ARGV[1] then return 0 end
 redis.call('SET',KEYS[1],ARGV[2],'PX',ARGV[3])
 redis.call('DEL',KEYS[2])
 return 1`, []string{r.key, fillKey(r.key)}, r.token, value, max(1, ttl.Milliseconds())).Bool()
	r.cache.recordRedisResult(started, err)
	r.cache.pauseQueries(err)
	if err == nil {
		r.token = ""
	}
	return err == nil && ok
}

func (r *fillReservation) release() {
	if r.token == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := r.cache.redis.Eval(ctx, `if redis.call('GET',KEYS[1])==ARGV[1] then return redis.call('DEL',KEYS[1]) end return 0`, []string{fillKey(r.key)}, r.token).Err()
	r.cache.recordRedisResult(start, err)
}
