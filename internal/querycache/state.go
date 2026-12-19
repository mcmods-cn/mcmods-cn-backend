package querycache

import (
	"context"
	"errors"
	"sort"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
)

type UnreadSummary struct {
	Notifications int64 `json:"notifications"`
	Messages      int64 `json:"messages"`
}

func (summary UnreadSummary) Total() int64 { return summary.Notifications + summary.Messages }

func (c *Cache) TouchUserPresence(ctx context.Context, userID int64, sessionHash string, now time.Time, ttl time.Duration) {
	if c == nil || userID <= 0 || sessionHash == "" {
		return
	}
	if ttl <= 0 {
		ttl = c.cfg.PresenceTTL
	}
	if ttl <= 0 {
		ttl = 150 * time.Second
	}
	c.metrics.presenceWrites.Add(1)
	c.mu.Lock()
	entries := c.pruneUserPresenceLocked(now.Add(-ttl))
	if _, exists := c.userPresence[userID][sessionHash]; !exists && entries >= maxLocalPresenceEntries {
		// This is only the bounded, approximate local fallback. Redis remains
		// authoritative and authentication/session lifetime is not changed.
		var oldestUser int64
		var oldestSession string
		var oldest time.Time
		for candidateUser, candidates := range c.userPresence {
			for candidateSession, seenAt := range candidates {
				if oldestUser == 0 || seenAt.Before(oldest) {
					oldestUser, oldestSession, oldest = candidateUser, candidateSession, seenAt
				}
			}
		}
		delete(c.userPresence[oldestUser], oldestSession)
		if len(c.userPresence[oldestUser]) == 0 {
			delete(c.userPresence, oldestUser)
		}
	}
	sessions := c.userPresence[userID]
	if sessions == nil {
		sessions = make(map[string]time.Time)
		c.userPresence[userID] = sessions
	}
	sessions[sessionHash] = now
	c.mu.Unlock()
	if c.redis == nil || !c.cfg.PresenceEnabled {
		c.metrics.localFallbacks.Add(1)
		return
	}
	userKey, userValid := c.redisKey("presence:user:" + strconv.FormatInt(userID, 10) + ":sessions")
	globalKey, globalValid := c.redisKey("presence:users")
	if !userValid || !globalValid {
		return
	}
	started := time.Now()
	_, err := c.redis.Eval(ctx, `
redis.call('ZADD',KEYS[1],ARGV[1],ARGV[2])
redis.call('ZREMRANGEBYSCORE',KEYS[1],'-inf',ARGV[3])
redis.call('PEXPIRE',KEYS[1],ARGV[4])
redis.call('ZADD',KEYS[2],ARGV[1],ARGV[5])
redis.call('ZREMRANGEBYSCORE',KEYS[2],'-inf',ARGV[3])
redis.call('PEXPIRE',KEYS[2],ARGV[4])
return 1
`, []string{userKey, globalKey}, now.UnixMilli(), sessionHash, now.Add(-ttl).UnixMilli(), (ttl * 2).Milliseconds(), userID).Result()
	c.recordRedisResult(started, err)
}

func (c *Cache) RemoveUserPresence(ctx context.Context, userID int64, sessionHash string, now time.Time, ttl time.Duration) {
	if c == nil || userID <= 0 || sessionHash == "" {
		return
	}
	if ttl <= 0 {
		ttl = c.cfg.PresenceTTL
	}
	if ttl <= 0 {
		ttl = 150 * time.Second
	}
	c.mu.Lock()
	if sessions := c.userPresence[userID]; sessions != nil {
		delete(sessions, sessionHash)
		if len(sessions) == 0 {
			delete(c.userPresence, userID)
		}
	}
	c.mu.Unlock()
	if c.redis == nil || !c.cfg.PresenceEnabled {
		return
	}
	userKey, userValid := c.redisKey("presence:user:" + strconv.FormatInt(userID, 10) + ":sessions")
	globalKey, globalValid := c.redisKey("presence:users")
	if !userValid || !globalValid {
		return
	}
	started := time.Now()
	_, err := c.redis.Eval(ctx, `
redis.call('ZREM',KEYS[1],ARGV[1])
redis.call('ZREMRANGEBYSCORE',KEYS[1],'-inf',ARGV[2])
local newest=redis.call('ZREVRANGE',KEYS[1],0,0,'WITHSCORES')
if #newest==0 then redis.call('ZREM',KEYS[2],ARGV[3]) else redis.call('ZADD',KEYS[2],newest[2],ARGV[3]) end
return #newest
`, []string{userKey, globalKey}, sessionHash, now.Add(-ttl).UnixMilli(), userID).Result()
	c.recordRedisResult(started, err)
}

