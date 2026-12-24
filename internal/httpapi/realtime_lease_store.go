package httpapi

import (
	"context"
	"errors"
	"log/slog"
	"sync"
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
	var allowed bool
	err := store.db.QueryRow(ctx, `select acquire_realtime_lease($1,$2,$3,$4,$5,$6,$7)`, id, userID, session, realtimeLeaseTTL.Milliseconds(), maxRealtimeConnections, maxRealtimeConnectionsPerUser, maxRealtimeConnectionsPerSession).Scan(&allowed)
	return allowed, err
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
