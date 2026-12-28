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
	ttl = min(ttl, 15*time.Minute)
	c.metrics.presenceWrites.Add(1)
	c.presenceMu.Lock()
	c.sessions.touch(presenceKey{userID, sessionHash}, now, now.Add(-ttl), c.dropSession)
	sessions := c.userPresence[userID]
	if sessions == nil {
		sessions = make(map[string]time.Time)
		c.userPresence[userID] = sessions
	}
	sessions[sessionHash] = now
	c.presenceMu.Unlock()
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
redis.call('ZREMRANGEBYRANK',KEYS[1],0,-65)
redis.call('PEXPIRE',KEYS[1],ARGV[4])
redis.call('ZADD',KEYS[2],ARGV[1],ARGV[5])
local expired=redis.call('ZRANGEBYSCORE',KEYS[2],'-inf',ARGV[3],'LIMIT',0,128)
if #expired>0 then redis.call('ZREM',KEYS[2],unpack(expired)) end
redis.call('ZREMRANGEBYRANK',KEYS[2],0,-100001)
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
	c.presenceMu.Lock()
	k := presenceKey{userID, sessionHash}
	c.sessions.remove(k)
	c.dropSession(k)
	c.presenceMu.Unlock()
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
redis.call('ZREMRANGEBYRANK',KEYS[2],0,-100001)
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
	c.presenceMu.Lock()
	c.sessions.prune(cutoff, maxLocalPresenceEntries, c.dropSession)
	for _, userID := range userIDs {
		for _, seenAt := range c.userPresence[userID] {
			if !seenAt.Before(cutoff) {
				result[userID] = true
				break
			}
		}
	}
	c.presenceMu.Unlock()
	return result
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
	c.presenceMu.Lock()
	c.chats.touch(presenceKey{id: userID}, expiresAt, now, func(k presenceKey) { delete(c.chatPresence, k.id) })
	c.chatPresence[userID] = chatPresenceEntry{conversationID: conversationID, expiresAt: expiresAt}
	c.presenceMu.Unlock()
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
	c.presenceMu.Lock()
	defer c.presenceMu.Unlock()
	entry, ok := c.chatPresence[userID]
	if !ok || time.Now().After(entry.expiresAt) {
		c.chats.remove(presenceKey{id: userID})
		delete(c.chatPresence, userID)
		return 0, false
	}
	return entry.conversationID, true
}

// A PostgreSQL snapshot may already include a committed change whose cache
// notification is still in transit. Writers invalidate instead of adding a
// delta to a snapshot with an unknown commit boundary.
type unreadGeneration struct{}

