// Package observability exposes process measurements and the last elected
// database sample. Scraping never acquires a database or Redis connection.
package observability

import (
	"context"
	"fmt"
	"net/http"
	"runtime"
	"sort"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"mcmods-cn-backend/internal/database"
)

type Values map[string]float64

func Bool(v bool) float64 {
	if v {
		return 1
	}
	return 0
}

type sample struct {
	values Values
	at     time.Time
}
type Metrics struct {
	Local      func() Values
	global     atomic.Pointer[sample]
	leader, up atomic.Bool
	active     atomic.Int64
	counts     [6]atomic.Uint64
	buckets    [6]atomic.Uint64
	elapsed    atomic.Int64
}

var bounds = [...]time.Duration{10 * time.Millisecond, 50 * time.Millisecond, 250 * time.Millisecond, time.Second, 5 * time.Second, 30 * time.Second}

func (m *Metrics) Begin() func(int) {
	start := time.Now()
	m.active.Add(1)
	return func(status int) {
		elapsed := time.Since(start)
		m.active.Add(-1)
		m.counts[min(5, max(0, status/100))].Add(1)
		m.elapsed.Add(int64(elapsed))
		for i, d := range bounds {
			if elapsed <= d {
				m.buckets[i].Add(1)
			}
		}
	}
}

func (m *Metrics) store(v Values, err error) {
	if err == nil {
		m.global.Store(&sample{v, time.Now()})
	}
	m.up.Store(err == nil)
}

type Collector func(context.Context, *pgxpool.Conn) (Values, error)

// One session per data domain holds the lease between samples. All queries
// use that session, so loss of the connection also fences the old collector.
func (m *Metrics) Run(ctx context.Context, pool *pgxpool.Pool, collect Collector) {
	for ctx.Err() == nil {
		err := database.WithAdvisoryLock(ctx, pool, "mcmods-global-metrics-v1", false, func(conn *pgxpool.Conn) error {
			m.leader.Store(true)
			defer m.leader.Store(false)
			ticker := time.NewTicker(15 * time.Second)
			defer ticker.Stop()
			for {
				check, cancel := context.WithTimeout(ctx, 3*time.Second)
				v, err := collect(check, conn)
				cancel()
				m.store(v, err)
				if err != nil {
					return err
				}
				select {
				case <-ctx.Done():
					return nil
				case <-ticker.C:
				}
			}
		})
		if err != nil {
			m.up.Store(false)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Second):
		}
	}
}

func writeValues(w http.ResponseWriter, prefix string, v Values) {
	names := make([]string, 0, len(v))
	for name := range v {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		fmt.Fprintf(w, "mcmods_%s%s %g\n", prefix, name, v[name])
	}
}
func (m *Metrics) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/metrics" {
		http.NotFound(w, r)
		return
	}
	if r.Method != "GET" && r.Method != "HEAD" {
		w.Header().Set("Allow", "GET, HEAD")
		w.WriteHeader(405)
		return
	}
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if r.Method == "HEAD" {
		return
	}
	fmt.Fprintf(w, "go_goroutines %d\nmcmods_http_in_flight %d\n", runtime.NumGoroutine(), m.active.Load())
	var count uint64
	for i := range m.counts {
		v := m.counts[i].Load()
		count += v
		fmt.Fprintf(w, "mcmods_http_requests_total{class=\"%dxx\"} %d\n", i, v)
	}
	fmt.Fprintln(w, "# TYPE mcmods_http_duration_seconds histogram")
	for i, d := range bounds {
		fmt.Fprintf(w, "mcmods_http_duration_seconds_bucket{le=\"%g\"} %d\n", d.Seconds(), m.buckets[i].Load())
	}
	fmt.Fprintf(w, "mcmods_http_duration_seconds_bucket{le=\"+Inf\"} %d\nmcmods_http_duration_seconds_count %d\nmcmods_http_duration_seconds_sum %g\n", count, count, time.Duration(m.elapsed.Load()).Seconds())
	if m.Local != nil {
		writeValues(w, "", m.Local())
	}
	s := m.global.Load()
	var last int64
	if s != nil {
		last = s.at.Unix()
		writeValues(w, "global_", s.values)
	}
	fmt.Fprintf(w, "mcmods_snapshot_leader %g\nmcmods_snapshot_up %g\nmcmods_snapshot_last_success_seconds %d\n", Bool(m.leader.Load()), Bool(m.up.Load() && m.leader.Load() && s != nil && time.Since(s.at) < 40*time.Second), last)
}
