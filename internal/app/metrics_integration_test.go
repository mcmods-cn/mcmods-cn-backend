package app

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"mcmods-cn-backend/internal/config"
	"mcmods-cn-backend/internal/httpapi"
	"mcmods-cn-backend/internal/observability"
)

func TestStartupMetricsIndependentOfDependencies(t *testing.T) {
	startup := httpapi.NewProbeServer(config.Config{})
	m := &observability.Metrics{Local: startup.ProcessMetrics}
	w := httptest.NewRecorder()
	m.ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
	if w.Code != 200 || !strings.Contains(w.Body.String(), "mcmods_ready 0") {
		t.Fatal(w)
	}
}

func TestGlobalMetricsLeadershipIntegration(t *testing.T) {
	cfg, _ := integrationRuntimeConfig(t, "api")
	one, err := pgxpool.ParseConfig(cfg.DB.URL)
	if err != nil {
		t.Fatal(err)
	}
	one.MaxConns = 1
	db, err := pgxpool.NewWithConfig(t.Context(), one)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	server := httpapi.NewProbeServer(cfg)
	start := func() (*observability.Metrics, context.CancelFunc) {
		ctx, cancel := context.WithCancel(t.Context())
		m := &observability.Metrics{}
		done := make(chan struct{})
		go func() { defer close(done); m.Run(ctx, db, server.CollectGlobal) }()
		return m, func() { cancel(); <-done }
	}
	scrape := func(m *observability.Metrics) string {
		w := httptest.NewRecorder()
		m.ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
		return w.Body.String()
	}
	wait := func(m *observability.Metrics) {
		t.Helper()
		for end := time.Now().Add(9 * time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
			body := scrape(m)
			if strings.Contains(body, "mcmods_snapshot_up 1") && strings.Contains(body, "mcmods_global_outbox_pending ") {
				return
			}
		}
		t.Fatal(scrape(m))
	}
	a, stopA := start()
	defer stopA()
	wait(a)
	probe, cancel := context.WithTimeout(t.Context(), time.Second)
	if err := db.Ping(probe); err != nil {
		t.Fatal("metrics starved a single-connection pool", err)
	}
	cancel()
	b, stopB := start()
	defer stopB()
	time.Sleep(300 * time.Millisecond)
	if strings.Contains(scrape(b), "mcmods_global_") || !strings.Contains(scrape(b), "mcmods_snapshot_leader 0") {
		t.Fatal(scrape(b))
	}
	stopA()
	wait(b)
	if !strings.Contains(scrape(a), "mcmods_snapshot_up 0") || strings.Contains(scrape(a), "mcmods_global_") {
		t.Fatal("released leader still advertising a current sample")
	}
}