func (c *Cache) UsersOnline(ctx context.Context, userIDs []int64, now time.Time, ttl time.Duration) map[int64]bool {
	result := make(map[int64]bool, len(userIDs))
	if c == nil || len(userIDs) == 0 {
		return result
	}
	if ttl <= 0 {
		ttl = c.cfg.PresenceTTL
	}
	if ttl <= 0 {
		ttl = 150 * time.Second
	}
	if c.redis != nil && c.cfg.PresenceEnabled {
		key, valid := c.redisKey("presence:users")
		if valid {
			members := make([]string, len(userIDs))
			for index, userID := range userIDs {
				members[index] = strconv.FormatInt(userID, 10)
			}
			started := time.Now()
			scores, err := c.redis.ZMScore(ctx, key, members...).Result()
			c.recordRedisResult(started, err)
			if err == nil {
				cutoff := float64(now.Add(-ttl).UnixMilli())
				for index, score := range scores {
					result[userIDs[index]] = score >= cutoff
				}
				return result
			}
		}
	}
	c.metrics.localFallbacks.Add(1)
	cutoff := now.Add(-ttl)
	c.mu.Lock()
	c.pruneUserPresenceLocked(cutoff)
	for _, userID := range userIDs {
		for _, seenAt := range c.userPresence[userID] {
			if !seenAt.Before(cutoff) {
				result[userID] = true
				break
			}
		}
	}
	c.mu.Unlock()
	return result
}

func (c *Cache) pruneUserPresenceLocked(cutoff time.Time) int {
	entries := 0
	for userID, sessions := range c.userPresence {
		for session, seenAt := range sessions {
			if seenAt.Before(cutoff) {
				delete(sessions, session)
			}
		}
		if len(sessions) == 0 {
			delete(c.userPresence, userID)
		}
		entries += len(sessions)
	}
	return entries
}

func (c *Cache) TouchChatPresence(ctx context.Context, userID, conversationID int64, ttl time.Duration) {
	if c == nil || userID <= 0 || conversationID <= 0 {
		return
	}
	if ttl <= 0 {
		ttl = 30 * time.Second
	}
	now := time.Now()
	expiresAt := now.Add(ttl)
	c.mu.Lock()
	var oldestUser int64
	var oldestExpiry time.Time
	for candidateUser, entry := range c.chatPresence {
		if !now.Before(entry.expiresAt) {
			delete(c.chatPresence, candidateUser)
			continue
		}
		if oldestUser == 0 || entry.expiresAt.Before(oldestExpiry) {
			oldestUser, oldestExpiry = candidateUser, entry.expiresAt
		}
	}
	if _, exists := c.chatPresence[userID]; !exists && len(c.chatPresence) >= maxLocalPresenceEntries {
		delete(c.chatPresence, oldestUser)
	}
	c.chatPresence[userID] = chatPresenceEntry{conversationID: conversationID, expiresAt: expiresAt}
	c.mu.Unlock()
	if c.redis == nil || !c.cfg.PresenceEnabled {
		c.metrics.localFallbacks.Add(1)
		return
	}
	key, valid := c.redisKey("chat-presence:user:" + strconv.FormatInt(userID, 10))
	if !valid {
		return
	}
	started := time.Now()
	err := c.redis.Set(ctx, key, conversationID, ttl).Err()
	c.recordRedisResult(started, err)
}

