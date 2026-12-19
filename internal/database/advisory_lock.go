package database

import (
	"context"
	"errors"
	"fmt"
	"net"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

const advisoryUnlockTimeout = 3 * time.Second

// WithAdvisoryLock pins the session for the whole operation. Callers must use
// the provided connection for all protected statements, including transactions.
// A busy nonblocking lock skips the operation without returning an error.
func WithAdvisoryLock(ctx context.Context, pool *pgxpool.Pool, name string, wait bool, operation func(*pgxpool.Conn) error) (err error) {
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("acquire connection for %s: %w", name, err)
	}
	if wait {
		_, err = conn.Exec(ctx, `select pg_advisory_lock(hashtext($1))`, name)
	} else {
		var acquired bool
		err = conn.QueryRow(ctx, `select pg_try_advisory_lock(hashtext($1))`, name).Scan(&acquired)
		if err == nil && !acquired {
			conn.Release()
			return ctx.Err()
		}
	}
	if err != nil {
		// An interrupted acknowledgement does not tell us whether PostgreSQL
		// already granted the session lock.
		return errors.Join(fmt.Errorf("acquire advisory lock %s: %w", name, err), DiscardSession(conn))
	}
	defer func() {
		if unlockErr := ReleaseAdvisoryLock(ctx, conn, `select pg_advisory_unlock(hashtext($1))`, name); unlockErr != nil {
			err = errors.Join(err, fmt.Errorf("release advisory lock %s: %w", name, unlockErr))
		}
	}()
	if err = ctx.Err(); err != nil {
		return err
	}
	return operation(conn)
}

// ReleaseAdvisoryLock consumes the connection. The statement must return the
// boolean from pg_advisory_unlock for the same key(s) used at acquisition.
func ReleaseAdvisoryLock(ctx context.Context, conn *pgxpool.Conn, statement string, args ...any) error {
	if err := unlockSession(ctx, conn, statement, args...); err != nil {
		return errors.Join(err, DiscardSession(conn))
	}
	conn.Release()
	return nil
}

func unlockSession(ctx context.Context, conn schemaQueryer, statement string, args ...any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	unlockCtx, cancel := context.WithTimeout(ctx, advisoryUnlockTimeout)
	defer cancel()
	var unlocked bool
	if err := conn.QueryRow(unlockCtx, statement, args...).Scan(&unlocked); err != nil {
		return fmt.Errorf("unlock database session: %w", err)
	}
	if !unlocked {
		return errors.New("advisory lock was not held by the session")
	}
	return unlockCtx.Err()
}

// DiscardSession removes an uncertain session from the pool before closing it.
// pgx may already have started asynchronous cleanup on a cancelled query.
func DiscardSession(conn *pgxpool.Conn) error {
	raw := conn.Hijack()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	err := raw.Close(ctx)
	select {
	case <-raw.PgConn().CleanupDone():
		return err
	case <-ctx.Done():
		closeErr := raw.PgConn().Conn().Close()
		if errors.Is(closeErr, net.ErrClosed) {
			closeErr = nil
		}
		return errors.Join(err, fmt.Errorf("close discarded database session: %w", ctx.Err()), closeErr)
	}
}
