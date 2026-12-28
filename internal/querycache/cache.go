package querycache

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"
	"mcmods-cn-backend/internal/flight"

	"mcmods-cn-backend/internal/config"
)

const (
	maxLocalEntries          = 512
	maxLocalValueBytes       = 256 << 10
	maxLocalBytes            = 8 << 20
	maxLocalClaims           = 4096
	maxLocalLimits           = 8192
	maxLocalPresenceEntries  = 4096
	maxSharedPresenceEntries = 50_000
)

type localEntry struct {
	value     []byte
	expiresAt time.Time
}

type localRealtimeLease struct {
	userID    int64
	sessionID string
	expiresAt time.Time
}

type RealtimeLease struct {
	cache     *Cache
	id        string
	userID    int64
	sessionID string
	ttl       time.Duration
	shared    bool
	released  atomic.Bool
}

// ID identifies this lease for the durable admission fence. It is random and
// contains neither a user ID nor an authentication credential.
func (lease *RealtimeLease) ID() string { return lease.id }

type unreadEntry struct {
	loadID        uint64
	notifications int64
	messages      int64
	epoch         int64
	expiresAt     time.Time
}

type chatPresenceEntry struct {
	conversationID int64
	expiresAt      time.Time
}

type Metrics struct {
	QueryCircuitOpens          uint64        `json:"queryCircuitOpens"`
	QueryCircuitCloses         uint64        `json:"queryCircuitCloses"`
	FillWaitHits               uint64        `json:"fillWaitHits"`
	FillContendedLoads         uint64        `json:"fillContendedLoads"`
	UnreadInvalidationFailures uint64        `json:"unreadInvalidationFailures"`
	Requests                   uint64        `json:"requests"`
	Hits                       uint64        `json:"hits"`
	Misses                     uint64        `json:"misses"`
	RedisHits                  uint64        `json:"redisHits"`
	RedisMisses                uint64        `json:"redisMisses"`
	CacheHitRate               float64       `json:"cacheHitRate"`
	RedisHitRate               float64       `json:"redisHitRate"`
	Errors                     uint64        `json:"errors"`
	Timeouts                   uint64        `json:"timeouts"`
	LocalFallbacks             uint64        `json:"localFallbacks"`
	PostgresLoads              uint64        `json:"postgresLoads"`
	RateLimitFalls             uint64        `json:"rateLimitFallbacks"`
	RateLimitFailClosed        uint64        `json:"rateLimitFailClosed"`
	PresenceWrites             uint64        `json:"presenceWrites"`
	UnreadRebuilds             uint64        `json:"unreadRebuilds"`
	UnreadCalibrations         uint64        `json:"unreadCalibrations"`
	UnreadDrifts               uint64        `json:"unreadDrifts"`
	AverageLatency             time.Duration `json:"averageLatency"`
	P95Latency                 time.Duration `json:"p95Latency"`
}

type metricCounters struct {
	opens, closes, waitHits, contended, unreadFailures               atomic.Uint64
	requests, hits, misses, errors, timeouts                         atomic.Uint64
	redisHits, redisMisses                                           atomic.Uint64
	localFallbacks, postgresLoads, rateLimitFallbacks                atomic.Uint64
	rateLimitFailClosed                                              atomic.Uint64
	presenceWrites, unreadRebuilds, unreadCalibrations, unreadDrifts atomic.Uint64
	latencyTotal                                                     atomic.Uint64
}

type Cache struct {
	redis                     redis.UniversalClient
	loads                     chan struct{}
	circuitMu                 sync.Mutex
	queryRetryAt              time.Time
	failures                  int
	probe                     bool
	cacheMu                   sync.Mutex
	revision                  uint64
	localBytes                int
	samples                   map[string]time.Time
	unmirroredUntil           time.Time
	presenceMu                sync.Mutex
	visitors, sessions, chats presenceIndex
	repairMu                  sync.Mutex
	dirty                     map[int64]uint64
	sequence                  uint64
	repairing, closed         bool
	stopRepair                chan struct{}
	repairs                   sync.WaitGroup
	unreadGroup               flight.Group
	cfg                       config.RedisConfig
	prefix                    string
	ttl                       time.Duration
	mu                        sync.Mutex
	local                     map[string]localEntry
	presence                  map[string]time.Time
	userPresence              map[int64]map[string]time.Time
	chatPresence              map[int64]chatPresenceEntry
	unread                    map[int64]unreadEntry
	unreadEpoch               int64
	unreadSampleCursor        int64
	unreadLoadID              uint64
	claims                    map[string]time.Time
	claimOwners               map[string]string
	limitMu                   sync.Mutex
	limits                    map[string]*localLimit
	limitExpirations          localLimitHeap
	realtimeLeases            map[string]localRealtimeLease
	group                     flight.Group
	metrics                   metricCounters
	latencyMu                 sync.Mutex
	latencies                 []time.Duration
	latencyIndex              int
}

func UserPermissionVersionKey(userID int64) string {
	return "authz:user-version:" + strconv.FormatInt(userID, 10)
}

func New(cfg config.RedisConfig) *Cache {
	c, err := NewChecked(cfg)
	if err != nil {
		panic(err)
	}
	return c
}

