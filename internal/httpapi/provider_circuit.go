package httpapi

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Only trusted provider clients call this wrapper. URL validation, pinned
// dialing, redirect policy, timeouts and response caps remain with the caller.
var providerCircuits = providerBreakers{now: time.Now, origins: make(map[string]*providerCircuit)}
var errProviderCoolingDown = errors.New("external provider is temporarily unavailable")

const (
	maxProviderOrigins = 256
	providerSlow       = 15 * time.Second
	providerCooldown   = 30 * time.Second
	providerFailures   = 3
)

type providerBreakers struct {
	mu      sync.Mutex
	now     func() time.Time
	origins map[string]*providerCircuit
}
type providerCircuit struct {
	failures, active    int
	generation          uint64
	openUntil, lastUsed time.Time
	trial               bool
}

func (b *providerBreakers) begin(origin string) (func(bool, bool), error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	c := b.origins[origin]
	if c == nil {
		if len(b.origins) >= maxProviderOrigins {
			var oldest string
			for name, v := range b.origins {
				if v.active == 0 && !v.openUntil.After(now) && (oldest == "" || v.lastUsed.Before(b.origins[oldest].lastUsed)) {
					oldest = name
				}
			}
			if oldest == "" {
				return nil, errProviderCoolingDown
			}
			delete(b.origins, oldest)
		}
		c = &providerCircuit{}
		b.origins[origin] = c
	}
	if c.trial || c.openUntil.After(now) {
		return nil, errProviderCoolingDown
	}
	c.trial = !c.openUntil.IsZero()
	generation := c.generation
	c.active++
	c.lastUsed = now
	return func(failed, canceled bool) {
		b.mu.Lock()
		defer b.mu.Unlock()
		c.active--
		if generation != c.generation {
			return
		}
		c.trial = false
		if canceled {
			return
		}
		ended := b.now()
		c.lastUsed = ended
		if failed || ended.Sub(now) >= providerSlow {
			c.failures++
			if c.failures >= providerFailures {
				c.openUntil = ended.Add(providerCooldown)
				c.generation++
			}
			return
		}
		c.failures = 0
		c.openUntil = time.Time{}
	}, nil
}

type providerResponseBody struct {
	io.ReadCloser
	readFailed atomic.Bool
	once       sync.Once
	finish     func(bool)
}

func (b *providerResponseBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		b.readFailed.Store(true)
	}
	return n, err
}
func (b *providerResponseBody) Close() error {
	err := b.ReadCloser.Close()
	b.once.Do(func() { b.finish(err != nil || b.readFailed.Load()) })
	return err
}

func doProviderRequest(client *http.Client, req *http.Request) (*http.Response, error) {
	finish, err := providerCircuits.begin(strings.ToLower(req.URL.Scheme + "://" + req.URL.Host))
	if err != nil {
		return nil, err
	}
	canceled := func() bool { return errors.Is(req.Context().Err(), context.Canceled) }
	response, err := client.Do(req)
	if err != nil {
		// Client.Do returns both a response and an error when CheckRedirect
		// rejects a hop. This is a local policy decision, independent of
		// upstream availability. Leave the origin's failure count unchanged.
		finish(true, canceled() || response != nil)
		return response, err
	}
	// Include stalled response bodies, not just the time to receive headers.
	response.Body = &providerResponseBody{ReadCloser: response.Body, finish: func(failed bool) {
		finish(failed || response.StatusCode == http.StatusTooManyRequests || response.StatusCode >= 500, canceled())
	}}
	return response, nil
}
