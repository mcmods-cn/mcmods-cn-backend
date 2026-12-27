// Package lifecycle separates scheduler admission from the lifetime of work
// which has already been claimed (including its commit and lease heartbeat).
package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"time"
)

type Worker interface {
	Start(context.Context) error
	StopClaim()
	Wait(context.Context) error
}

type registration struct {
	name  string
	start func(context.Context) error
}

type Group struct {
	entries   []registration
	ready     func() bool
	slots     chan struct{}
	probes    int
	stopped   chan struct{}
	done      chan struct{}
	once      sync.Once
	startOnce sync.Once
	startErr  error
	wg        sync.WaitGroup
}

var _ Worker = (*Group)(nil)

func New(concurrency, probes int, ready func() bool) *Group {
	if concurrency <= 0 {
		concurrency = 3
	}
	if probes <= 0 {
		probes = 32
	}
	return &Group{ready: ready, slots: make(chan struct{}, concurrency), probes: probes, stopped: make(chan struct{}), done: make(chan struct{})}
}

// Register is called during construction, before Start.
func (g *Group) Register(name string, start func(context.Context) error) {
	g.entries = append(g.entries, registration{name, start})
}
func (g *Group) Names() []string {
	names := make([]string, 0, len(g.entries))
	for _, e := range g.entries {
		names = append(names, e.name)
	}
	return names
}

type scopeKey struct{}
type scope struct {
	group  *Group
	claims context.Context
}

func from(ctx context.Context) *scope {
	s, _ := ctx.Value(scopeKey{}).(*scope)
	return s
}
func (g *Group) Start(ctx context.Context) error {
	g.startOnce.Do(func() {
		claims, stop := context.WithCancel(ctx)
		ctx = context.WithValue(ctx, scopeKey{}, &scope{g, claims})
		go func() {
			select {
			case <-g.stopped:
			case <-ctx.Done():
				g.StopClaim()
			}
			stop()
		}()
		for _, entry := range g.entries {
			select {
			case <-g.stopped:
				g.startErr = errors.New("worker startup stopped")
			default:
				g.startErr = ctx.Err()
			}
			if g.startErr == nil {
				g.startErr = Protect(func() error { return entry.start(ctx) })
			}
			if g.startErr != nil {
				g.startErr = fmt.Errorf("start %s: %w", entry.name, g.startErr)
				g.StopClaim()
				break
			}
		}
		// All top-level goroutines are registered by this point. Nested work
		// joins its parent before the parent's function returns.
		go func() { g.wg.Wait(); close(g.done) }()
	})
	return g.startErr
}

func (g *Group) StopClaim() { g.once.Do(func() { close(g.stopped) }) }
func (g *Group) Wait(ctx context.Context) error {
	select {
	case <-g.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

var Recovered atomic.Uint64

// Protect isolates independent invocations. Never log panic values or task bodies.
func Protect(fn func() error) (err error) {
	defer func() {
		if recover() != nil {
			Recovered.Add(1)
			slog.Error("worker panic", "error_code", "worker_panic")
			err = errors.New("worker panic")
		}
	}()
	return fn()
}
func isolated(run func()) { _ = Protect(func() error { run(); return nil }) }
func Go(ctx context.Context, run func()) {
	if s := from(ctx); s != nil {
		s.group.wg.Go(func() { isolated(run) })
	} else {
		go isolated(run)
	}
}

// Stopping wakes idle pollers immediately without canceling a running job.
func Stopping(ctx context.Context) <-chan struct{} {
	if s := from(ctx); s != nil {
		return s.claims.Done()
	}
	return ctx.Done()
}
func CanClaim(ctx context.Context) bool {
	if ctx.Err() != nil {
		return false
	}
	if s := from(ctx); s != nil {
		select {
		case <-s.group.stopped:
			return false
		default:
		}
		return s.group.ready == nil || s.group.ready()
	}
	return true
}
func ProbeBudget(ctx context.Context) int {
	if s := from(ctx); s != nil {
		return s.group.probes
	}
	return 32
}

// Run bounds concurrent scheduled passes. Recheck after waiting for a slot.
// A dependency outage pauses this pass instead of losing a daily invocation.
func Run(ctx context.Context, run func()) bool {
	s := from(ctx)
	if s == nil {
		if ctx.Err() != nil {
			return false
		}
		isolated(run)
		return true
	}
	timer := time.NewTimer(rand.N(200 * time.Millisecond))
	defer timer.Stop()
	for {
		select {
		case <-Stopping(ctx):
			return false
		case <-timer.C:
		}
		if CanClaim(ctx) {
			select {
			case <-Stopping(ctx):
				return false
			case s.group.slots <- struct{}{}:
			}
			if CanClaim(ctx) {
				defer func() { <-s.group.slots }()
				isolated(run)
				return true
			}
			<-s.group.slots
		}
		timer.Reset(250*time.Millisecond + rand.N(250*time.Millisecond))
	}
}

// StartRecovery runs the first reconciliation under the same readiness,
// jitter and concurrency policy as subsequent passes. Standalone callers
// without a Group keep synchronous startup error reporting.
func StartRecovery(ctx context.Context, name string, interval time.Duration, reconcile func(context.Context) error) error {
	managed := from(ctx) != nil
	var firstErr error
	if !managed {
		firstErr = Protect(func() error { return reconcile(ctx) })
		if interval <= 0 {
			return firstErr
		}
	}
	Go(ctx, func() {
		pass := func() {
			if err := reconcile(ctx); err != nil {
				slog.Error("worker recovery failed", "worker", name, "error_code", "recovery_failed")
			}
		}
		if managed && !Run(ctx, pass) {
			return
		}
		if interval <= 0 {
			return
		}
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-Stopping(ctx):
				return
			case <-ticker.C:
				if !Run(ctx, pass) {
					return
				}
			}
		}
	})
	return firstErr
}