func NewChecked(cfg config.RedisConfig) (*Cache, error) {
	if cfg.LoadConcurrency <= 0 {
		cfg.LoadConcurrency = 8
	}
	basePrefix := strings.Trim(strings.TrimSpace(cfg.Prefix), ":")
	if basePrefix == "" {
		basePrefix = "mcmods"
	}
	namespace := strings.Trim(strings.TrimSpace(cfg.Namespace), ":")
	if namespace == "" {
		namespace = "development"
	}
	cache := &Cache{
		samples: make(map[string]time.Time), dirty: make(map[int64]uint64), stopRepair: make(chan struct{}), loads: make(chan struct{}, cfg.LoadConcurrency), cfg: cfg, prefix: basePrefix + ":" + namespace + ":", ttl: cfg.TTL,
		local: make(map[string]localEntry), presence: make(map[string]time.Time), userPresence: make(map[int64]map[string]time.Time),
		chatPresence: make(map[int64]chatPresenceEntry), unread: make(map[int64]unreadEntry), claims: make(map[string]time.Time),
		claimOwners: make(map[string]string),
		limits:      make(map[string]*localLimit), realtimeLeases: make(map[string]localRealtimeLease), latencies: make([]time.Duration, 256),
	}
	if cache.ttl <= 0 {
		cache.ttl = 2 * time.Minute
	}
	if cfg.Enabled {
		if cfg.Mode == "cluster" {
			// Version the cluster layout. Only the atomic families share a tag.
			if strings.ContainsAny(cache.prefix, "{}") {
				return nil, errors.New("Redis cluster prefix and namespace must not contain hash tags")
			}
			cache.prefix += "v2:"
		}
		client, err := redisClient(cfg)
		if err != nil {
			return nil, err
		}
		cache.redis = client
	}
	return cache, nil
}

func (c *Cache) Enabled() bool { return c != nil && c.redis != nil }

func (c *Cache) Config() config.RedisConfig {
	if c == nil {
		return config.RedisConfig{}
	}
	return c.cfg
}

func (c *Cache) Close() error {
	if c == nil {
		return nil
	}
	c.group.Close()
	c.unreadGroup.Close()
	if c.redis == nil {
		return nil
	}
	c.repairMu.Lock()
	if !c.closed {
		c.closed = true
		close(c.stopRepair)
	}
	c.repairMu.Unlock()
	c.repairs.Wait()
	return c.redis.Close()
}

func (c *Cache) Ping(ctx context.Context) error {
	if c == nil || c.redis == nil {
		return errors.New("redis disabled")
	}
	started := time.Now()
	err := c.redis.Ping(ctx).Err()
	c.recordRedisResult(started, err)
	return err
}

func (c *Cache) Metrics() Metrics {
	if c == nil {
		return Metrics{}
	}
	requests := c.metrics.requests.Load()
	result := Metrics{
		QueryCircuitOpens: c.metrics.opens.Load(), QueryCircuitCloses: c.metrics.closes.Load(), FillWaitHits: c.metrics.waitHits.Load(), FillContendedLoads: c.metrics.contended.Load(), UnreadInvalidationFailures: c.metrics.unreadFailures.Load(),
		Requests: requests, Hits: c.metrics.hits.Load(), Misses: c.metrics.misses.Load(),
		RedisHits: c.metrics.redisHits.Load(), RedisMisses: c.metrics.redisMisses.Load(),
		Errors: c.metrics.errors.Load(), Timeouts: c.metrics.timeouts.Load(),
		LocalFallbacks: c.metrics.localFallbacks.Load(), PostgresLoads: c.metrics.postgresLoads.Load(),
		RateLimitFalls: c.metrics.rateLimitFallbacks.Load(), PresenceWrites: c.metrics.presenceWrites.Load(),
		RateLimitFailClosed: c.metrics.rateLimitFailClosed.Load(),
		UnreadRebuilds:      c.metrics.unreadRebuilds.Load(),
		UnreadCalibrations:  c.metrics.unreadCalibrations.Load(), UnreadDrifts: c.metrics.unreadDrifts.Load(),
	}
	if decisions := result.Hits + result.Misses; decisions > 0 {
		result.CacheHitRate = float64(result.Hits) / float64(decisions)
	}
	if redisDecisions := result.RedisHits + result.RedisMisses; redisDecisions > 0 {
		result.RedisHitRate = float64(result.RedisHits) / float64(redisDecisions)
	}
	if requests > 0 {
		result.AverageLatency = time.Duration(c.metrics.latencyTotal.Load() / requests)
	}
	c.latencyMu.Lock()
	values := make([]time.Duration, 0, len(c.latencies))
	for _, value := range c.latencies {
		if value > 0 {
			values = append(values, value)
		}
	}
	c.latencyMu.Unlock()
	if len(values) > 0 {
		sort.Slice(values, func(i, j int) bool { return values[i] < values[j] })
		result.P95Latency = values[(len(values)-1)*95/100]
	}
	return result
}

func (c *Cache) recordRedisResult(started time.Time, err error) {
	if c == nil {
		return
	}
	elapsed := time.Since(started)
	c.metrics.requests.Add(1)
	c.metrics.latencyTotal.Add(uint64(elapsed))
	c.latencyMu.Lock()
	c.latencies[c.latencyIndex%len(c.latencies)] = elapsed
	c.latencyIndex++
	c.latencyMu.Unlock()
	if errors.Is(err, redis.Nil) {
		return
	}
	if err != nil {
		c.metrics.errors.Add(1)
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) || errors.Is(err, redis.ErrClosed) {
			c.metrics.timeouts.Add(1)
		}
	}
}

