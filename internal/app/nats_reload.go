package app

import (
	"context"
	"log/slog"
	"math/rand/v2"
	"mcmods-cn-backend/internal/lifecycle"
	"time"
)

// Control-plane reads use the primary pool and continue when task claims stop
// due to an outage. Never hold a pool slot while preparing a broker connection.
func (r *applicationRuntime) startNATSReload(ctx context.Context) {
	hints := make(chan struct{}, 1)
	_ = r.queue.SubscribeBroadcast("config.nats", func(context.Context, string, []byte) {
		select {
		case hints <- struct{}{}:
		default:
		}
	})
	lifecycle.Go(ctx, func() {
		timer := time.NewTimer(0)
		defer timer.Stop()
		for {
			select {
			case <-lifecycle.Stopping(ctx):
				return
			case <-timer.C:
			case <-hints:
			}
			check, cancel := context.WithTimeout(ctx, 12*time.Second)
			if err := r.api.ReloadNATS(check); err != nil && ctx.Err() == nil {
				slog.Warn("NATS revision check failed; queue dispatch paused")
			}
			cancel()
			timer.Reset(4*time.Second + rand.N(2*time.Second))
		}
	})
}
