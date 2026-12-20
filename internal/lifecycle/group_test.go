package lifecycle

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

func TestStopClaimQuiescesSchedulerAndJoinsInFlightPass(t *testing.T) {
	ctx, stop := context.WithTimeout(t.Context(), 4*time.Second)
	defer stop()
	var ready atomic.Bool
	g := New(1, 2, ready.Load)
	active, release := make(chan struct{}, 2), make(chan struct{})
	for _, name := range []string{"a", "b"} {
		g.Register(name, func(ctx context.Context) error {
			Go(ctx, func() {
				Run(ctx, func() {
					active <- struct{}{}
					select {
					case <-release:
					case <-ctx.Done():
						t.Error("task canceled early")
					}
				})
			})
			return nil
		})
	}
	if err := g.Start(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case <-active:
		t.Fatal("claimed while unavailable")
	case <-time.After(250 * time.Millisecond):
	}
	ready.Store(true)
	select {
	case <-active:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	g.StopClaim()
	g.StopClaim()
	short, cancel := context.WithTimeout(ctx, time.Millisecond)
	defer cancel()
	if !errors.Is(g.Wait(short), context.DeadlineExceeded) {
		t.Fatal("wait did not join running job")
	}
	close(release)
	if err := g.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	if len(active) != 0 {
		t.Fatal("waiting scheduler admitted during shutdown")
	}
}

func TestFailedStartStopsRegisteredLoops(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	g := New(1, 1, nil)
	g.Register("started", func(ctx context.Context) error { Go(ctx, func() { <-Stopping(ctx) }); return nil })
	fail := errors.New("failed")
	g.Register("broken", func(context.Context) error { return fail })
	g.Register("skipped", func(context.Context) error { t.Fatal("startup continued after failure"); return nil })
	if !errors.Is(g.Start(ctx), fail) {
		t.Fatal("missing start error")
	}
	if err := g.Wait(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestStartRecoveryWaitsForReadinessAndRunsOnce(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	var ready atomic.Bool
	group := New(1, 1, ready.Load)
	var calls atomic.Int32
	group.Register("recovery", func(ctx context.Context) error {
		return StartRecovery(ctx, "recover", 0, func(context.Context) error {
			if !ready.Load() {
				t.Error("initial recovery ran before readiness")
			}
			calls.Add(1)
			return nil
		})
	})
	if err := group.Start(ctx); err != nil {
		t.Fatal(err)
	}
	ready.Store(true)
	if err := group.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	group.StopClaim()
	if calls.Load() != 1 {
		t.Fatal(calls.Load())
	}
	sentinel := errors.New("standalone startup failure")
	if err := StartRecovery(ctx, "recover", 0, func(context.Context) error { return sentinel }); !errors.Is(err, sentinel) {
		t.Fatal(err)
	}
}