func (c *Cache) redisKey(key string) (string, bool) {
	key = strings.TrimSpace(key)
	if key == "" || len(key) > 512 || strings.ContainsRune(key, 0) {
		return "", false
	}
	if c.cfg.Mode == "cluster" {
		family, _, _ := strings.Cut(key, ":")
		switch family {
		case "unread", "realtime", "presence":
			return c.prefix + "{" + family + "}:" + key, true
		default:
			return c.bucketKey(key, key), true
		}
	}
	return c.prefix + key, true
}

func (c *Cache) bucketKey(key, identity string) string {
	return fmt.Sprintf("%s{%04x}:%s", c.prefix, crc32.ChecksumIEEE([]byte(c.prefix+identity))%4096, key)
}

// ConsumeRateLimit atomically consumes one slot from a bounded fixed window.
// Redis keeps the decision shared between replicas. A bounded local counter is
// used for single-process development. Multi-replica deployments set
// RateLimitFailClosed, which rejects requests during a Redis outage rather than
// multiplying the quota by the number of replicas. Callers can include Backend
// in internal diagnostics without exposing it to clients.
func (c *Cache) ConsumeRateLimit(ctx context.Context, key string, limit int, window time.Duration) RateLimitResult {
	return c.ConsumeRateLimitPolicy(ctx, key, limit, limit, window)
}

// ConsumeRateLimitPolicy uses a deliberately smaller localFallbackLimit for
// single-replica deployments when shared Redis state is unavailable. A cache
// configured with RateLimitFailClosed never enters that local branch.
func (c *Cache) ConsumeRateLimitPolicy(ctx context.Context, key string, redisLimit, localFallbackLimit int, window time.Duration) RateLimitResult {
	return c.ConsumeRateLimitPolicyWithKeys(ctx, QuotaKey{Current: key}.WithBucket(key), redisLimit, localFallbackLimit, window)
}

// ConsumeRateLimitPolicyWithKeys reads both active windows atomically during
// rotation. Switching the signing key cannot replenish the remaining quota.
func (c *Cache) ConsumeRateLimitPolicyWithKeys(ctx context.Context, key QuotaKey, redisLimit, localFallbackLimit int, window time.Duration) RateLimitResult {
	return c.ConsumeRateWindows(ctx, []RateWindow{{key, redisLimit, localFallbackLimit, window}})[0]
}

type RateWindow struct {
	Key               QuotaKey
	Limit, LocalLimit int
	Window            time.Duration
}

// Charge every applicable dimension for each attempt, even on rejection.
// Redis Cluster pipelines group commands by node. Each command keeps the
// rotation pair atomic and uses the same slot validation as a single check.
func (c *Cache) ConsumeRateWindows(ctx context.Context, checks []RateWindow) []RateLimitResult {
	results := make([]RateLimitResult, len(checks))
	for offset := 0; offset < len(checks); offset += 16 {
		batch := checks[offset:min(offset+16, len(checks))]
		var pipe redis.Pipeliner
		if c != nil && c.redis != nil {
			pipe = c.redis.Pipeline()
		}
		var commands [16]*redis.Cmd
		started := time.Now()
		for i, check := range batch {
			key, window, limit := check.Key, check.Window, check.Limit
			if c == nil || key.Current == "" {
				results[offset+i] = unavailableRateLimit(window)
				continue
			}
			if limit <= 0 || window <= 0 {
				results[offset+i] = RateLimitResult{Allowed: true, Remaining: max(limit-1, 0), Backend: "disabled"}
				continue
			}
			if !c.cfg.RateLimitFailClosed {
				local := check.LocalLimit
				if local <= 0 || local > limit {
					local = limit
				}
				results[offset+i] = c.consumeLocalRateLimitWithKeys(key, local, window)
			}
			if keys, valid := c.quotaRedisKeys("limit:", key); pipe != nil && valid {
				commands[i] = pipe.Eval(ctx, rateLimitWindow+"return {count,ttl}", keys, max(1, window.Milliseconds()))
			}
		}
		if pipe != nil {
			_, _ = pipe.Exec(ctx)
		}
		for i, check := range batch {
			if c != nil && check.Key.Current != "" && check.Limit > 0 && check.Window > 0 {
				results[offset+i] = c.windowResult(commands[i], started, check.Limit, check.Window, results[offset+i])
			}
		}
	}
	return results
}

func (c *Cache) windowResult(cmd *redis.Cmd, started time.Time, redisLimit int, window time.Duration, localResult RateLimitResult) RateLimitResult {
	if cmd != nil {
		result, err := cmd.Int64Slice()
		// A missing expiry or corrupt counter cannot establish a known quota.
		if err == nil && (len(result) != 2 || result[0] < 1 || result[1] < 0 || result[1] > maxRateLimitMillis) {
			err = errors.New("invalid Redis rate limit window")
		}
		c.recordRedisResult(started, err)
		if err == nil {
			count := result[0]
			retry := time.Duration(max(result[1], 1)) * time.Millisecond
			return RateLimitResult{
				Allowed: count <= int64(redisLimit), Remaining: int(max(int64(redisLimit)-count, 0)), RetryAfter: retry, Backend: "redis",
			}
		}
	}
	if c.cfg.RateLimitFailClosed {
		c.metrics.rateLimitFailClosed.Add(1)
		return unavailableRateLimit(window)
	}
	c.metrics.localFallbacks.Add(1)
	c.metrics.rateLimitFallbacks.Add(1)
	return localResult
}

