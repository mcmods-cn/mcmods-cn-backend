package querycache

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"time"
)

// ThrottleLease permits a caller to release a failed attempt without deleting
// another caller's claim after expiry, eviction or concurrent replacement.
// Successful callers leave the reservation in place until its normal expiry.
type ThrottleLease struct {
	cache     *Cache
	key       string
	token     string
	sharedKey string
}

func (c *Cache) ClaimThrottleLease(ctx context.Context, key string, window time.Duration) (*ThrottleLease, bool, error) {
	return c.ClaimThrottleLeaseWithKeys(ctx, QuotaKey{Current: key}.WithBucket(key), window)
}

func (c *Cache) ClaimThrottleLeaseWithKeys(ctx context.Context, keys QuotaKey, window time.Duration) (*ThrottleLease, bool, error) {
	key := keys.Current
	if c == nil || key == "" || window <= 0 {
		return nil, false, &RateLimitError{Result: unavailableRateLimit(window)}
	}
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return nil, false, err
	}
	token := hex.EncodeToString(random[:])
	now := time.Now()
	lease := &ThrottleLease{cache: c, key: key, token: token}
	if redisKeys, valid := c.quotaRedisKeys("throttle:", keys); c.redis != nil && valid {
		lease.sharedKey = redisKeys[0]
		started := time.Now()
		var claimed bool
		var err error
		if len(redisKeys) == 1 {
			claimed, err = c.redis.SetNX(ctx, redisKeys[0], token, window).Result()
		} else {
			// Check the retiring key and reserve only the current key in one
			// script so opposite primaries cannot both accept the same content.
			claimed, err = c.redis.Eval(ctx, `
if redis.call('GET',KEYS[2]) then return 0 end
if redis.call('SET',KEYS[1],ARGV[1],'PX',ARGV[2],'NX') then return 1 end
return 0`, redisKeys, token, max(1, window.Milliseconds())).Bool()
		}
		c.recordRedisResult(started, err)
		if err == nil {
			if c.cfg.RateLimitFailClosed {
				if !claimed {
					return nil, false, nil
				}
				return lease, true, nil
			}
			c.mu.Lock()
			defer c.mu.Unlock()
			c.pruneClaimsLocked(now)
			if claimed {
				c.mirrorThrottleLocked(key, token, now.Add(window))
				return lease, true, nil
			}
			// Preserve an in-flight local owner's token when a duplicate request
			// observes the same shared reservation.
			if expiry, exists := c.claims[key]; !exists || !now.Before(expiry) {
				c.mirrorThrottleLocked(key, "", now.Add(window))
			}
			return nil, false, nil
		}
	}
	// Unlike sampled telemetry, a write reservation cannot be issued
	// independently on two replicas during a shared store outage.
	if c.cfg.RateLimitFailClosed {
		c.metrics.rateLimitFailClosed.Add(1)
		return nil, false, &RateLimitError{Result: unavailableRateLimit(window)}
	}
	c.metrics.localFallbacks.Add(1)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pruneClaimsLocked(now)
	if expiry, exists := c.claims[key]; exists && now.Before(expiry) {
		return nil, false, nil
	}
	if expiry, exists := c.claims[keys.Previous]; exists && now.Before(expiry) {
		return nil, false, nil
	}
	if now.Before(c.unmirroredUntil) {
		return nil, false, &RateLimitError{Result: unavailableRateLimit(c.unmirroredUntil.Sub(now))}
	}
	if !c.storeThrottleLeaseLocked(key, token, now.Add(window)) {
		var earliest time.Time
		for _, t := range c.claims {
			if earliest.IsZero() || t.Before(earliest) {
				earliest = t
			}
		}
		result := unavailableRateLimit(window)
		result.RetryAfter = earliest.Sub(now)
		return nil, false, &RateLimitError{Result: result}
	}
	return lease, true, nil
}

func (c *Cache) mirrorThrottleLocked(key, token string, expiry time.Time) {
	if !c.storeThrottleLeaseLocked(key, token, expiry) && expiry.After(c.unmirroredUntil) {
		c.unmirroredUntil = expiry
	}
}

func (c *Cache) storeThrottleLeaseLocked(key, token string, expiry time.Time) bool {
	if _, exists := c.claims[key]; !exists && len(c.claims) >= maxLocalClaims {
		return false
	}
	c.claims[key] = expiry
	c.claimOwners[key] = token
	return true
}

func (lease *ThrottleLease) Release(ctx context.Context) error {
	if lease == nil || lease.cache == nil {
		return nil
	}
	c := lease.cache
	c.mu.Lock()
	if c.claimOwners[lease.key] == lease.token {
		delete(c.claims, lease.key)
		delete(c.claimOwners, lease.key)
	}
	c.mu.Unlock()
	if key := lease.sharedKey; c.redis != nil && key != "" {
		started := time.Now()
		_, err := c.redis.Eval(ctx, `if redis.call('GET',KEYS[1])==ARGV[1] then return redis.call('DEL',KEYS[1]) end return 0`, []string{key}, lease.token).Result()
		c.recordRedisResult(started, err)
		return err
	}
	return nil
}
