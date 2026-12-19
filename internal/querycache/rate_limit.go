package querycache

import (
	"context"
	"errors"
	"math"
	"time"
)

// QuotaKey represents one logical identity across a key rotation. Only
// Current can be mutated, even while instances use opposite primary keys.
type QuotaKey struct {
	Current  string
	Previous string
}

func (k QuotaKey) WithPrefix(prefix string) QuotaKey {
	if k.Previous != "" && k.Previous != k.Current {
		k.Previous = prefix + k.Previous
	} else {
		k.Previous = ""
	}
	k.Current = prefix + k.Current
	return k
}

func (c *Cache) quotaRedisKeys(prefix string, k QuotaKey) ([]string, bool) {
	active, valid := c.redisKey(prefix + k.Current)
	if !valid {
		return nil, false
	}
	if k.Previous == "" || k.Previous == k.Current {
		return []string{active}, true
	}
	previous, valid := c.redisKey(prefix + k.Previous)
	return []string{active, previous}, valid && previous != active
}

// RateLimitResult separates a known exhausted quota (!Allowed && !Unavailable)
// from a failed admission check. Backend is for internal diagnostics only.
type RateLimitResult struct {
	Allowed     bool
	Unavailable bool
	Remaining   int
	RetryAfter  time.Duration
	Backend     string
}

func unavailableRateLimit(window time.Duration) RateLimitResult {
	if window <= 0 {
		window = 5 * time.Second
	}
	return RateLimitResult{Unavailable: true, RetryAfter: min(window, 5*time.Second), Backend: "unavailable"}
}

// RateLimitError carries the decision through services with an error return.
// It never includes a key, caller identity or Redis error text.
type RateLimitError struct {
	Result RateLimitResult
}

func (e *RateLimitError) Error() string {
	if e.Result.Unavailable {
		return "rate limit unavailable"
	}
	return "rate limit exceeded"
}

const maxRateLimitMillis = math.MaxInt64 / int64(time.Millisecond)

// Anchor both counters to the same fixed window. A SET with an initial TTL
// also bounds the lifetime of the key if an ACL denies a later script command.
const rateLimitWindow = `
local window=tonumber(ARGV[1])
local previous,previousTTL=0,0
if KEYS[2] then
 local raw=redis.call('GET',KEYS[2])
 if raw then
  previous=tonumber(raw)
  previousTTL=redis.call('PTTL',KEYS[2])
  if not previous or previous<1 or previous~=math.floor(previous) or previousTTL<0 then
   return redis.error_reply('invalid previous quota')
  end
  window=math.min(window,math.max(1,previousTTL))
 end
end
redis.call('SET',KEYS[1],0,'PX',window,'NX')
local count=redis.call('INCR',KEYS[1])
local ttl=redis.call('PTTL',KEYS[1])
if count<1 or ttl<0 then return redis.error_reply('invalid active quota') end
count=count+previous
ttl=math.max(ttl,previousTTL)
`

// CheckRateLimit exercises a write, the actual limiter script and a readback
// in one atomic operation. A bounded, pre-expiring probe key is safe to share
// across samplers even if the ACL denies a later command in the script.
func (c *Cache) CheckRateLimit(ctx context.Context) error {
	if !c.Enabled() {
		return errors.New("redis disabled")
	}
	const probe = `redis.call('SET',KEYS[1],0,'PX',ARGV[1])
` + rateLimitWindow + `
redis.call('PEXPIRE',KEYS[1],ARGV[1])
return {tonumber(redis.call('GET',KEYS[1])),ttl}`
	const ttlMillis = 5000
	started := time.Now()
	result, err := c.redis.Eval(ctx, probe, []string{c.prefix + "health:rate-limit"}, ttlMillis).Int64Slice()
	if err == nil && (len(result) != 2 || result[0] != 1 || result[1] <= 0 || result[1] > ttlMillis) {
		err = errors.New("Redis rate limit probe failed readback")
	}
	c.recordRedisResult(started, err)
	return err
}
