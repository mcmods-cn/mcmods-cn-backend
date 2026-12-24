package httpapi

import (
	"context"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"mcmods-cn-backend/internal/config"
	"mcmods-cn-backend/internal/database"
	"mcmods-cn-backend/tools/testing/postgrestarget"
)

type httpTestRunner struct{ *testing.M }
type httpDatabaseFixture struct {
	target   string
	once     sync.Once
	admin    *pgxpool.Pool
	identity auditT002DatabaseIdentity
	err      error
}

var httpTestDatabase httpDatabaseFixture

func TestMain(m *testing.M) { os.Exit(config.RunIntegrationTests(httpTestRunner{m})) }

// Entered only after the provisioner, process identity and URLs have passed
// validation. No later test environment override may authorize a new target.
func (r httpTestRunner) Run() int {
	if os.Getenv("MCMODS_RUN_DB_INTEGRATION") == "1" {
		httpTestDatabase.target = os.Getenv("MCMODS_TEST_DATABASE_URL")
		fmt.Fprintln(os.Stderr, "HTTP PostgreSQL fixtures enabled by MCMODS_RUN_DB_INTEGRATION=1")
	} else if os.Getenv("MCMODS_RUN_ACTIVITY_LOAD") != "1" {
		// A validated endpoint alone does not opt the HTTP suite into integration work.
		if err := os.Unsetenv("MCMODS_TEST_DATABASE_URL"); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
	}
	code := r.M.Run()
	if err := httpTestDatabase.close(); err != nil {
		fmt.Fprintln(os.Stderr, "HTTP test template cleanup:", err)
		return 1
	}
	return code
}

func (f *httpDatabaseFixture) config(t *testing.T, requested *pgxpool.Config) *pgxpool.Config {
	t.Helper()
	if f.target == "" {
		t.Skip("HTTP database fixture requires MCMODS_RUN_DB_INTEGRATION=1 and a registered PostgreSQL target")
	}
	cfg, err := postgrestarget.ParseSingleLoopback(f.target)
	if err != nil {
		t.Fatal(err)
	}
	if requested != nil && requested.ConnString() != cfg.ConnString() {
		t.Fatal("HTTP fixture target differs from registered database")
	}
	return cfg
}

func (f *httpDatabaseFixture) template(t *testing.T, ctx context.Context, cfg *pgxpool.Config) auditT002DatabaseIdentity {
	t.Helper()
	f.once.Do(func() {
		start := time.Now()
		f.admin, f.err = pgxpool.NewWithConfig(ctx, cfg)
		if f.err != nil {
			return
		}
		id, err := createAuditT002OwnedDatabase(ctx, f.admin, test018DatabaseScope)
		if err != nil {
			f.err = err
			return
		}
		f.identity = id
		scoped := cfg.Copy()
		scoped.ConnConfig.Database = id.Name
		pool, err := pgxpool.NewWithConfig(ctx, scoped)
		if err != nil {
			f.err = err
			return
		}
		f.err = database.Initialize(ctx, pool)
		pool.Close()
		if f.err != nil {
			return
		}
		_, f.err = f.admin.Exec(ctx, "alter database "+pgx.Identifier{id.Name}.Sanitize()+" allow_connections false")
		t.Logf("HTTP database template initialized in %s", time.Since(start))
	})
	if f.err != nil {
		t.Fatal(f.err)
	}
	return f.identity
}

func (f *httpDatabaseFixture) close() error {
	if f.admin == nil {
		return nil
	}
	defer f.admin.Close()
	if f.identity.OID == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return dropAuditT002OwnedDatabase(ctx, f.admin, test018DatabaseScope, f.identity)
}
