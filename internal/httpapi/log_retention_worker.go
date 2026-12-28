package httpapi

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log"
	"slices"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"mcmods-cn-backend/internal/database"
	"mcmods-cn-backend/internal/lifecycle"
)

const (
	logRetentionInterval  = 10 * time.Minute
	logRetentionRunBudget = 30 * time.Second
	logRetentionMaxRounds = 32
)

type LogRetentionWorker struct {
	db *pgxpool.Pool
}

func NewLogRetentionWorker(db *pgxpool.Pool) *LogRetentionWorker {
	return &LogRetentionWorker{db: db}
}

func (worker *LogRetentionWorker) Start(ctx context.Context) {
	if worker == nil || worker.db == nil {
		return
	}
	lifecycle.Go(ctx, func() { worker.run(ctx) })
}

func (worker *LogRetentionWorker) run(ctx context.Context) {
	lifecycle.Run(ctx, func() { worker.prune(ctx) })
	ticker := time.NewTicker(logRetentionInterval)
	defer ticker.Stop()
	for {
		select {
		case <-lifecycle.Stopping(ctx):
			return
		case <-ticker.C:
			lifecycle.Run(ctx, func() { worker.prune(ctx) })
		}
	}
}

func (worker *LogRetentionWorker) prune(ctx context.Context) map[string]int64 {
	deleted, err := worker.pruneWithError(ctx)
	if err != nil {
		log.Printf("background log retention cleanup failed: %v", err)
	}
	return deleted
}

func (worker *LogRetentionWorker) pruneWithError(ctx context.Context) (map[string]int64, error) {
	deleted := map[string]int64{}
	if worker == nil || worker.db == nil {
		return deleted, nil
	}
	runCtx, cancel := context.WithTimeout(ctx, logRetentionRunBudget)
	defer cancel()
	err := database.WithAdvisoryLock(runCtx, worker.db, "mcmods-log-retention", false, func(connection *pgxpool.Conn) error {
		return pruneLogs(runCtx, connection, deleted)
	})
	return deleted, err
}

func pruneLogs(runCtx context.Context, connection *pgxpool.Conn, deleted map[string]int64) error {
	retention, err := loadLogRetentionConfig(runCtx, connection)
	if err != nil {
		return err
	}
	if !retention.Enabled {
		return nil
	}
	result := newLogCleanupResult()
	result.Deleted = deleted
	return runLogBatches(runCtx, connection, logCleanupStatements(retention, logCleanupBatchSize), &result)
}

var errLogRetentionConflict = errors.New("log policy changed")

type logCleanupResult struct {
	RunID           string             `json:"runId"`
	Config          logRetentionConfig `json:"config"`
	Deleted         map[string]int64   `json:"deleted"`
	Failed          []string           `json:"failedCategories"`
	RemainingCounts map[string]int64   `json:"remainingCounts"`
	Remaining       map[string]bool    `json:"remaining"`
	Disabled        bool               `json:"disabled"`
	HasMore         bool               `json:"hasMore"`
}

func newLogCleanupResult() logCleanupResult {
	return logCleanupResult{RunID: rand.Text(), Deleted: map[string]int64{}, Failed: []string{}, Remaining: map[string]bool{}, RemainingCounts: map[string]int64{}}
}
func runLogBatches(ctx context.Context, connection *pgxpool.Conn, pending []logCleanupStatement, out *logCleanupResult) error {
	var failures []error
	for _, stmt := range pending {
		out.Remaining[stmt.Label] = true
	}
	for round := 0; round < logRetentionMaxRounds && len(pending) > 0; round++ {
		next := make([]logCleanupStatement, 0, len(pending))
		for _, stmt := range pending {
			if err := ctx.Err(); err != nil {
				return errors.Join(append(failures, err)...)
			}
			tag, err := connection.Exec(ctx, stmt.SQL, stmt.Args...)
			if err != nil {
				out.Failed = append(out.Failed, stmt.Label)
				failures = append(failures, fmt.Errorf("clean %s logs: %w", stmt.Label, err))
				if connection.Conn().IsClosed() {
					return errors.Join(failures...)
				}
				continue
			}
			rows := tag.RowsAffected()
			out.Deleted[stmt.Label] += rows
			out.Remaining[stmt.Label] = rows == logCleanupBatchSize
			if rows == logCleanupBatchSize {
				next = append(next, stmt)
			}
		}
		pending = next
	}
	out.HasMore = len(pending) > 0 || len(failures) > 0
	return errors.Join(failures...)
}

// Only manual runs request a backlog estimate. Cap each index probe at one
// batch plus one and include rows skipped due to locks. -1 means unavailable.
func measureLogBacklog(ctx context.Context, conn *pgxpool.Conn, statements []logCleanupStatement, out *logCleanupResult) error {
	var errs []error
	out.HasMore = len(out.Failed) > 0
	for _, stmt := range statements {
		out.RemainingCounts[stmt.Label] = -1
		out.Remaining[stmt.Label] = true
	}
	for _, stmt := range statements {
		if ctx.Err() != nil || conn.Conn().IsClosed() {
			out.HasMore = true
			return errors.Join(append(errs, errors.New("cleanup deadline or connection lost"))...)
		}
		var n int64
		where := "created_at < now()-make_interval(days=>$1::int)"
		if stmt.Table == "app_logs" {
			where = "category=$1 and created_at < now()-make_interval(days=>$2::int)"
		}
		args := append([]any{}, stmt.Args[:len(stmt.Args)-1]...)
		err := conn.QueryRow(ctx, "select count(*) from (select 1 from "+stmt.Table+" where "+where+" limit "+strconv.Itoa(logCleanupBatchSize+1)+") pending", args...).Scan(&n)
		if err != nil {
			errs = append(errs, err)
			out.HasMore = true
			if !slices.Contains(out.Failed, stmt.Label) {
				out.Failed = append(out.Failed, stmt.Label)
			}
			continue
		}
		out.RemainingCounts[stmt.Label] = n
		out.Remaining[stmt.Label] = n > 0
		out.HasMore = out.HasMore || n > 0
	}
	return errors.Join(errs...)
}
