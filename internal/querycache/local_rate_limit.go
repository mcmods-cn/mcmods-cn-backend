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
	c.limitMu.Lock()
	defer c.limitMu.Unlock()
	now := time.Now()
	for len(c.limitExpirations) > 0 && !now.Before(c.limitExpirations[0].expiresAt) {
		expired := heap.Pop(&c.limitExpirations).(*localLimit)
		delete(c.limits, expired.key)
	}
	entry := c.limits[key]
	if entry == nil {
		if len(c.limits) >= maxLocalLimits {
			// Keep the in-use counters until their windows expire.
			return RateLimitResult{RetryAfter: c.limitExpirations[0].expiresAt.Sub(now), Backend: "local"}
		}
		entry = &localLimit{key: key, expiresAt: now.Add(window)}
		c.limits[key] = entry
		heap.Push(&c.limitExpirations, entry)
	}
	entry.count++
	return RateLimitResult{
		Allowed: entry.count <= limit, Remaining: max(limit-entry.count, 0),
		RetryAfter: entry.expiresAt.Sub(now), Backend: "local",
	}
}
