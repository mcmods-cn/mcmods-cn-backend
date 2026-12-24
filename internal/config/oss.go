package config

import (
	"sync"
	"sync/atomic"
	"time"
)

// Shared by every Server and worker created from one application Config.
type OSSAvailability struct {
	Check sync.Mutex
	// Switch only spans commit and publication. Readers never wait for network checks or pool acquisition.
	Switch   sync.RWMutex
	snapshot atomic.Pointer[OSSHealth]
}
type OSSHealth struct {
	State     string    `json:"state"`
	CheckedAt time.Time `json:"checkedAt"`
	Revision  [32]byte  `json:"-"`
}

func (g *OSSAvailability) Publish(state string, revision [32]byte) {
	if g != nil {
		g.snapshot.Store(&OSSHealth{state, time.Now().UTC(), revision})
	}
}
func (g *OSSAvailability) Health() OSSHealth {
	if g == nil {
		return OSSHealth{State: "unconfigured"}
	}
	if v := g.snapshot.Load(); v != nil && time.Since(v.CheckedAt) < time.Minute {
		return *v
	}
	return OSSHealth{State: "read_error"}
}
func (g *OSSAvailability) Blocked() bool {
	return g.Health().Blocked()
}

func (health OSSHealth) Blocked() bool {
	switch health.State {
	case "ready", "disabled", "unconfigured":
		return false
	}
	return true
}
