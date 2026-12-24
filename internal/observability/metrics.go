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

	"crypto/rand"
	"github.com/jackc/pgx/v5/pgxpool"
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
	Local         func() Values
	global        atomic.Pointer[sample]
	leader, up    atomic.Bool
	active, short atomic.Int64
	counts        [6]atomic.Uint64
	buckets       [6]atomic.Uint64
	elapsed       atomic.Int64
}

var bounds = [...]time.Duration{10 * time.Millisecond, 50 * time.Millisecond, 250 * time.Millisecond, time.Second, 5 * time.Second, 30 * time.Second}

func (m *Metrics) Begin() func(int) {
	return m.BeginRequest(false)
}

func (m *Metrics) BeginRequest(stream bool) func(int) {
	start := time.Now()
	if !stream {
		m.short.Add(1)
	}
	m.active.Add(1)
	return func(status int) {
		elapsed := time.Since(start)
		m.active.Add(-1)
		if !stream {
			m.short.Add(-1)
		}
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
		now := time.Now()
		prev := m.global.Load()
		for _, prefix := range []string{"stream", "dlq_stream"} {
			if up, ok := v[prefix+"_sample_up"]; ok {
				key := prefix + "_last_success_seconds"
				if up == 1 {
					v[key] = float64(now.Unix())
				} else if prev != nil {
					v[key] = prev.values[key]
				} else {
					v[key] = 0
				}
			}
		}
		m.global.Store(&sample{v, now})
	}
	m.up.Store(err == nil)
}

type Collector func(context.Context, *pgxpool.Conn) (Values, error)

// Release the connection between samples. Export for less than the DB
// lease duration, measured from before the round trip (including pool wait).
func (m *Metrics) Run(ctx context.Context, pool *pgxpool.Pool, collect Collector) {
	owner := rand.Text()
	defer func() {
		m.leader.Store(false)
		m.up.Store(false)
		// On normal shutdown a waiting replica can take over at its next poll.
		// The owner check protects successors after an expired lease.
		release, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_, _ = pool.Exec(release, `delete from metrics_lease where singleton and owner=$1`, owner)
	}()
	for ctx.Err() == nil {
		check, cancel := context.WithTimeout(ctx, 3*time.Second)
		start := time.Now()
		conn, err := pool.Acquire(check)
		wait := 5 * time.Second
		if err == nil {
			tag, claimErr := conn.Exec(check, `insert into metrics_lease(singleton,owner,expires_at) values(true,$1,clock_timestamp()+interval '30 seconds')
 on conflict(singleton) do update set owner=excluded.owner,expires_at=excluded.expires_at
 where metrics_lease.owner=excluded.owner or metrics_lease.expires_at<=clock_timestamp()`, owner)
			err = claimErr
			if err == nil && tag.RowsAffected() == 1 {
				v, e := collect(check, conn)
				if e == nil && time.Since(start) < 4*time.Second {
					m.store(v, nil)
					m.leader.Store(true)
					wait = 15 * time.Second
				} else {
					m.up.Store(false)
					m.leader.Store(false)
				}
			} else {
				m.leader.Store(false)
			}
			conn.Release()
		}
		cancel()
		if err != nil {
			m.up.Store(false)
			m.leader.Store(false)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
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
	fmt.Fprintf(w, "mcmods_http_short_in_flight %d\n", m.short.Load())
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
	leader := m.leader.Load() && s != nil && time.Since(s.at) < 25*time.Second
	valid := leader && m.up.Load()
	var last int64
	if s != nil {
		last = s.at.Unix()
		if valid {
			writeValues(w, "global_", s.values)
		}
	}
	fmt.Fprintf(w, "mcmods_snapshot_leader %g\nmcmods_snapshot_up %g\nmcmods_snapshot_last_success_seconds %d\n", Bool(leader), Bool(valid), last)
}
