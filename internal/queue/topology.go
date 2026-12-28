package queue

import (
	"errors"
	"mcmods-cn-backend/internal/config"
)

var ErrMigrationRequired = errors.New("queue topology change requires stopped dispatch and offline reconciliation")

func (c *Client) StartupError() error  { return c.startupErr }
func (c *Client) DispatchFrozen() bool { c.mu.RLock(); defer c.mu.RUnlock(); return c.frozen }
func (c *Client) FreezeDispatch(frozen bool) {
	c.mu.Lock()
	changed := c.frozen != frozen
	c.frozen = frozen
	if changed {
		c.notifyCapacityLocked()
	}
	c.mu.Unlock()
	if changed {
		c.RecheckClaims()
	}
}

// A different endpoint cannot be proved to refer to the same data domain.
// Credential rotation on the same endpoints is safe.
func (c *Client) CheckTopology(next config.NATSConfig) error {
	c.mu.RLock()
	prev := c.cfg
	c.mu.RUnlock()
	next = NormalizeConfig(next)
	if !prev.Enabled {
		if next.Enabled && next.JetStream.Enabled {
			return ErrMigrationRequired
		}
		return nil
	}
	if !next.Enabled || RedactURL(next.URL) != RedactURL(prev.URL) || prev.SubjectPrefix != next.SubjectPrefix ||
		prev.JetStream.MaxDeliver != next.JetStream.MaxDeliver || prev.JetStream.AckWait != next.JetStream.AckWait || prev.JetStream.Enabled != next.JetStream.Enabled || prev.JetStream.Stream != next.JetStream.Stream || len(prev.Tasks) != len(next.Tasks) {
		return ErrMigrationRequired
	}
	for _, task := range prev.Tasks {
		t, ok := findTask(next.Tasks, task.Code)
		if !ok || t.Subject != task.Subject || t.QueueGroup != task.QueueGroup || t.MaxConcurrent != task.MaxConcurrent {
			return ErrMigrationRequired
		}
	}
	return nil
}
