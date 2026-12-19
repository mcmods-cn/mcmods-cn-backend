package app

import (
	"context"
	"errors"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"mcmods-cn-backend/internal/config"
	"mcmods-cn-backend/internal/runtimelog"
)

const shutdownBudget = 65 * time.Second

func Run() {
	runtimelog.Install()
	cfg := config.Load()
	if err := cfg.Validate(); err != nil {
		log.Fatalf("invalid configuration: %v", err)
	}
	signalCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// Charge interrupted initialization and its rollback to the same deadline.
	shutdownAt := make(chan time.Time, 1)
	context.AfterFunc(signalCtx, func() { shutdownAt <- time.Now().Add(shutdownBudget) })
	availability := newAvailabilityHandler(cfg)
	listener, err := net.Listen("tcp", cfg.Addr)
	if err != nil {
		log.Fatalf("http listen: %v", err)
	}
	requests, cancelRequests := context.WithCancel(context.Background())
	defer cancelRequests()
	availability.cancelRequests = cancelRequests
	server := &http.Server{Addr: cfg.Addr, Handler: availability,
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 30 * time.Second, IdleTimeout: 60 * time.Second,
		BaseContext: func(net.Listener) context.Context { return requests },
	}
	served := make(chan error, 1)
	go func() {
		log.Printf("mcmods-cn backend role=%s listening on %s", cfg.Role, cfg.Addr)
		err := server.Serve(listener)
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		served <- err
		stop()
	}()
	r, _, ready := waitForApplicationRuntime(signalCtx, cfg, availability)
	if ready {
		availability.completeInitialization(r.api)
		log.Printf("backend role=%s initialized", cfg.Role)
		<-signalCtx.Done()
	}
	stop()
	ctx, cancel := context.WithDeadline(context.Background(), <-shutdownAt)
	defer cancel()
	if err = drain(ctx, availability, server, r); err != nil {
		log.Printf("backend shutdown: %v", err)
	}
	if err = <-served; err != nil {
		log.Fatalf("http server: %v", err)
	}
}

// Every phase inherits the same hard deadline. Leave time for cancellation,
// final ACKs, buffered writes and closing the database pools.
func drain(ctx context.Context, h *availabilityHandler, server *http.Server, r *applicationRuntime) error {
	h.reportIssue("shutdown", "draining", "backend is draining")
	if r != nil {
		r.stopClaim()
	}
	httpCtx, stop := context.WithTimeout(ctx, 20*time.Second)
	err := server.Shutdown(httpCtx)
	stop()
	if err != nil {
		if h.cancelRequests != nil {
			h.cancelRequests()
		}
		err = errors.Join(err, server.Close())
		// Close only drops sockets. Join remaining handlers before their stores
		// are flushed, including deferred SSE lease releases.
		done := make(chan struct{})
		go func() { h.requests.Wait(); close(done) }()
		select {
		case <-done:
		case <-ctx.Done():
			err = errors.Join(err, ctx.Err())
		}
	}
	if r == nil {
		return err
	}
	return errors.Join(err, r.close(ctx))
}

func (r *applicationRuntime) stopClaim() {
	r.accepting.Store(false)
	r.api.BeginDrain()
	if r.workers != nil {
		r.workers.StopClaim()
	}
	r.queue.StopClaim()
}

func (r *applicationRuntime) wait(ctx context.Context) error {
	if r.workers != nil {
		if err := r.workers.Wait(ctx); err != nil {
			return err
		}
	}
	return r.queue.Wait(ctx)
}

func (r *applicationRuntime) close(ctx context.Context) error {
	r.stopClaim()
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, shutdownBudget)
		defer cancel()
	}
	// pgxpool.Close waits for borrowed connections and has no context. Keep the
	// ordered close sequence in one goroutine even if an uncooperative borrower
	// consumes the last part of the process grace period.
	result := make(chan error, 1)
	go func() {
		defer r.cancelServices()
		deadline, _ := ctx.Deadline()
		workCtx, stop := context.WithDeadline(ctx, deadline.Add(-min(10*time.Second, time.Until(deadline)/3)))
		err := r.wait(workCtx)
		stop()
		r.cancelWorkers()
		if err != nil {
			log.Printf("worker drain deadline reached, canceling unfinished work, task counters=%+v", r.queue.TaskRuns())
			r.queue.CancelWork()
			err = errors.Join(err, r.wait(ctx))
		}
		// HTTP and task producers have finished. Keep downstream stores alive for
		// buffered API records, activity, and the broker's final flush.
		err = errors.Join(err, r.api.Shutdown(ctx), r.activity.Close(ctx))
		err = errors.Join(err, r.queue.Drain(ctx))
		r.queue.Close()
		r.cancelServices()
		err = errors.Join(err, r.cache.Close())
		if r.workerDB != nil {
			r.workerDB.Close()
		}
		if r.activityDB != nil {
			r.activityDB.Close()
		}
		if r.db != nil {
			r.db.Close()
		}
		result <- err
	}()
	select {
	case err := <-result:
		return err
	case <-ctx.Done():
		r.cancelWorkers()
		r.cancelServices()
		return ctx.Err()
	}
}