func (c *Cache) ChatPresence(ctx context.Context, userID int64) (int64, bool) {
	if c == nil || userID <= 0 {
		return 0, false
	}
	if c.redis != nil && c.cfg.PresenceEnabled {
		key, valid := c.redisKey("chat-presence:user:" + strconv.FormatInt(userID, 10))
		if valid {
			started := time.Now()
			value, err := c.redis.Get(ctx, key).Int64()
			c.recordRedisResult(started, err)
			if err == nil {
				return value, true
			}
			if err != nil && !errors.Is(err, redis.Nil) {
				c.metrics.localFallbacks.Add(1)
			}
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.chatPresence[userID]
	if !ok || time.Now().After(entry.expiresAt) {
		delete(c.chatPresence, userID)
		return 0, false
	}
	return entry.conversationID, true
}

// A PostgreSQL snapshot may already include a committed change whose cache
// notification is still in transit. Writers invalidate instead of adding a
// delta to a snapshot with an unknown commit boundary.
func (c *Cache) LoadUnread(ctx context.Context, userID int64, loader func(context.Context) (UnreadSummary, error)) (UnreadSummary, error) {
	if c == nil || userID <= 0 {
		return loader(ctx)
	}
	leader := false
	result, err, _ := c.unreadGroup.Do(strconv.FormatInt(userID, 10), func() (any, error) {
		leader = true
		return c.unreadSnapshot(ctx, userID, loader)
	})
	value, _ := result.(UnreadSummary)
	if !leader && err == nil {
		// A caller may have joined after a peer invalidated this snapshot.
		// Recheck its generation before using the leader's answer.
		current, check := c.unreadSnapshot(ctx, userID, nil)
		if check == nil {
			return current, nil
		}
		return c.loadUnreadTruth(ctx, loader)
	}
	if errors.Is(err, redis.TxFailedErr) {
		// A writer changed the generation during the query. Read fresh facts
		// without repopulating this contested entry.
		return c.loadUnreadTruth(ctx, loader)
	}
	return value, err
}

var errUnreadCacheMiss = errors.New("unread summary is not cached")

func (c *Cache) unreadSnapshot(ctx context.Context, userID int64, loader func(context.Context) (UnreadSummary, error)) (UnreadSummary, error) {
	if c.redis != nil && c.cfg.UnreadCounterEnabled {
		if loader != nil && !c.canQueryRedis() {
			return c.loadUnreadTruth(ctx, loader)
		}
		return c.sharedUnreadSnapshot(ctx, userID, loader)
	}
	c.mu.Lock()
	epoch := c.unreadEpoch
	entry := c.unread[userID]
	if entry.epoch == epoch && entry.loadID == 0 && time.Now().Before(entry.expiresAt) {
		c.mu.Unlock()
		c.metrics.hits.Add(1)
		return UnreadSummary{Notifications: entry.notifications, Messages: entry.messages}, nil
	}
	if loader == nil {
		c.mu.Unlock()
		return UnreadSummary{}, errUnreadCacheMiss
	}
	// The fill token lives in the bounded cache. Expiry, eviction and
	// invalidation all make a stale loader's token unusable.
	c.unreadLoadID++
	token := c.unreadLoadID
	c.putLocalUnreadLocked(userID, unreadEntry{epoch: epoch, loadID: token, expiresAt: time.Now().Add(c.unreadTTL())})
	c.mu.Unlock()

	value, err := c.loadUnreadTruth(ctx, loader)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.unread[userID].loadID != token || c.unreadEpoch != epoch {
		if err != nil {
			return UnreadSummary{}, err
		}
		return UnreadSummary{}, redis.TxFailedErr
	}
	if err != nil {
		delete(c.unread, userID)
		return UnreadSummary{}, err
	}
	c.storeLocalUnreadLocked(userID, value, epoch)
	return value, nil
}

func (c *Cache) loadUnreadTruth(ctx context.Context, loader func(context.Context) (UnreadSummary, error)) (UnreadSummary, error) {
	c.metrics.misses.Add(1)
	c.metrics.postgresLoads.Add(1)
	if err := c.acquireLoad(ctx); err != nil {
		return UnreadSummary{}, err
	}
	defer c.releaseLoad()
	c.metrics.unreadRebuilds.Add(1)
	value, err := loader(ctx)
	value.Notifications = max(value.Notifications, 0)
	value.Messages = max(value.Messages, 0)
	return value, err
}

func (c *Cache) sharedUnreadSnapshot(ctx context.Context, userID int64, loader func(context.Context) (UnreadSummary, error)) (UnreadSummary, error) {
	key, _ := c.redisKey("unread:user:" + strconv.FormatInt(userID, 10))
	epochKey := c.prefix + "unread:global-epoch"
	var value UnreadSummary
	var epoch int64
	var loadErr error
	started := time.Now()
	err := c.redis.Watch(ctx, func(tx *redis.Tx) error {
		pipe := tx.Pipeline()
		version := pipe.Get(ctx, epochKey)
		hash := pipe.HGetAll(ctx, key)
		_, err := pipe.Exec(ctx)
		if err != nil && !errors.Is(err, redis.Nil) {
			return err
		}
		if epoch, err = version.Int64(); err != nil && !errors.Is(err, redis.Nil) {
			return err
		}
		fields, err := hash.Result()
		if err != nil {
			return err
		}
		notifications, nErr := strconv.ParseInt(fields["notifications"], 10, 64)
		messages, mErr := strconv.ParseInt(fields["messages"], 10, 64)
		if fields["version"] == "2" && fields["epoch"] == strconv.FormatInt(epoch, 10) && nErr == nil && mErr == nil {
			c.metrics.redisHits.Add(1)
			c.metrics.hits.Add(1)
			value = UnreadSummary{Notifications: max(0, notifications), Messages: max(0, messages)}
			return nil
		}
		c.metrics.redisMisses.Add(1)
		if loader == nil {
			return errUnreadCacheMiss
		}
		if value, loadErr = c.loadUnreadTruth(ctx, loader); loadErr != nil {
			return loadErr
		}
		_, err = tx.TxPipelined(ctx, func(batch redis.Pipeliner) error {
			batch.HSet(ctx, key, "version", "2", "epoch", epoch, "notifications", value.Notifications, "messages", value.Messages)
			batch.PExpire(ctx, key, jitterTTL(c.unreadTTL()))
			return nil
		})
		return err
	}, epochKey, key)
	if loadErr != nil || errors.Is(err, errUnreadCacheMiss) || errors.Is(err, redis.TxFailedErr) {
		return UnreadSummary{}, err
	}
	c.recordRedisResult(started, err)
	if err != nil {
		c.pauseQueries(err)
		// Without a shared generation, a process-local copy cannot observe a
		// peer's commit. Serve the authoritative query during the outage.
		if loader == nil {
			return UnreadSummary{}, err
		}
		return c.loadUnreadTruth(ctx, loader)
	}
	c.mu.Lock()
	c.storeLocalUnreadLocked(userID, value, epoch)
	c.mu.Unlock()
	return value, nil
}

// Reconciliation truth is an earlier batch snapshot. Only invalidate observed
// drift; the next reader takes a fresh snapshot and fences its fill.
func (c *Cache) ReconcileUnread(ctx context.Context, userID int64, truth UnreadSummary) (bool, error) {
	if c == nil || userID <= 0 {
		return false, nil
	}
	c.metrics.unreadCalibrations.Add(1)
	current, err := c.unreadSnapshot(ctx, userID, nil)
	if errors.Is(err, errUnreadCacheMiss) {
		return false, nil
	}
	if err != nil || current == truth {
		return false, err
	}
	c.metrics.unreadDrifts.Add(1)
	return true, c.invalidateUnread(ctx, userID)
}

// UnreadReconciliationCandidates returns a rotating, bounded sample of live
// derivatives that this process has actually served. Expired entries are not
// useful calibration targets and are removed instead of causing a PostgreSQL
// walk over every account in the system.
func (c *Cache) UnreadReconciliationCandidates(limit int) []int64 {
	if c == nil || limit <= 0 {
		return nil
	}
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	ids := make([]int64, 0, min(limit, len(c.unread)))
	for userID, entry := range c.unread {
		if !now.Before(entry.expiresAt) {
			delete(c.unread, userID)
			continue
		}
		if entry.loadID == 0 {
			ids = append(ids, userID)
		}
	}
	if len(ids) == 0 {
		c.unreadSampleCursor = 0
		return nil
	}
	sort.Slice(ids, func(left, right int) bool { return ids[left] < ids[right] })
	start := sort.Search(len(ids), func(index int) bool { return ids[index] > c.unreadSampleCursor })
	if start == len(ids) {
		start = 0
	}
	count := min(limit, len(ids))
	sample := make([]int64, 0, count)
	for offset := range count {
		sample = append(sample, ids[(start+offset)%len(ids)])
	}
	c.unreadSampleCursor = sample[len(sample)-1]
	return sample
}

func (c *Cache) unreadTTL() time.Duration {
	if c.cfg.UnreadTTL > 0 {
		return c.cfg.UnreadTTL
	}
	return 5 * time.Minute
}

func (c *Cache) InvalidateUnread(ctx context.Context, userID int64) {
	if c != nil && userID > 0 {
		_ = c.invalidateUnread(ctx, userID)
	}
}

func (c *Cache) invalidateUnread(ctx context.Context, userID int64) error {
	c.mu.Lock()
	delete(c.unread, userID)
	c.mu.Unlock()
	if c.redis == nil || !c.cfg.UnreadCounterEnabled {
		return nil
	}
	key, _ := c.redisKey("unread:user:" + strconv.FormatInt(userID, 10))
	// Even a missing key must register a mutation for concurrent WATCH
	// readers. This tombstone carries no partial counts and expires normally.
	started := time.Now()
	_, err := c.redis.TxPipelined(ctx, func(pipe redis.Pipeliner) error {
		pipe.HIncrBy(ctx, key, "generation", 1)
		pipe.HDel(ctx, key, "version", "notifications", "messages", "epoch")
		pipe.Expire(ctx, key, c.unreadTTL())
		return nil
	})
	c.recordRedisResult(started, err)
	return err
}

func (c *Cache) BumpUnreadEpoch(ctx context.Context) int64 {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	c.unreadEpoch++
	epoch := c.unreadEpoch
	c.mu.Unlock()
	if c.redis == nil || !c.cfg.UnreadCounterEnabled {
		return epoch
	}
	key, valid := c.redisKey("unread:global-epoch")
	if !valid {
		return epoch
	}
	started := time.Now()
	value, err := c.redis.Incr(ctx, key).Result()
	c.recordRedisResult(started, err)
	if err == nil {
		return value
	}
	return epoch
}

func (c *Cache) storeLocalUnreadLocked(userID int64, value UnreadSummary, epoch int64) {
	c.putLocalUnreadLocked(userID, unreadEntry{notifications: value.Notifications, messages: value.Messages, epoch: epoch, expiresAt: time.Now().Add(c.unreadTTL())})
}

func (c *Cache) putLocalUnreadLocked(userID int64, entry unreadEntry) {
	if _, exists := c.unread[userID]; !exists && len(c.unread) >= maxLocalEntries {
		now := time.Now()
		for id, entry := range c.unread {
			if now.After(entry.expiresAt) {
				delete(c.unread, id)
			}
		}
		if len(c.unread) >= maxLocalEntries {
			for id := range c.unread {
				delete(c.unread, id)
				break
			}
		}
	}
	c.unread[userID] = entry
}
