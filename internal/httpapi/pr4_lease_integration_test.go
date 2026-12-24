package httpapi

import (
	"context"
	"errors"
	"github.com/jackc/pgx/v5"
	"mcmods-cn-backend/internal/config"
	"testing"
	"time"
)

func TestImportAttemptExpiryWhileWaitingForLockIntegration(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	pool := oct02AITestPool(t)
	if _, err := pool.Exec(ctx, `create table catalog_import_jobs(like public.catalog_import_jobs including all)`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `insert into catalog_import_jobs(id,mod_id,package_id,target_version_id,importer_version,run_token,status,heartbeat_at)
		values('job',1,'package',1,$1,'owner','importing',clock_timestamp()-$2::interval+interval '300 milliseconds')`,
		modExportImporterVersion, pgInterval(modExportStaleAfter)); err != nil {
		t.Fatal(err)
	}
	holder, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Rollback(ctx)
	if _, err = holder.Exec(ctx, "select id from catalog_import_jobs where id='job' for update"); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error { return lockCatalogImportAttemptTx(ctx, tx, "job", "owner") })
	}()
	time.Sleep(400 * time.Millisecond)
	if err = holder.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if got := <-done; !errors.Is(got, errModExportLeaseLost) {
		t.Fatalf("expired import renewed after lock wait: %v", got)
	}
}

func TestProjectAutomationHeartbeatRenewsAndCancelsOnSettingsChangeIntegration(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	pool := oct02AITestPool(t)
	_, err := pool.Exec(ctx, `create table project_auto_update_runs(id bigint,setting_id bigint,status text,lease_owner text,lease_expires_at timestamptz,leased_configured_at timestamptz,source_id bigint,binding_generation bigint,execution_generation bigint,trigger_kind text);
	create table project_auto_update_settings(id bigint,project_route_id bigint,update_kind text,source_type text,license_override boolean,license_override_reason text,license_override_source text,updated_at timestamptz,execution_generation bigint,enabled bool);
	create table project_external_sources(project_route_id bigint,source_type text,external_project_id text,id bigint,binding_generation bigint);
	insert into project_auto_update_settings values(2,3,'files','modrinth',false,'','',now(),1,true);
	insert into project_external_sources values(3,'modrinth','fixture',4,1);
	insert into project_auto_update_runs select 1,2,'running','fixture',clock_timestamp()+interval '1 second',updated_at,4,1,1,'manual' from project_auto_update_settings`)
	if err != nil {
		t.Fatal(err)
	}
	worker := NewProjectAutomationWorker(config.Load(), pool)
	job := projectAutomationJob{RunID: 1, SettingID: 2, RouteID: 3, Kind: "files", SourceType: "modrinth", ExternalID: "fixture", LeaseOwner: "fixture"}
	const ttl = 450 * time.Millisecond
	work, stop := worker.startLeaseHeartbeat(ctx, job, ttl)
	time.Sleep(2 * ttl)
	var alive bool
	if err = pool.QueryRow(ctx, "select lease_expires_at>clock_timestamp() from project_auto_update_runs").Scan(&alive); err != nil || !alive || work.Err() != nil {
		_ = stop()
		t.Fatalf("healthy lease expired %v %v %v", alive, err, context.Cause(work))
	}
	if _, err = pool.Exec(ctx, "update project_auto_update_settings set updated_at=clock_timestamp()"); err != nil {
		_ = stop()
		t.Fatal(err)
	}
	time.Sleep(2 * ttl)
	if work.Err() != nil {
		t.Fatal("schedule-only edit cancelled heartbeat")
	}
	if _, err = pool.Exec(ctx, "update project_auto_update_settings set execution_generation=2"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-work.Done():
	case <-time.After(2 * ttl):
		_ = stop()
		t.Fatal("changed settings did not cancel worker")
	}
	if err = stop(); !errors.Is(err, errProjectAutomationLeaseLost) {
		t.Fatalf("heartbeat termination %v", err)
	}
}
