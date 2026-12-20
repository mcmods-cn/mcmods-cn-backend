package database

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type unlockResult struct {
	unlocked bool
	err      error
}

func (result unlockResult) QueryRow(ctx context.Context, _ string, _ ...any) pgx.Row {
	if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > advisoryUnlockTimeout {
		result.err = errors.New("unlock has no deadline")
	}
	return result
}

func (result unlockResult) Scan(dest ...any) error {
	*dest[0].(*bool) = result.unlocked
	return result.err
}

func TestAdvisoryUnlockRequiresPositiveAcknowledgment(t *testing.T) {
	if err := unlockSession(t.Context(), unlockResult{unlocked: true}, "unlock"); err != nil {
		t.Fatal(err)
	}
	if err := unlockSession(t.Context(), unlockResult{}, "unlock"); err == nil || !strings.Contains(err.Error(), "not held") {
		t.Fatalf("unlock returned false without an error: %v", err)
	}
	failure := errors.New("connection lost")
	if err := unlockSession(t.Context(), unlockResult{err: failure}, "unlock"); !errors.Is(err, failure) {
		t.Fatalf("lost driver error: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := unlockSession(ctx, nil, "unlock"); !errors.Is(err, context.Canceled) {
		t.Fatalf("ignored interruption: %v", err)
	}
}

func TestAdvisoryLockPinsAndDiscardsSessionsIntegration(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	observer := newBaselineTestDatabase(t, ctx)
	cfg := observer.Config()
	cfg.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	const name = "mcmods-test-advisory-session"
	pid := func() uint32 {
		t.Helper()
		var id uint32
		if err := pool.QueryRow(ctx, `select pg_backend_pid()`).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	assertDiscarded := func(oldPID uint32) {
		t.Helper()
		if pid() == oldPID {
			t.Fatal("pool reused an uncertain session")
		}
		// Acquire on another physical session. This must not depend on an idle
		// connection lifetime or a process restart.
		checkCtx, stop := context.WithTimeout(ctx, 2*time.Second)
		defer stop()
		if _, err := observer.Exec(checkCtx, `select pg_advisory_xact_lock(hashtext($1))`, name); err != nil {
			t.Fatalf("session lock survived discard: %v", err)
		}
	}
	original := pid()
	err = WithAdvisoryLock(ctx, pool, name, false, func(conn *pgxpool.Conn) error {
		if conn.Conn().PgConn().PID() != original || pool.Stat().AcquiredConns() != 1 {
			t.Fatal("lock did not pin its physical connection")
		}
		return WithAdvisoryLock(ctx, observer, name, false, func(*pgxpool.Conn) error {
			return errors.New("second session entered locked operation")
		})
	})
	if err != nil || pid() != original {
		t.Fatalf("healthy session was not reusable: %v", err)
	}
	workFailure := errors.New("worker failed")
	err = WithAdvisoryLock(ctx, pool, name, false, func(conn *pgxpool.Conn) error {
		// Remove the lease before deferred cleanup. PostgreSQL returns false
		// for a second unlock without reporting a SQL error.
		if _, err := conn.Exec(ctx, `select pg_advisory_unlock_all()`); err != nil {
			t.Fatal(err)
		}
		return workFailure
	})
	if !errors.Is(err, workFailure) || !strings.Contains(err.Error(), "not held") {
		t.Fatalf("lost operation or cleanup failure: %v", err)
	}
	assertDiscarded(original)

	original = pid()
	run, stop := context.WithCancel(ctx)
	defer stop()
	err = WithAdvisoryLock(run, pool, name, true, func(*pgxpool.Conn) error {
		stop()
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("interrupted operation reported %v", err)
	}
	assertDiscarded(original)

	original = pid()
	err = WithAdvisoryLock(ctx, observer, name, true, func(*pgxpool.Conn) error {
		waitCtx, stop := context.WithTimeout(ctx, 200*time.Millisecond)
		defer stop()
		return WithAdvisoryLock(waitCtx, pool, name, true, func(*pgxpool.Conn) error {
			return errors.New("contender bypassed the lock")
		})
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("interrupted acquisition reported %v", err)
	}
	assertDiscarded(original)

	original = pid()
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = conn.Exec(ctx, `select pg_advisory_lock(hashtext($1))`, name); err != nil {
		conn.Release()
		t.Fatal(err)
	}
	start := time.Now()
	err = ReleaseAdvisoryLock(ctx, conn, `select pg_advisory_unlock(hashtext($1)) from pg_sleep(15)`, name)
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > advisoryUnlockTimeout+4*time.Second {
		t.Fatalf("unlock did not honor its independent deadline: %v (%v)", err, time.Since(start))
	}
	assertDiscarded(original)
}
