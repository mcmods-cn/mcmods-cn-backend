package querycache

import (
	"container/heap"
	"time"
)

type localLimit struct {
	key       string
	count     int
	expiresAt time.Time
}

// Each fixed window has one entry shared by the lookup map and the expiry heap.
type localLimitHeap []*localLimit

func (h localLimitHeap) Len() int           { return len(h) }
func (h localLimitHeap) Less(i, j int) bool { return h[i].expiresAt.Before(h[j].expiresAt) }
func (h localLimitHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *localLimitHeap) Push(x any)        { *h = append(*h, x.(*localLimit)) }
func (h *localLimitHeap) Pop() any {
	old := *h
	last := len(old) - 1
	entry := old[last]
	old[last] = nil
	*h = old[:last]
	return entry
}

func (c *Cache) consumeLocalRateLimit(key string, limit int, window time.Duration) RateLimitResult {
	return c.consumeLocalRateLimitWithKeys(QuotaKey{Current: key}, limit, window)
}

func (c *Cache) consumeLocalRateLimitWithKeys(key QuotaKey, limit int, window time.Duration) RateLimitResult {
	c.limitMu.Lock()
	defer c.limitMu.Unlock()
	now := time.Now()
	for len(c.limitExpirations) > 0 && !now.Before(c.limitExpirations[0].expiresAt) {
		expired := heap.Pop(&c.limitExpirations).(*localLimit)
		delete(c.limits, expired.key)
	}
	var previous *localLimit
	if key.Previous != "" && key.Previous != key.Current {
		previous = c.limits[key.Previous]
	}
	entry := c.limits[key.Current]
	if entry == nil {
		if len(c.limits) >= maxLocalLimits {
			// Keep the in-use counters until their windows expire.
			return unavailableRateLimit(c.limitExpirations[0].expiresAt.Sub(now))
		}
		entry = &localLimit{key: key.Current, expiresAt: now.Add(window)}
		if previous != nil && previous.expiresAt.Before(entry.expiresAt) {
			entry.expiresAt = previous.expiresAt
		}
		c.limits[key.Current] = entry
		heap.Push(&c.limitExpirations, entry)
	}
	entry.count++
	count, expiresAt := entry.count, entry.expiresAt
	if previous != nil {
		count += previous.count
		if previous.expiresAt.After(expiresAt) {
			expiresAt = previous.expiresAt
		}
	}
	return RateLimitResult{
		Allowed: count <= limit, Remaining: max(limit-count, 0),
		RetryAfter: expiresAt.Sub(now), Backend: "local",
	}
}
