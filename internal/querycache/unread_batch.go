package querycache

import (
	"context"
	"errors"
	"time"

	"github.com/redis/go-redis/v9"
)

type UnreadReconciliation struct {
	Drifted bool
	Err     error
}

// Compare strings so even counts above the Lua integer precision limit remain
// exact. Invalidate the matching derivative and its fill reservation together.
// An earlier PostgreSQL snapshot must never populate a shared cache.
const compareUnread = `
local epoch=redis.call('GET',KEYS[1])
if not epoch then return 0 end
local h=redis.call('HMGET',KEYS[2],'epoch','version','notifications','messages')
if h[1]~=epoch or h[2]~='2' or not h[3] or not h[4] then return 0 end
if h[3]==ARGV[1] and h[4]==ARGV[2] then return 0 end
redis.call('DEL',KEYS[2],KEYS[3])
return 1`

func (c *Cache) ReconcileUnreadBatch(ctx context.Context, truth map[int64]UnreadSummary) map[int64]UnreadReconciliation {
	results := make(map[int64]UnreadReconciliation, len(truth))
	if c == nil || c.redis == nil || !c.cfg.UnreadCounterEnabled {
		for uid, value := range truth {
			drift, err := c.ReconcileUnread(ctx, uid, value)
			results[uid] = UnreadReconciliation{drift, err}
		}
		return results
	}
	const batchSize = 100
	pipeline := c.redis.Pipeline()
	pending := make(map[int64]*redis.Cmd, batchSize)
	flush := func() {
		if len(pending) == 0 {
			return
		}
		start := time.Now()
		_, err := pipeline.Exec(ctx)
		c.recordRedisResult(start, err)
		c.pauseQueries(err)
		for uid, cmd := range pending {
			changed, failure := cmd.Int64()
			drift := failure == nil && changed == 1
			if drift {
				c.metrics.unreadDrifts.Add(1)
				c.mu.Lock()
				delete(c.unread, uid)
				c.mu.Unlock()
			}
			results[uid] = UnreadReconciliation{drift, failure}
		}
		clear(pending)
	}
	for uid, value := range truth {
		c.metrics.unreadCalibrations.Add(1)
		if c.unreadDirty(uid) || !c.canQueryRedis() {
			results[uid] = UnreadReconciliation{Err: errors.New("unread cache repair pending")}
			continue
		}
		pending[uid] = pipeline.Eval(ctx, compareUnread, c.unreadKeys(uid), value.Notifications, value.Messages)
		if len(pending) == batchSize {
			flush()
		}
	}
	flush()
	return results
}
