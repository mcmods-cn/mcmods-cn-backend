package httpapi

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"mcmods-cn-backend/internal/security"
)

type inboxEpoch struct{ personal, global int64 }
type streamIdentity struct {
	claims security.Claims
	reply  chan streamAdmission
}
type streamAdmission struct {
	epoch inboxEpoch
	valid bool
}
type sessionBatcher struct {
	mu      sync.Mutex
	pending []streamIdentity
}

var sessionQueries, sessionPoolMicros, sessionQueryMicros atomic.Uint64

// Each request joins exactly one future statement. Never reuse an earlier
// authorization decision, even for another stream of the same session.
func (s *Server) checkStream(ctx context.Context, c security.Claims) (inboxEpoch, bool) {
	if s.db == nil || c.Subject <= 0 || c.SessionID == "" || c.ExpiresAt <= time.Now().Unix() {
		return inboxEpoch{}, false
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	request := streamIdentity{c, make(chan streamAdmission, 1)}
	b := &s.sessionChecks
	b.mu.Lock()
	if len(b.pending) == 0 {
		time.AfterFunc(12*time.Millisecond, func() {
			b.mu.Lock()
			batch := b.pending
			b.pending = nil
			b.mu.Unlock()
			parent := context.Background()
			if s.realtime != nil {
				parent = s.realtime.drain
			}
			queryCtx, stop := context.WithTimeout(parent, 2900*time.Millisecond)
			defer stop()
			for len(batch) > 0 {
				n := min(256, len(batch))
				s.validateStreams(queryCtx, batch[:n])
				batch = batch[n:]
			}
		})
	}
	b.pending = append(b.pending, request)
	b.mu.Unlock()
	select {
	case <-ctx.Done():
		return inboxEpoch{}, false
	case result := <-request.reply:
		return result.epoch, result.valid && ctx.Err() == nil && c.ExpiresAt > time.Now().Unix()
	}
}

func (s *Server) validateStreams(ctx context.Context, batch []streamIdentity) {
	results := make([]streamAdmission, len(batch))
	defer func() {
		for i, req := range batch {
			req.reply <- results[i]
		}
	}()
	hashes := make([][]byte, len(batch))
	versions := make([]int64, len(batch))
	subjects := make([]string, len(batch))
	ids := make([]int64, len(batch))
	for i, r := range batch {
		hashes[i] = security.SessionFingerprint(r.claims.SessionID)
		versions[i] = r.claims.AuthVersion
		subjects[i] = r.claims.PublicSubject
		ids[i] = r.claims.Subject
	}
	start := time.Now()
	conn, err := s.db.Acquire(ctx)
	sessionPoolMicros.Add(uint64(time.Since(start).Microseconds()))
	if err != nil {
		return
	}
	defer conn.Release()
	start = time.Now()
	sessionQueries.Add(1)
	defer func() { sessionQueryMicros.Add(uint64(time.Since(start).Microseconds())) }()
	rows, err := conn.Query(ctx, `select input.ord,coalesce(e.revision,0),coalesce((select revision from unread_epochs where user_id=0),0)
 from unnest($1::bytea[],$2::bigint[],$3::text[],$4::bigint[]) with ordinality input(hash,version,public_id,id,ord)
 join auth_sessions a on a.session_hash=input.hash and a.user_id=input.id and a.auth_version=input.version
 join users u on u.id=a.user_id and u.auth_version=input.version and u.public_id=input.public_id
 left join unread_epochs e on e.user_id=u.id
 where a.revoked_at is null and a.expires_at>statement_timestamp() and u.status='active'`, hashes, versions, subjects, ids)
	if err != nil {
		return
	}
	defer rows.Close()
	for rows.Next() {
		var ord int
		var epoch inboxEpoch
		if rows.Scan(&ord, &epoch.personal, &epoch.global) != nil {
			clear(results)
			return
		}
		results[ord-1] = streamAdmission{epoch, true}
	}
	if rows.Err() != nil {
		clear(results)
	}
}

// Admission just checked the session and acquired the lease. Stagger the
// first renewal 10–20 seconds later. Whole-second slots round down by up
// to a second, so use offsets 11 through 20 for jitter in [0,10).
func initialStreamHeartbeatSlot(now time.Time, jitter int64) int64 {
	return (now.Unix() + 11 + jitter) % 20
}

// Align streams to one of twenty heartbeat slots, so even independently
// opened streams can share a query without a single synchronized burst.
func nextStreamHeartbeat(now time.Time, slot int64) time.Duration {
	delay := (slot - now.Unix()%20 + 20) % 20
	if delay == 0 {
		delay = 20
	}
	return time.Unix(now.Unix()+delay, 0).Sub(now)
}
