package httpapi

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"mcmods-cn-backend/internal/config"
	"mcmods-cn-backend/internal/queue"
)

// The standby finishes both startup scans while the original claims are fresh.
// Only a subsequent tick can recover them. No broker or worker restart is used.
func TestSurvivingReplicaRecoversImportsAndFencesOldAttemptsIntegration(t *testing.T) {
	f := newAuditFixGRFixture(t)
	job := f.job(t, f.upload(t, auditFixGRZip(t, nil)))
	old, err := f.server.claimModExportJob(f.ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	var metadata string
	err = f.db.QueryRow(f.ctx, `insert into mod_metadata_import_jobs(user_id,project_type,provider,source_url,status,progress)
        values($1,'mod','modrinth','https://modrinth.com/mod/standby','queued',0) returning public_id`, f.userIDs[f.editor]).Scan(&metadata)
	if err != nil {
		t.Fatal(err)
	}
	// A suspended provider call comes back after the replacement has finished.
	arrived, resume := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	oldCtx, cancelOld := context.WithCancel(f.ctx)
	defer cancelOld()
	go func() {
		done <- f.server.runModMetadataImportWithProviderClientFactory(oldCtx, metadata, func(time.Duration, string) (*http.Client, error) {
			return &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				close(arrived)
				select {
				case <-resume:
				case <-r.Context().Done():
					return nil, r.Context().Err()
				}
				return nil, errors.New("late provider response")
			})}, nil
		})
	}()
	select {
	case <-arrived:
	case err := <-done:
		t.Fatalf("old claim exited: %v", err)
	case <-f.ctx.Done():
		t.Fatal(f.ctx.Err())
	}
	if err := f.server.renewMetadataImport(f.ctx, metadata, 1); err != nil {
		t.Fatal(err)
	}
	cfg := config.Load()
	ctx, stop := context.WithCancel(f.ctx)
	client := queue.New(ctx, config.NATSConfig{})
	defer client.Close()
	defer stop()
	if err := NewModExportWorker(cfg, f.db, client).start(ctx, 50*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if err := NewModMetadataImportWorker(cfg, f.db, client).start(ctx, 50*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if n := f.number(t, `select count(*) from nats_outbox where event_type like '%.recovered'`); n != 0 {
		t.Fatalf("fresh attempts were recovered: %d", n)
	}
	if _, err = f.db.Exec(ctx, `update catalog_import_jobs set heartbeat_at=now()-interval '6 minutes' where id=$1`, job.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = f.db.Exec(ctx, `update mod_metadata_import_jobs set updated_at=now()-interval '6 minutes' where public_id=$1`, metadata); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(8 * time.Second)
	for f.number(t, `select count(*) from nats_outbox where event_type in ('mod.catalog_import.recovered','mod.metadata.import.recovered')`) != 2 {
		if time.Now().After(deadline) {
			t.Fatal("standby missed stale imports")
		}
		time.Sleep(20 * time.Millisecond)
	}
	assertModExportAttemptState(t, ctx, f.db, job.ID, "queued", "mod.catalog_import.recovered", 1)
	assertModMetadataRecoveryState(t, ctx, f.db, metadata, "queued", 1)
	newToken, err := f.server.claimModExportJob(ctx, job.ID)
	if err != nil || newToken <= old {
		t.Fatalf("non-increasing attempt: %s -> %s, %v", old, newToken, err)
	}
	if err = f.server.updateModExportJob(ctx, job.ID, old, "importing", 99, "late"); !errors.Is(err, errModExportLeaseLost) {
		t.Fatalf("late staging update: %v", err)
	}
	if err = f.server.updateModExportJob(ctx, job.ID, newToken, "importing", 22, "current"); err != nil {
		t.Fatal(err)
	}
	err = f.server.runModMetadataImportWithProviderClientFactory(ctx, metadata, func(time.Duration, string) (*http.Client, error) {
		return nil, errors.New("replacement result")
	})
	if err != nil {
		t.Fatal(err)
	}
	close(resume)
	if err = <-done; !errors.Is(err, errMetadataAttemptLost) {
		t.Fatal(err)
	}
	if err = f.server.renewMetadataImport(ctx, metadata, 1); err == nil {
		t.Fatal("late heartbeat revived stale claim")
	}
	if n := f.number(t, `select count(*) from mod_metadata_import_jobs where public_id=$1 and status='failed' and run_token=2 and error='replacement result'`, metadata); n != 1 {
		t.Fatal("late provider overwrote the replacement result")
	}
}