func (c *Cache) ConsumeLocalRateLimit(key string, limit int, window time.Duration) RateLimitResult {
	if c == nil || c.cfg.RateLimitFailClosed || key == "" {
		return unavailableRateLimit(window)
	}
	c.metrics.localFallbacks.Add(1)
	c.metrics.rateLimitFallbacks.Add(1)
	return c.consumeLocalRateLimit(key, limit, window)
}

// ClaimThrottle returns true once per key and window. Redis SET NX gives all
// application replicas the same decision; the bounded local map is the
// single-process implementation and the fallback when Redis is unavailable.
func (c *Cache) ClaimThrottle(ctx context.Context, key string, window time.Duration) bool {
	if c == nil || key == "" || window <= 0 {
		return true
	}
	now := time.Now()
	if redisKey, valid := c.redisKey("throttle:" + key); c.redis != nil && valid {
		started := time.Now()
		claimed, err := c.redis.SetNX(ctx, redisKey, "1", window).Result()
		c.recordRedisResult(started, err)
		if err == nil {
			c.recordLocalClaim(key, now.Add(window), now)
			return claimed
		}
	}
	c.metrics.localFallbacks.Add(1)
	c.mu.Lock()
	defer c.mu.Unlock()
	if expiresAt, exists := c.samples[key]; exists && now.Before(expiresAt) {
		return false
	}
	c.pruneSamplesLocked(now)
	if len(c.samples) >= maxLocalClaims {
		for existingKey := range c.samples {
			delete(c.samples, existingKey)

			break
		}
	}
	c.samples[key] = now.Add(window)

	return true
}

func (c *Cache) recordLocalClaim(key string, expiresAt, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pruneSamplesLocked(now)
	if len(c.samples) >= maxLocalClaims {
		for existingKey := range c.samples {
			delete(c.samples, existingKey)

			break
		}
	}
	c.samples[key] = expiresAt

}

func (c *Cache) pruneSamplesLocked(now time.Time) {
	if len(c.samples) < maxLocalClaims {
		return
	}
	for k, t := range c.samples {
		if !now.Before(t) {
			delete(c.samples, k)
		}
	}
}

func (c *Cache) pruneClaimsLocked(now time.Time) {
	for key, expiresAt := range c.claims {
		if !now.Before(expiresAt) {
			delete(c.claims, key)
			delete(c.claimOwners, key)
		}
	}
}

// All replicas use the Redis clock for lease scores and expiry comparisons.
const realtimeLeaseClock = `
local clock = redis.call('TIME')
local now = tonumber(clock[1]) * 1000 + math.floor(tonumber(clock[2]) / 1000)
local ttl = tonumber(ARGV[1])
`

// AcquireRealtimeLease atomically applies deployment-wide total, user and
// session connection budgets. Validated multi-instance configurations require
// Redis; optional single-instance caching may use the bounded local lease table.
// The HTTP server also applies its durable database admission fence.
func (c *Cache) AcquireRealtimeLease(ctx context.Context, userID int64, sessionID string, totalLimit, userLimit, sessionLimit int, ttl time.Duration) (*RealtimeLease, RateLimitResult) {
	sessionID = strings.TrimSpace(sessionID)
	if c == nil || userID <= 0 || sessionID == "" || len(sessionID) > 128 || totalLimit <= 0 || userLimit <= 0 || sessionLimit <= 0 || ttl <= 0 {
		return nil, unavailableRateLimit(ttl)
	}
	id, err := newRealtimeLeaseID()
	if err != nil {
		return nil, unavailableRateLimit(ttl)
	}
	lease := &RealtimeLease{cache: c, id: id, userID: userID, sessionID: sessionID, ttl: ttl}
	if allKey, allOK := c.redisKey("realtime:leases:all"); c.redis != nil && allOK {
		userKey, userOK := c.redisKey("realtime:leases:user:" + strconv.FormatInt(userID, 10))
		sessionKey, sessionOK := c.redisKey("realtime:leases:session:" + sessionID)
		if userOK && sessionOK {
			started := time.Now()
			allowed, err := c.redis.Eval(ctx, realtimeLeaseClock+`
for _,key in ipairs(KEYS) do redis.call('ZREMRANGEBYSCORE',key,'-inf',now) end
for index,key in ipairs(KEYS) do
 if redis.call('ZCARD',key)>=tonumber(ARGV[2+index]) then return -index end
end
for _,key in ipairs(KEYS) do
 redis.call('ZADD',key,now+ttl,ARGV[2])
 redis.call('PEXPIRE',key,ttl*2)
end
return 1
`, []string{allKey, userKey, sessionKey}, max(ttl.Milliseconds(), int64(1)), lease.id, totalLimit, userLimit, sessionLimit).Int()
			if err == nil && (allowed < -3 || allowed >= 0 && allowed != 1) {
				err = errors.New("invalid Redis realtime admission result")
			}
			c.recordRedisResult(started, err)
			// A canceled admission may have executed on Redis before the client lost
			// the reply. Reclaim only this random ID, never another connection.
			if err != nil && ctx.Err() != nil {
				lease.shared = true
				lease.Release(context.WithoutCancel(ctx))
				return nil, unavailableRateLimit(ttl)
			}
			if err == nil {
				if allowed != 1 {
					return nil, RateLimitResult{RetryAfter: 30 * time.Second, Backend: "redis", Scope: [...]string{"", "global", "user", "session"}[-allowed]}
				}
				lease.shared = true
				return lease, RateLimitResult{Allowed: true, Backend: "redis"}
			}
		}
	}
	if c.cfg.Required || c.cfg.RateLimitFailClosed {
		c.metrics.rateLimitFailClosed.Add(1)
		return nil, unavailableRateLimit(ttl)
	}
	local, scope := c.acquireLocalRealtimeLease(lease, totalLimit, userLimit, sessionLimit)
	return local, RateLimitResult{Allowed: local != nil, RetryAfter: 30 * time.Second, Backend: "local", Scope: scope}
}

