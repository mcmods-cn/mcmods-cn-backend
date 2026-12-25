package httpapi

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// realtimeLeaseCoordinator owns the durable admission lease for one stream.
// The normal server always uses PostgreSQL. The private dependency permits a
// middleware unit test to supply its own coordinator without a runtime setting
// that could weaken cross-instance admission.
type realtimeLeaseCoordinator interface {
	Acquire(context.Context, string, int64, string) (bool, error)
	Refresh(context.Context, string) bool
	Release(string)
}

type postgresRealtimeLeaseCoordinator struct {
	db      *pgxpool.Pool
	renewMu sync.Mutex
	pending []leaseRenewal
}

func (s *Server) realtimeLeaseCoordinator() realtimeLeaseCoordinator {
	if s.realtimeAdmission != nil {
		return s.realtimeAdmission
	}
	return &postgresRealtimeLeaseCoordinator{db: s.db}
}

// PostgreSQL preserves admission across a volatile Redis restart. The cache
// policy grants the first lease (shared, or optional single-instance local);
// neither mode bypasses this durable cross-instance quota.
func (store *postgresRealtimeLeaseCoordinator) Acquire(ctx context.Context, id string, userID int64, session string) (bool, error) {
	if store.db == nil {
		return false, errors.New("realtime admission database is unavailable")
	}
	select {
	case realtimeAdmissions <- struct{}{}:
		defer func() { <-realtimeAdmissions }()
	default:
		return false, errors.New("realtime admission queue full")
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	// The function is still the only authority. Classify a rejection from
	// the same statement's snapshot for diagnostics only.
	var scope string
	err := store.db.QueryRow(ctx, `select case
 when acquire_realtime_lease($1,$2,$3,$4,$5,$6,$7) then ''
 when (select count(*) from realtime_connection_leases where user_id=$2 and expires_at>clock_timestamp())>=$6 then 'user'
 when (select count(*) from realtime_connection_leases where session_hash=$3 and expires_at>clock_timestamp())>=$7 then 'session'
 else 'global' end`, id, userID, session, realtimeLeaseTTL.Milliseconds(), maxRealtimeConnections, maxRealtimeConnectionsPerUser, maxRealtimeConnectionsPerSession).Scan(&scope)
	if err != nil {
		// Cancellation can race a successful autocommit. This lease ID belongs
		// only to this attempt and has not been published as a stream.
		if ctx.Err() != nil {
			store.Release(id)
		}
		return false, err
	}
	if scope != "" {
		realtimeDatabaseLimits.count(scope)
	}
	return scope == "", nil
}

type realtimeLimitCounts struct{ global, user, session atomic.Uint64 }

func (limits *realtimeLimitCounts) count(scope string) {
	switch scope {
	case "global":
		limits.global.Add(1)
	case "user":
		limits.user.Add(1)
	case "session":
		limits.session.Add(1)
	}
}

var realtimeCacheLimits, realtimeDatabaseLimits realtimeLimitCounts
var realtimeReleaseMicros, realtimeReleases, realtimeRecovered atomic.Uint64

// Navigation can start a replacement before the old socket's FIN and the
// two lease deletes arrive. Bound waiters independently of active admissions.
// No locks, DB connections or stream subscribers are held during the wait.
var realtimeReconnects = make(chan struct{}, 16)

func waitForRealtimeRelease(ctx context.Context) bool {
	select {
	case realtimeReconnects <- struct{}{}:
		defer func() { <-realtimeReconnects }()
	default:
		return false
	}
	timer := time.NewTimer(150 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return ctx.Err() == nil
	}
}

var realtimeAdmissions = make(chan struct{}, 16)

type leaseRenewal struct {
	id     string
	result chan bool
}

func (store *postgresRealtimeLeaseCoordinator) Refresh(ctx context.Context, id string) bool {
	if store.db == nil || ctx.Err() != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req := leaseRenewal{id, make(chan bool, 1)}
	store.renewMu.Lock()
	if len(store.pending) == 0 {
		time.AfterFunc(25*time.Millisecond, store.renewBatch)
	}
	store.pending = append(store.pending, req)
	store.renewMu.Unlock()
	select {
	case <-ctx.Done():
		return false
	case live := <-req.result:
		return live
	}
}

func (store *postgresRealtimeLeaseCoordinator) renewBatch() {
	store.renewMu.Lock()
	batch := store.pending
	store.pending = nil
	store.renewMu.Unlock()
	ids := make([]string, len(batch))
	for i, req := range batch {
		ids[i] = req.id
	}
	live := make(map[string]bool, len(ids))
	ctx, cancel := context.WithTimeout(context.Background(), 2500*time.Millisecond)
	defer cancel()
	rows, err := store.db.Query(ctx, `update realtime_connection_leases set expires_at=clock_timestamp()+$2*interval '1 millisecond'
        where lease_id=any($1::text[]) and expires_at>clock_timestamp() returning lease_id`, ids, realtimeLeaseTTL.Milliseconds())
	if err == nil {
		for rows.Next() {
			var id string
			if err = rows.Scan(&id); err != nil {
				break
			}
			live[id] = true
		}
		rows.Close()
		if err == nil {
			err = rows.Err()
		}
	}
	if err != nil {
		slog.Warn("renew realtime lease batch", "size", len(batch), "error", err)
	}
	for _, req := range batch {
		req.result <- err == nil && live[req.id]
	}
}

func (store *postgresRealtimeLeaseCoordinator) Release(id string) {
	if store.db == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, err := store.db.Exec(ctx, `delete from realtime_connection_leases where lease_id=$1`, id); err != nil {
		slog.Warn("release realtime lease failed; expiry will reclaim it", "error", err)
	}
}
