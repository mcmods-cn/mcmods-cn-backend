// Package flight shares a bounded operation while at least one reader needs it.
package flight

import (
	"context"
	"errors"
	"mcmods-cn-backend/internal/lifecycle"
	"sync"
	"time"
)

var ErrBusy = errors.New("cache origin concurrency exhausted")

type call struct {
	done    chan struct{}
	cancel  context.CancelFunc
	readers int
	value   any
	err     error
}
type Group struct {
	mu      sync.Mutex
	active  map[string]*call
	root    context.Context
	stop    context.CancelFunc
	closed  bool
	running int
	wg      sync.WaitGroup
}

func (g *Group) Forget(key string) { g.mu.Lock(); delete(g.active, key); g.mu.Unlock() }
func (g *Group) Close() {
	g.mu.Lock()
	g.closed = true
	if g.stop != nil {
		g.stop()
	}
	g.mu.Unlock()
	g.wg.Wait()
}
func (g *Group) Do(ctx context.Context, key string, timeout time.Duration, load func(context.Context) (any, error)) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	g.mu.Lock()
	if g.closed {
		g.mu.Unlock()
		return nil, context.Canceled
	}
	if g.active == nil {
		g.active = map[string]*call{}
		g.root, g.stop = context.WithCancel(context.Background())
	}
	c := g.active[key]
	if c == nil {
		if g.running >= 64 {
			g.mu.Unlock()
			return nil, ErrBusy
		}
		work, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
		detach := context.AfterFunc(g.root, cancel)
		c = &call{done: make(chan struct{}), cancel: cancel}
		g.active[key] = c
		g.running++
		g.wg.Add(1)
		go func() {
			defer g.wg.Done()
			defer cancel()
			defer detach()
			c.err = lifecycle.Protect(func() error { var e error; c.value, e = load(work); return e })
			g.mu.Lock()
			g.running--
			if g.active[key] == c {
				delete(g.active, key)
			}
			close(c.done)
			g.mu.Unlock()
		}()
	}
	c.readers++
	g.mu.Unlock()
	select {
	case <-ctx.Done():
		g.mu.Lock()
		c.readers--
		if c.readers == 0 {
			if g.active[key] == c {
				delete(g.active, key)
			}
			c.cancel()
		}
		g.mu.Unlock()
		return nil, ctx.Err()
	case <-c.done:
		return c.value, c.err
	}
}