func (c *Cache) acquireLocalRealtimeLease(lease *RealtimeLease, totalLimit, userLimit, sessionLimit int) (*RealtimeLease, string) {
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	for id, existing := range c.realtimeLeases {
		if !now.Before(existing.expiresAt) {
			delete(c.realtimeLeases, id)
		}
	}
	if len(c.realtimeLeases) >= totalLimit {
		return nil, "global"
	}
	userCount, sessionCount := 0, 0
	for _, existing := range c.realtimeLeases {
		if existing.userID == lease.userID {
			userCount++
		}
		if existing.sessionID == lease.sessionID {
			sessionCount++
		}
	}
	if userCount >= userLimit {
		return nil, "user"
	}
	if sessionCount >= sessionLimit {
		return nil, "session"
	}
	c.realtimeLeases[lease.id] = localRealtimeLease{userID: lease.userID, sessionID: lease.sessionID, expiresAt: now.Add(lease.ttl)}
	return lease, ""
}

func (lease *RealtimeLease) Refresh(ctx context.Context) bool {
	if lease == nil || lease.cache == nil || lease.released.Load() {
		return false
	}
	if lease.shared {
		allKey, allOK := lease.cache.redisKey("realtime:leases:all")
		userKey, userOK := lease.cache.redisKey("realtime:leases:user:" + strconv.FormatInt(lease.userID, 10))
		sessionKey, sessionOK := lease.cache.redisKey("realtime:leases:session:" + lease.sessionID)
		if !allOK || !userOK || !sessionOK || lease.cache.redis == nil {
			return false
		}
		started := time.Now()
		refreshed, err := lease.cache.redis.Eval(ctx, realtimeLeaseClock+`
for _,key in ipairs(KEYS) do
 local score = redis.call('ZSCORE',key,ARGV[2])
 if not score or tonumber(score)<=now then return 0 end
end
for _,key in ipairs(KEYS) do
 redis.call('ZADD',key,'XX',now+ttl,ARGV[2])
 redis.call('PEXPIRE',key,ttl*2)
end
return 1
`, []string{allKey, userKey, sessionKey}, max(lease.ttl.Milliseconds(), int64(1)), lease.id).Int()
		lease.cache.recordRedisResult(started, err)
		return err == nil && refreshed == 1
	}
	now := time.Now()
	lease.cache.mu.Lock()
	defer lease.cache.mu.Unlock()
	existing, ok := lease.cache.realtimeLeases[lease.id]
	if !ok || !now.Before(existing.expiresAt) {
		lease.released.Store(true)
		delete(lease.cache.realtimeLeases, lease.id)
		return false
	}
	existing.expiresAt = now.Add(lease.ttl)
	lease.cache.realtimeLeases[lease.id] = existing
	return true
}

func (lease *RealtimeLease) Release(ctx context.Context) {
	if lease == nil || lease.cache == nil || lease.released.Load() {
		return
	}
	if lease.shared && lease.cache.redis != nil {
		allKey, allOK := lease.cache.redisKey("realtime:leases:all")
		userKey, userOK := lease.cache.redisKey("realtime:leases:user:" + strconv.FormatInt(lease.userID, 10))
		sessionKey, sessionOK := lease.cache.redisKey("realtime:leases:session:" + lease.sessionID)
		if allOK && userOK && sessionOK {
			// Validate all types before the first mutation (Lua has no rollback).
			const release = `for _,k in ipairs(KEYS) do redis.call('ZSCORE',k,ARGV[1]) end
 for _,k in ipairs(KEYS) do redis.call('ZREM',k,ARGV[1]) end
 return 1`
			work, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			for range 2 {
				started := time.Now()
				err := lease.cache.redis.Eval(work, release, []string{allKey, userKey, sessionKey}, lease.id).Err()
				lease.cache.recordRedisResult(started, err)
				if err == nil {
					lease.released.Store(true)
					break
				}
				if work.Err() != nil {
					break
				}
			}
		}
		return
	}
	lease.cache.mu.Lock()
	lease.released.Store(true)
	delete(lease.cache.realtimeLeases, lease.id)
	lease.cache.mu.Unlock()
}

func newRealtimeLeaseID() (string, error) {
	var random [16]byte
	if _, err := io.ReadFull(rand.Reader, random[:]); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", random[:]), nil
}

