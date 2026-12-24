package httpapi

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

var errProjectAutomationLeaseLost = errors.New("project automation lease is no longer current")

func lockProjectAutomationRunTx(ctx context.Context, tx pgx.Tx, job projectAutomationJob) error {
	// Synchronous domain helpers are also used without an asynchronous run.
	// Every runtime execute path receives a nonzero RunID from processOne.
	if job.RunID == 0 {
		return nil
	}
	var id int64
	// Read the deadline after PostgreSQL has acquired the run, settings and
	// source locks. A transaction may have been waiting since before expiry.
	err := tx.QueryRow(ctx, `with locked_run as materialized (
		select run.id,run.lease_expires_at from project_auto_update_runs run
		join project_auto_update_settings setting on setting.id=run.setting_id
		join project_external_sources source on source.project_route_id=setting.project_route_id and source.source_type=setting.source_type
		where run.source_id=source.id and run.binding_generation=source.binding_generation and run.execution_generation=setting.execution_generation
        and (run.trigger_kind='manual' or setting.enabled) and run.id=$1 and run.status='running' and run.lease_owner=$2
		and setting.id=$3 and setting.project_route_id=$4 and setting.update_kind=$5 and setting.source_type=$6
		and source.external_project_id=$7 and setting.license_override=$8
		and setting.license_override_reason=$9 and setting.license_override_source=$10
		for update of run for share of setting,source
	) select id from locked_run where lease_expires_at>clock_timestamp()`, job.RunID, job.LeaseOwner, job.SettingID, job.RouteID, job.Kind, job.SourceType, job.ExternalID, job.LicenseOverride, job.OverrideReason, job.OverrideSource).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return errProjectAutomationLeaseLost
	}
	return err
}

func (worker *ProjectAutomationWorker) mutateProjectAutomationRun(ctx context.Context, job projectAutomationJob, statement string, args ...any) (pgconn.CommandTag, error) {
	tx, err := worker.server.db.Begin(ctx)
	if err != nil {
		return pgconn.CommandTag{}, err
	}
	defer tx.Rollback(ctx)
	if err = lockProjectAutomationRunTx(ctx, tx, job); err != nil {
		return pgconn.CommandTag{}, err
	}
	tag, err := tx.Exec(ctx, statement, args...)
	if err != nil {
		return pgconn.CommandTag{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return pgconn.CommandTag{}, err
	}
	return tag, nil
}

func updateProjectAutomationRunSummaryTx(ctx context.Context, tx pgx.Tx, job projectAutomationJob, status, code, message string, advanceSchedule bool) error {
	// A run can finish after an editor saves a new schedule. Its result still
	// belongs to the setting, but only the configuration it leased may advance.
	next := autoUpdateNextRun(job.Interval, time.Now().UTC())
	_, err := tx.Exec(ctx, `update project_auto_update_settings set
		last_run_at=now(),last_status=$2,last_error_code=$3,last_error=$4,
		next_run_at=case when $5 and updated_at=$6 then $7 else next_run_at end
		where id=$1`, job.SettingID, status, code, message, advanceSchedule, job.ConfiguredAt, next)
	return err
}

func (worker *ProjectAutomationWorker) recoverExpiredLeases(ctx context.Context) error {
	tx, err := worker.server.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	rows, err := tx.Query(ctx, `select run.id,setting.id,run.attempts,setting.interval_code,run.leased_configured_at
		from project_auto_update_runs run join project_auto_update_settings setting on setting.id=run.setting_id
		where run.status='running' and (run.lease_expires_at is null or run.lease_expires_at<=now())
		order by run.id for update of run,setting skip locked limit 50`)
	if err != nil {
		return err
	}
	type expired struct {
		run, setting int64
		attempts     int
		interval     string
		configuredAt *time.Time
	}
	items := make([]expired, 0, 50)
	for rows.Next() {
		var item expired
		if err = rows.Scan(&item.run, &item.setting, &item.attempts, &item.interval, &item.configuredAt); err != nil {
			rows.Close()
			return err
		}
		items = append(items, item)
	}
	if err = finishRows(rows); err != nil {
		return err
	}
	for _, item := range items {
		status := "pending"
		if item.attempts >= 5 {
			status = "dead_letter"
		}
		if _, err = tx.Exec(ctx, `update project_auto_update_runs set status=$2,lease_owner='',lease_expires_at=null,
			next_attempt_at=now(),last_error_code='lease_expired',last_error='worker lease expired',
			finished_at=case when $2='dead_letter' then now() else null end where id=$1`, item.run, status); err != nil {
			return err
		}
		job := projectAutomationJob{SettingID: item.setting, Interval: item.interval}
		if item.configuredAt != nil {
			job.ConfiguredAt = *item.configuredAt
		}
		if err = updateProjectAutomationRunSummaryTx(ctx, tx, job, status, "lease_expired", "worker lease expired", status == "dead_letter" && item.configuredAt != nil); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func (worker *ProjectAutomationWorker) startLeaseHeartbeat(parent context.Context, job projectAutomationJob, ttl time.Duration) (context.Context, func() error) {
	ctx, cancel := context.WithCancelCause(parent)
	done := make(chan error, 1)
	go func() {
		ticker := time.NewTicker(ttl / 3)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				done <- context.Cause(ctx)
				return
			case <-ticker.C:
				renew, stop := context.WithTimeout(ctx, ttl/3)
				tag, err := worker.mutateProjectAutomationRun(renew, job, `update project_auto_update_runs run
					set lease_expires_at=clock_timestamp()+$2::interval from project_auto_update_settings setting
					where run.id=$1 and setting.id=run.setting_id and setting.execution_generation=run.execution_generation`, job.RunID, pgInterval(ttl))
				stop()
				if err == nil && tag.RowsAffected() != 1 {
					err = errProjectAutomationLeaseLost
				}
				if err != nil {
					cancel(err)
					done <- err
					return
				}
			}
		}
	}()
	return ctx, func() error {
		cancel(context.Canceled)
		err := <-done
		if errors.Is(err, context.Canceled) && parent.Err() == nil {
			return nil
		}
		return err
	}
}
