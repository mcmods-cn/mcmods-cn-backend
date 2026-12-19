package httpapi

import (
	"context"
	"fmt"
	"log"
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
	statements := logCleanupStatements(retention, logCleanupBatchSize)
	for round := 0; round < logRetentionMaxRounds && runCtx.Err() == nil; round++ {
		fullBatch := false
		for _, statement := range statements {
			tag, executeErr := connection.Exec(runCtx, statement.SQL, statement.Args...)
			if executeErr != nil {
				return fmt.Errorf("clean %s logs: %w", statement.Label, executeErr)
			}
			rows := tag.RowsAffected()
			deleted[statement.Label] += rows
			if rows == logCleanupBatchSize {
				fullBatch = true
			}
		}
		if !fullBatch {
			return nil
		}
	}
	if err = runCtx.Err(); err != nil {
		return fmt.Errorf("log retention run budget: %w", err)
	}
	return nil
}
