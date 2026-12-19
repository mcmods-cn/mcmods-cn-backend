package querycache

import (
	"context"
	"errors"
	"github.com/redis/go-redis/v9"
	"math/rand/v2"
	"mcmods-cn-backend/internal/config"
	"time"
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
	return c.redis != nil && time.Now().UnixNano() >= c.queryRetryAt.Load()
}
func (c *Cache) pauseQueries(err error) {
	if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, redis.Nil) {
		c.queryRetryAt.Store(time.Now().Add(750*time.Millisecond + rand.N(250*time.Millisecond)).UnixNano())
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
func (c *Cache) SettingsVersion(ctx context.Context, load func(context.Context) (int64, error)) (int64, error) {
	v, err, _ := c.group.Do("\x00version:settings", func() (any, error) {
		if err := c.acquireLoad(ctx); err != nil {
			return nil, err
		}
		defer c.releaseLoad()
		return load(ctx)
	})
	version, _ := v.(int64)
	return version, err
}

// Read the value and remaining lifetime in the same Redis operation. On a
// cold key one replica gets a short head start. This marker is a hint, never
// a write lease or proof of authority. Its TTL also covers a dead loader.
// The bounded wait falls through to the local origin limiter on expiry.
const lookupAndReserve = `
local v = redis.call('GET', KEYS[1])
if v then return {1, v, redis.call('PTTL', KEYS[1])} end
if redis.call('SET', KEYS[2], '1', 'NX', 'PX', 300) then return {0} end
return {-1}`

func (c *Cache) sharedFill(ctx context.Context, key string, ttl time.Duration) ([]byte, bool, time.Duration) {
	keys := []string{key, c.prefix + "fill:" + key}
	for _, delay := range [...]time.Duration{0, 15 * time.Millisecond, 35 * time.Millisecond, 80 * time.Millisecond} {
		if delay > 0 {
			select {
			case <-ctx.Done():
				return nil, false, 0
			case <-time.After(delay):
			}
		}
		start := time.Now()
		data, err := c.redis.Eval(ctx, lookupAndReserve, keys).Slice()
		c.recordRedisResult(start, err)
		if err != nil {
			c.metrics.localFallbacks.Add(1)
			c.pauseQueries(err)
			return nil, false, 0
		}
		if len(data) == 3 {
			v, ok := data[1].(string)
			ms, _ := data[2].(int64)
			if ok && ms >= 0 {
				c.metrics.redisHits.Add(1)
				return []byte(v), true, min(ttl, time.Duration(ms)*time.Millisecond-time.Since(start))
			}
			break
		}
		if len(data) != 1 || data[0] != int64(-1) {
			break
		}
	}
	c.metrics.redisMisses.Add(1)
	return nil, false, 0
}
