package flight

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

func TestF03WaitersOwnFlight(t *testing.T) {
	var g Group
	var calls atomic.Int32
	first, leave := context.WithCancel(t.Context())
	entered, release := make(chan struct{}), make(chan struct{})
	load := func(work context.Context) (any, error) {
		if calls.Add(1) == 1 {
			close(entered)
		}
		select {
		case <-work.Done():
			return nil, work.Err()
		case <-release:
			return 42, nil
		}
	}
	a, b := make(chan error, 1), make(chan error, 1)
	go func() { _, e := g.Do(first, "query", time.Second, load); a <- e }()
	<-entered
	go func() {
		v, e := g.Do(t.Context(), "query", time.Second, load)
		if v != 42 {
			e = errors.New("lost surviving result")
		}
		b <- e
	}()
	end := time.Now().Add(time.Second)
	for {
		g.mu.Lock()
		ok := g.active["query"] != nil && g.active["query"].readers == 2
		g.mu.Unlock()
		if ok {
			break
		}
		if time.Now().After(end) {
			t.Fatal("second waiter did not attach")
		}
		time.Sleep(time.Millisecond)
	}
	leave()
	if !errors.Is(<-a, context.Canceled) {
		t.Fatal("first reader blocked")
	}
	close(release)
	if e := <-b; e != nil || calls.Load() != 1 {
		t.Fatal(e, calls.Load())
	}
	g.Close()
}
func TestF03OrphanAndShutdown(t *testing.T) {
	var g Group
	started, stopped := make(chan bool), make(chan bool)
	go func() {
		_, _ = g.Do(t.Context(), "work", time.Minute, func(ctx context.Context) (any, error) {
			close(started)
			<-ctx.Done()
			close(stopped)
			return nil, ctx.Err()
		})
	}()
	<-started
	g.Close()
	select {
	case <-stopped:
	default:
		t.Fatal("close did not join load")
	}
	if _, e := g.Do(t.Context(), "late", time.Minute, nil); !errors.Is(e, context.Canceled) {
		t.Fatal(e)
	}
}