// TouchPresence records an opaque visitor fingerprint in the short-lived
// online set. Redis provides a shared view across replicas; the bounded local
// set is both the single-process implementation and a graceful Redis fallback.
func (c *Cache) TouchPresence(ctx context.Context, visitor string, now time.Time) {
	if c == nil || visitor == "" {
		return
	}
	c.presenceMu.Lock()
	c.visitors.touch(presenceKey{token: visitor}, now, now.Add(-5*time.Minute), c.dropVisitor)
	c.presence[visitor] = now
	c.presenceMu.Unlock()
	if c.redis == nil {
		return
	}
	key, _ := c.redisKey("presence:online")
	started := time.Now()
	err := c.redis.Eval(ctx, `
redis.call('ZADD',KEYS[1],ARGV[1],ARGV[2])
redis.call('ZREMRANGEBYSCORE',KEYS[1],'-inf',ARGV[3])
local count=redis.call('ZCARD',KEYS[1])
local maximum=tonumber(ARGV[4])
if count>maximum then redis.call('ZREMRANGEBYRANK',KEYS[1],0,count-maximum-1) end
redis.call('EXPIRE',KEYS[1],ARGV[5])
return 1
`, []string{key}, now.Unix(), visitor, now.Add(-5*time.Minute).Unix(), maxSharedPresenceEntries, int64((10*time.Minute)/time.Second)).Err()
	c.recordRedisResult(started, err)
	c.metrics.presenceWrites.Add(1)
}

// OnlinePresenceCount returns visitors active during the preceding five
// minutes. Redis failures fall back to the local process without failing the
// administration dashboard.
func (c *Cache) OnlinePresenceCount(ctx context.Context, now time.Time) int64 {
	if c == nil {
		return 0
	}
	cutoff := now.Add(-5 * time.Minute)
	if c.redis != nil {
		key, _ := c.redisKey("presence:online")
		pipeline := c.redis.Pipeline()
		pipeline.ZRemRangeByScore(ctx, key, "-inf", formatUnix(cutoff.Unix()))
		count := pipeline.ZCount(ctx, key, formatUnix(cutoff.Unix()), "+inf")
		if _, err := pipeline.Exec(ctx); err == nil {
			return count.Val()
		}
	}
	c.presenceMu.Lock()
	defer c.presenceMu.Unlock()
	c.visitors.prune(cutoff, maxLocalPresenceEntries, c.dropVisitor)
	return int64(len(c.presence))
}

func formatUnix(value int64) string {
	return strconv.FormatInt(value, 10)
}

func (c *Cache) GetOrLoad(ctx context.Context, key string, loader func(context.Context) ([]byte, error)) ([]byte, error) {
	return c.GetOrLoadTTL(ctx, key, c.ttl, loader)
}

func (c *Cache) GetOrLoadTTL(ctx context.Context, key string, ttl time.Duration, loader func(context.Context) ([]byte, error)) ([]byte, error) {
	return c.GetOrLoadCacheableTTL(ctx, key, ttl, func(ctx context.Context) ([]byte, bool, error) {
		value, err := loader(ctx)
		return value, true, err
	})
}