// LoadUnreadVersion pins each read to a PostgreSQL generation advanced in the
// same transaction as the facts. DEL and local repairs are optimizations only.
func (c *Cache) LoadUnreadVersion(ctx context.Context, userID int64, version string, loader func(context.Context) (UnreadSummary, error)) (UnreadSummary, error) {
	if c == nil {
		return loader(ctx)
	}
	if c.redis == nil || !c.cfg.UnreadCounterEnabled {
		return c.loadUnreadTruth(ctx, loader)
	}
	return c.LoadUnread(context.WithValue(ctx, unreadGeneration{}, version), userID, loader)
}
func (c *Cache) LoadUnread(ctx context.Context, userID int64, loader func(context.Context) (UnreadSummary, error)) (UnreadSummary, error) {
	if c == nil || userID <= 0 {
		return loader(ctx)
	}
	if c.redis != nil && !c.cfg.UnreadCounterEnabled {
		return c.loadUnreadTruth(ctx, loader)
	}
	version, _ := ctx.Value(unreadGeneration{}).(string)
	leader := false
	result, err := coalesce(ctx, &c.unreadGroup, strconv.FormatInt(userID, 10)+":"+version, func(ctx context.Context) (any, error) {
		leader = true
		return c.unreadSnapshot(ctx, userID, loader)
	})
	value, _ := result.(UnreadSummary)
	if err == nil && !leader {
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
		if c.unreadDirty(userID) || !c.canQueryRedis() {
			if loader == nil {
				return UnreadSummary{}, errUnreadCacheMiss
			}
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

// A missing epoch is initialized with a fresh value so eviction cannot
// resurrect pre-invalidation hashes. A separate random reservation fences
// expiry, eviction and replacement of the per-user key during the SQL read.
const readUnread = `
local epoch=redis.call('GET',KEYS[1])
if not epoch then epoch=ARGV[1];redis.call('SET',KEYS[1],epoch) end
local h=redis.call('HMGET',KEYS[2],'epoch','version','notifications','messages')
if h[1]==epoch and h[2]=='2' and h[3] and h[4] then return {epoch,h[3],h[4]} end
if ARGV[2]=='1' and not redis.call('SET',KEYS[3],ARGV[3],'PX',12000,'NX') then return {epoch,'wait'} end
return {epoch}`

const commitUnread = `
if redis.call('GET',KEYS[1])~=ARGV[1] or redis.call('GET',KEYS[3])~=ARGV[2] then return 0 end
redis.call('HSET',KEYS[2],'version','2','epoch',ARGV[1],'notifications',ARGV[3],'messages',ARGV[4])
redis.call('PEXPIRE',KEYS[2],ARGV[5])
redis.call('DEL',KEYS[3])
return 1`

func (c *Cache) unreadKeys(id int64) []string {
	epoch, _ := c.redisKey("unread:global-epoch")
	key, _ := c.redisKey("unread:user:" + strconv.FormatInt(id, 10))
	return []string{epoch, key, fillKey(key)}
}

func (c *Cache) sharedUnreadSnapshot(ctx context.Context, userID int64, loader func(context.Context) (UnreadSummary, error)) (UnreadSummary, error) {
	keys := c.unreadKeys(userID)
	if version, _ := ctx.Value(unreadGeneration{}).(string); version != "" {
		keys[1] += ":v:" + version
		keys[2] = fillKey(keys[1])
	}
	token, err := newRealtimeLeaseID()
	if err != nil {
		c.pauseQueries(nil)
		return UnreadSummary{}, err
	}
	seed, _ := strconv.ParseInt(token[:15], 16, 64)
	start := time.Now()
	data, err := c.redis.Eval(ctx, readUnread, keys, seed, loader != nil, token).StringSlice()
	c.recordRedisResult(start, err)
	for err == nil && len(data) == 2 {
		if time.Since(start) >= 3*time.Second {
			return c.loadUnreadTruth(ctx, loader)
		}
		select {
		case <-ctx.Done():
			return UnreadSummary{}, ctx.Err()
		case <-time.After(35 * time.Millisecond):
		}
		data, err = c.redis.Eval(ctx, readUnread, keys, seed, true, token).StringSlice()
	}
	if err == nil && len(data) == 1 && loader != nil {
		defer (&fillReservation{cache: c, key: keys[1], token: token}).release()
	}
	c.pauseQueries(err)
	if err != nil {
		if loader == nil {
			return UnreadSummary{}, err
		}
		return c.loadUnreadTruth(ctx, loader)
	}
	epoch, err := strconv.ParseInt(data[0], 10, 64)
	if err != nil {
		return UnreadSummary{}, err
	}
	var value UnreadSummary
	if len(data) == 3 {
		n, nerr := strconv.ParseInt(data[1], 10, 64)
		m, merr := strconv.ParseInt(data[2], 10, 64)
		if nerr != nil || merr != nil {
			if loader == nil {
				return UnreadSummary{}, errUnreadCacheMiss
			}
			if err := c.invalidateUnread(ctx, userID); err != nil {
				return c.loadUnreadTruth(ctx, loader)
			}
			return UnreadSummary{}, redis.TxFailedErr
		}
		value = UnreadSummary{max(n, 0), max(m, 0)}
		c.metrics.redisHits.Add(1)
		c.metrics.hits.Add(1)
	} else {
		c.metrics.redisMisses.Add(1)
		if loader == nil {
			return UnreadSummary{}, errUnreadCacheMiss
		}
		value, err = c.loadUnreadTruth(ctx, loader)
		if err != nil {
			return UnreadSummary{}, err
		}
		if c.unreadDirty(userID) {
			return UnreadSummary{}, redis.TxFailedErr
		}
		start = time.Now()
		ok, err := c.redis.Eval(ctx, commitUnread, keys, data[0], token, value.Notifications, value.Messages, max(1, jitterTTL(c.unreadTTL()).Milliseconds())).Bool()
		c.recordRedisResult(start, err)
		c.pauseQueries(err)
		if err != nil {
			return value, nil
		}
		if !ok {
			return UnreadSummary{}, redis.TxFailedErr
		}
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
	_, err := c.sendInvalidation(userID)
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
	value, err := c.sendInvalidation(0)
	if err != nil {
		return epoch
	}
	return value
}

func (c *Cache) unreadDirty(id int64) bool {
	c.repairMu.Lock()
	defer c.repairMu.Unlock()
	return c.dirty[0] != 0 || c.dirty[id] != 0
}

// Record before I/O. Never let completion of an older retry clear a newer
// commit. Saturation collapses the set to a global epoch bump.
func (c *Cache) sendInvalidation(id int64) (int64, error) {
	c.repairMu.Lock()
	c.sequence++
	seq := c.sequence
	if len(c.dirty) >= maxLocalEntries || c.dirty[0] != 0 {
		id = 0
	}
	if id == 0 {
		clear(c.dirty)
	}
	c.dirty[id] = seq
	c.repairMu.Unlock()
	return c.flushInvalidation(id, seq)
}

// A bump can be the first access after eviction. Starting again at one
// would make any surviving hash with that epoch look current. Return the
// stored decimal string to avoid rounding a bigint through a Lua number.
const advanceUnreadEpoch = `
redis.call('SET',KEYS[1],ARGV[1],'NX')
redis.call('INCR',KEYS[1])
return redis.call('GET',KEYS[1])`

func (c *Cache) flushInvalidation(id int64, seq uint64) (int64, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	keys := c.unreadKeys(id)
	started := time.Now()
	var n int64
	var err error
	if id == 0 {
		var token string
		token, err = newRealtimeLeaseID()
		if err == nil {
			seed, _ := strconv.ParseInt(token[:15], 16, 64)
			n, err = c.redis.Eval(ctx, advanceUnreadEpoch, keys[:1], seed).Int64()
		}
	} else {
		n, err = c.redis.Del(ctx, keys[1:]...).Result()
	}
	c.recordRedisResult(started, err)
	c.repairMu.Lock()
	defer c.repairMu.Unlock()
	if err == nil {
		if c.dirty[id] == seq {
			delete(c.dirty, id)
		}
	} else {
		c.metrics.unreadFailures.Add(1)
		if !c.repairing && !c.closed {
			c.repairing = true
			c.repairs.Go(c.retryInvalidations)
		}
	}
	return n, err
}

func (c *Cache) retryInvalidations() {
	for delay := 100 * time.Millisecond; ; delay = min(5*time.Second, delay*2) {
		select {
		case <-c.stopRepair:
			return
		case <-time.After(jitterTTL(delay)):
		}
		c.repairMu.Lock()
		if len(c.dirty) == 0 {
			c.repairing = false
			c.repairMu.Unlock()
			return
		}
		pending := make(map[int64]uint64, len(c.dirty))
		for id, seq := range c.dirty {
			pending[id] = seq
		}
		c.repairMu.Unlock()
		for id, seq := range pending {
			select {
			case <-c.stopRepair:
				return
			default:
			}
			if _, err := c.flushInvalidation(id, seq); err != nil {
				break
			}
		}
	}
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
