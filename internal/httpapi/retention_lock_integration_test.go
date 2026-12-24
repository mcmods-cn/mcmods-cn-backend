package httpapi

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestRetentionWorkersDiscardSessionsOnFalseUnlockIntegration(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	base := newOCT02IsolatedDatabase(t, ctx)
	for _, kind := range []string{"activity", "logs"} {
		t.Run(kind, func(t *testing.T) {
			cfg := base.Config()
			cfg.MinConns, cfg.MaxConns = 0, 1
			cfg.ConnConfig.RuntimeParams["search_path"] = "pg_temp, pg_catalog"
			pool, err := pgxpool.NewWithConfig(ctx, cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer pool.Close()
			pid := func() uint32 {
				t.Helper()
				var id uint32
				if err := pool.QueryRow(ctx, `select pg_backend_pid()`).Scan(&id); err != nil {
					t.Fatal(err)
				}
				return id
			}
			// Revoke the real session lock during the policy read. The final
			// unlock will succeed as SQL but must return false.
			if _, err = pool.Exec(ctx, `create temporary view system_settings as
				select key, 1::bigint as revision, jsonb_build_object('enabled',false) as value
				from (values ('logs.retention'),('activity.retention')) as policies(key)
				where pg_advisory_unlock(hashtext(case key when 'logs.retention'
					then 'mcmods-log-retention' else 'mcmods-activity-retention' end))`); err != nil {
				t.Fatal(err)
			}
			before := pid()
			if kind == "activity" {
				NewActivityRetentionWorker(pool).prune(ctx)
			} else {
				_, err = NewLogRetentionWorker(pool).pruneWithError(ctx)
				if err == nil || !strings.Contains(err.Error(), "not held") {
					t.Fatalf("log retention suppressed unlock failure: %v", err)
				}
			}
			if pid() == before {
				t.Fatal("retention worker reused the invalidated session")
			}
		})
	}
}