// GetOrLoadCacheableTTL shares a concurrent load. The loader may return a
// result valid for that lookup only, which never enters the local or Redis cache.
func (c *Cache) GetOrLoadCacheableTTL(ctx context.Context, key string, ttl time.Duration, loader func(context.Context) ([]byte, bool, error)) ([]byte, error) {
	if ttl <= 0 {
		ttl = c.ttl
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	// Shared mutable keys must be validated at the shared store on every
	// lookup. A replica-local TTL cannot establish absence of a peer delete.
	if c.redis == nil {
		if value, ok := c.getLocal(key); ok {
			c.metrics.hits.Add(1)
			return value, nil
		}
	}
	c.cacheMu.Lock()
	revision := c.revision
	c.cacheMu.Unlock()
	ttl = jitterTTL(ttl)
	type lookupOnly []byte
	ranLoader := false
	flight := strconv.FormatUint(revision, 10) + ":" + key
	loaded, err := coalesce(ctx, &c.group, flight, func(ctx context.Context) (any, error) {
		ranLoader = true
		var reservation *fillReservation
		if c.redis == nil {
			if value, ok := c.getLocal(key); ok {
				return value, nil
			}
		} else if k, valid := c.redisKey(key); valid && c.canQueryRedis() {
			value, hit, r := c.sharedFill(ctx, k)
			if hit {
				c.metrics.hits.Add(1)
				return value, nil
			}
			reservation = r
			if r != nil {
				defer r.release()
			}
		}
		c.metrics.misses.Add(1)
		if err := c.acquireLoad(ctx); err != nil {
			return nil, err
		}
		defer c.releaseLoad()
		c.metrics.postgresLoads.Add(1)
		value, cacheable, err := loader(ctx)
		if err != nil {
			return nil, err
		}
		if !cacheable {
			return lookupOnly(value), nil
		}
		if c.redis == nil {
			if !c.storeLocal(key, value, ttl, revision, true) {
				return lookupOnly(value), nil
			}
		} else if reservation != nil && !reservation.commit(ctx, value, ttl) && !immutableKey(key) {
			return lookupOnly(value), nil
		}
		return value, nil
	})
	if err != nil {
		return nil, err
	}
	if _, private := loaded.(lookupOnly); private && ranLoader {
		return []byte(loaded.(lookupOnly)), nil
	}
	if value, ok := loaded.([]byte); ok {
		if ranLoader || c.redis == nil || immutableKey(key) {
			return bytes.Clone(value), nil
		}
		// A late joiner may have arrived after a peer's invalidation.
		// Batch waiters that could have crossed an invalidation. Close
		// admission to the batch before reading Redis or SQL. No caller
		// arriving after that read starts can inherit a stale result.
		next := "\x00recheck:" + flight
		leader := false
		checked, e := coalesce(ctx, &c.group, next, func(work context.Context) (any, error) {
			leader = true
			select {
			case <-work.Done():
				return nil, work.Err()
			case <-time.After(2 * time.Millisecond):
			}
			c.group.Forget(next)
			if c.canQueryRedis() {
				if current, hit := c.Get(work, key); hit {
					return current, nil
				}
			}
			if err := c.acquireLoad(work); err != nil {
				return nil, err
			}
			defer c.releaseLoad()
			c.metrics.postgresLoads.Add(1)
			fresh, share, err := loader(work)
			if !share {
				return lookupOnly(fresh), err
			}
			return fresh, err
		})
		if e != nil {
			return nil, e
		}
		if fresh, ok := checked.([]byte); ok {
			return bytes.Clone(fresh), nil
		}
		if leader {
			return []byte(checked.(lookupOnly)), nil
		}
	}
	if err := c.acquireLoad(ctx); err != nil {
		return nil, err
	}
	defer c.releaseLoad()
	c.metrics.postgresLoads.Add(1)
	fresh, _, err := loader(ctx)
	return fresh, err
}

// PublishSecurityVersion updates the compatibility hint for a committed change.
// PostgreSQL remains authoritative if a hint is absent, evicted, or unreachable.
// Compare decimal strings since Redis Lua numbers cannot represent every bigint.
func (c *Cache) PublishSecurityVersion(ctx context.Context, key string, version int64, ttl time.Duration) error {
	if c == nil || c.redis == nil || version <= 0 || ttl <= 0 {
		return errors.New("invalid security version publication")
	}
	redisKey, ok := c.redisKey(key)
	if !ok {
		return errors.New("invalid security version key")
	}
	value := strconv.FormatInt(version, 10)
	started := time.Now()
	err := c.redis.Eval(ctx, `
        local old = redis.call('GET', KEYS[1])
        local new = ARGV[1]
        if old and old:match('^[1-9][0-9]*$') and
          (#old < 19 or (#old == 19 and old <= '9223372036854775807')) and
          (#old > #new or (#old == #new and old > new)) then
            return 0
        end
        redis.call('SET', KEYS[1], new, 'PX', ARGV[2])
        return 1`, []string{redisKey}, value, ttl.Milliseconds()).Err()
	c.recordRedisResult(started, err)
	return err
}

// SetShared updates an exact Redis value without creating a process-local copy.
func (c *Cache) SetShared(ctx context.Context, key string, value []byte, ttl time.Duration) bool {
	if c == nil || c.redis == nil {
		return false
	}
	if ttl <= 0 {
		ttl = c.ttl
	}
	redisKey, valid := c.redisKey(key)
	if !valid {
		return false
	}
	return c.replaceShared(ctx, redisKey, value, ttl)
}

func (c *Cache) Get(ctx context.Context, key string) ([]byte, bool) {
	return c.get(ctx, key, true)
}

// HasMarker checks the shared marker without renewing its remaining lifetime
// in a receiving process. A writer may reuse its own entry until its exact TTL.
func (c *Cache) HasMarker(ctx context.Context, key string) bool {
	_, found := c.get(ctx, key, false)
	return found
}

func (c *Cache) get(ctx context.Context, key string, warmLocal bool) ([]byte, bool) {
	if c == nil {
		return nil, false
	}
	if value, ok := c.getLocal(key); ok && (c.redis == nil || !warmLocal) {
		c.metrics.hits.Add(1)
		return value, true
	}
	redisKey, valid := c.redisKey(key)
	if c.redis == nil || !valid {
		c.metrics.misses.Add(1)
		return nil, false
	}
	started := time.Now()
	value, err := c.redis.Get(ctx, redisKey).Bytes()
	c.recordRedisResult(started, err)
	if err != nil {
		if errors.Is(err, redis.Nil) {
			c.metrics.redisMisses.Add(1)
		}
		c.metrics.misses.Add(1)
		if !errors.Is(err, redis.Nil) {
			c.metrics.localFallbacks.Add(1)
		}
		return nil, false
	}
	c.metrics.redisHits.Add(1)
	c.metrics.hits.Add(1)

	return value, true
}

func (c *Cache) Set(ctx context.Context, key string, value []byte, ttl time.Duration) bool {
	if c == nil {
		return false
	}
	if ttl <= 0 {
		ttl = c.ttl
	}
	c.setLocalTTL(key, value, ttl)
	redisKey, valid := c.redisKey(key)
	if c.redis == nil || !valid {
		c.metrics.localFallbacks.Add(1)
		return false
	}
	return c.replaceShared(ctx, redisKey, value, ttl)
}

func (c *Cache) Delete(ctx context.Context, keys ...string) {
	_ = c.DeleteShared(ctx, keys...)
}

// An explicit write supersedes any loader that observed an earlier miss.
func (c *Cache) replaceShared(ctx context.Context, key string, value []byte, ttl time.Duration) bool {
	started := time.Now()
	err := c.redis.Eval(ctx, `redis.call('SET',KEYS[1],ARGV[1],'PX',ARGV[2])
		return redis.call('DEL',KEYS[2])`, []string{key, fillKey(key)}, value, max(1, ttl.Milliseconds())).Err()
	c.recordRedisResult(started, err)
	return err == nil
}

// DeleteShared removes exact coordination keys from both the local map and
// Redis and reports whether the cross-instance invalidation reached Redis.
// Callers that mutate authorization facts must not silently discard this
// result after their database transaction commits.
func (c *Cache) DeleteShared(ctx context.Context, keys ...string) error {
	if c == nil || len(keys) == 0 {
		return nil
	}
	c.cacheMu.Lock()
	c.revision++
	for _, k := range keys {
		c.removeLocalLocked(k)
	}
	c.cacheMu.Unlock()
	if c.redis == nil {
		return nil
	}
	var targets []string
	for _, key := range keys {
		k, valid := c.redisKey(key)
		if !valid {
			return fmt.Errorf("invalid shared cache key %q", key)
		}
		targets = append(targets, k, fillKey(k))
	}
	started := time.Now()
	err := c.deleteGroups(ctx, targets)
	c.recordRedisResult(started, err)
	return err
}

func (c *Cache) deleteGroups(ctx context.Context, keys []string) error {
	if c.cfg.Mode != "cluster" {
		return c.redis.Del(ctx, keys...).Err()
	}
	groups := make(map[string][]string)
	for _, key := range keys {
		tag, _, _ := strings.Cut(key, "}")
		groups[tag] = append(groups[tag], key)
	}
	pipe := c.redis.Pipeline()
	for _, batch := range groups {
		pipe.Del(ctx, batch...)
	}
	_, err := pipe.Exec(ctx)
	return err
}

func (c *Cache) InvalidatePrefix(ctx context.Context, prefix string) {
	c.cacheMu.Lock()
	c.revision++
	for key := range c.local {
		if len(key) >= len(prefix) && key[:len(prefix)] == prefix {
			c.removeLocalLocked(key)
		}
	}
	c.cacheMu.Unlock()
	if c.redis == nil {
		return
	}
	scan := func(ctx context.Context, node *redis.Client) error {
		var cursor uint64
		literal := c.prefix
		if c.cfg.Mode != "cluster" {
			literal += prefix
		}
		pattern := strings.NewReplacer("\\", "\\\\", "*", "\\*", "?", "\\?", "[", "\\[").Replace(literal) + "*"
		for {
			keys, next, err := node.Scan(ctx, cursor, pattern, 100).Result()
			if err != nil {
				return err
			}
			if c.cfg.Mode == "cluster" {
				matched := keys[:0]
				for _, k := range keys {
					_, logical, tagged := strings.Cut(strings.TrimPrefix(k, c.prefix), "}:")
					if tagged && strings.HasPrefix(logical, prefix) || !tagged && strings.HasPrefix(strings.TrimPrefix(k, c.prefix), prefix) {
						matched = append(matched, k)
					}
				}
				keys = matched
			}
			if len(keys) > 0 {
				// A reservation may turn into a value between SCAN and DEL.
				pairs := make([]string, 0, 2*len(keys))
				for _, k := range keys {
					k = strings.TrimSuffix(k, "\x00fill")
					pairs = append(pairs, k, fillKey(k))
				}
				if err = c.deleteGroups(ctx, pairs); err != nil {
					return err
				}
			}
			if next == 0 {
				return nil
			}
			cursor = next
		}
	}
	started := time.Now()
	var err error
	switch client := c.redis.(type) {
	case *redis.ClusterClient:
		err = client.ForEachMaster(ctx, scan)
	case *redis.Client:
		err = scan(ctx, client)
	}
	c.recordRedisResult(started, err)
}

func (c *Cache) removeLocalLocked(key string) {
	c.localBytes -= len(c.local[key].value)
	delete(c.local, key)
}

func (c *Cache) getLocal(key string) ([]byte, bool) {
	c.cacheMu.Lock()
	entry, ok := c.local[key]
	if ok && !time.Now().Before(entry.expiresAt) {
		c.removeLocalLocked(key)
		ok = false
	}
	c.cacheMu.Unlock()
	if !ok {
		return nil, false
	}
	return bytes.Clone(entry.value), true
}

func (c *Cache) setLocalTTL(key string, value []byte, ttl time.Duration) {
	c.storeLocal(key, value, ttl, 0, false)
}

func (c *Cache) storeLocal(key string, value []byte, ttl time.Duration, revision uint64, check bool) bool {
	fits := len(value) <= maxLocalValueBytes && len(key) <= 512
	if fits {
		value = bytes.Clone(value)
	}
	c.cacheMu.Lock()
	defer c.cacheMu.Unlock()
	if !check && c.redis == nil {
		c.revision++
	}
	if check && revision != c.revision {
		return false
	}
	c.removeLocalLocked(key)
	if !fits {
		return true
	}
	for len(c.local) >= maxLocalEntries || c.localBytes+len(value) > maxLocalBytes {
		for k := range c.local {
			c.removeLocalLocked(k)
			break
		}
	}
	c.localBytes += len(value)
	c.local[key] = localEntry{value: value, expiresAt: time.Now().Add(ttl)}
	return true
}

// Only keys containing an authoritative generation may share a cacheable
// origin result after a failed shared write. Lookup-only values never share.
func immutableKey(key string) bool {
	return strings.HasPrefix(key, "public-source:v1:") && strings.Contains(key, ":dataset:") ||
		strings.HasPrefix(key, "export-document:v12:") || strings.HasPrefix(key, "export-locale-bundle:v3:") ||
		strings.HasPrefix(key, "user-card:metrics:v2:") || strings.HasPrefix(key, "anti-abuse:bot-rules:v2:")
}
