package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"time"

	aliyunoss "github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"mcmods-cn-backend/internal/queue"
)

const (
	modExportHeartbeatInterval = 15 * time.Second
	modExportStaleAfter        = 5 * time.Minute
	// Publication can hold the same file/package/job locks for a full Vanilla import.
	modExportHeartbeatLockWait = 230 * time.Second
)

var errModExportLeaseLost = errors.New("mod export job lease was lost")
var errImportActivityPersistence = errors.New("failed to persist import activity")

func (s *Server) claimModExportJob(ctx context.Context, jobID string) (string, error) {
	// The attempt number only advances under the job row lock. Retain a
	// random suffix so artifact keys cannot collide across different jobs.
	var runToken string
	err := s.db.QueryRow(ctx, `
		update catalog_import_jobs
		set status='validating',progress=5,current_stage='download',started_at=now(),finished_at=null,
			heartbeat_at=now(),updated_at=now(),run_token=lpad((attempt_count+1)::text,10,'0')||'-'||$2,attempt_count=attempt_count+1,
			error_code='',error_detail='{}'::jsonb
		where id=$1 and status='queued' returning run_token`, jobID, newExportID()).Scan(&runToken)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", errModExportLeaseLost
	}
	return runToken, err
}

func (s *Server) startModExportHeartbeat(parent context.Context, jobID, runToken string) (context.Context, func()) {
	ctx, cancel := context.WithCancelCause(parent)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(modExportHeartbeatInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				err := s.renewCatalogImportLease(ctx, jobID, runToken)
				if err != nil {
					cancel(err)
					return
				}
			}
		}
	}()
	return ctx, func() {
		cancel(context.Canceled)
		<-done
	}
}

func (s *Server) renewCatalogImportLease(parent context.Context, jobID, runToken string) error {
	// Bound the aggregate wait as well as each lock, leaving time inside the lease.
	ctx, cancel := context.WithTimeout(parent, modExportHeartbeatLockWait+modExportHeartbeatInterval)
	defer cancel()
	return s.runStagingWithLockWait(ctx, jobID, runToken, modExportHeartbeatLockWait, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, "update catalog_import_jobs set heartbeat_at=clock_timestamp(),updated_at=now() where id=$1", jobID)
		return err
	})
}

func (s *Server) updateModExportJob(ctx context.Context, jobID, runToken, status string, progress int, stage string) error {
	return s.runCatalogImportStagingTransaction(ctx, jobID, runToken, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `update catalog_import_jobs set status=$2,progress=greatest(progress,$3),current_stage=case when progress<=$3 then $4 else current_stage end,heartbeat_at=clock_timestamp(),updated_at=now() where id=$1`, jobID, status, progress, stage)
		return err
	})
}

// Only caller-actionable, application-owned messages may enter user records.
// Archive values and wrapped causes stay available to the worker.
type catalogImportInputError struct {
	message string
	cause   error
}

func (failure catalogImportInputError) Error() string {
	if failure.cause != nil {
		return failure.cause.Error()
	}
	return failure.message
}

func (failure catalogImportInputError) Unwrap() error { return failure.cause }

func catalogImportInputMessage(message string) error {
	return catalogImportInputError{message: message}
}

func withCatalogImportHint(cause error, hint string) error {
	return catalogImportInputError{message: hint, cause: cause}
}

func catalogImportFileHint(cause error, purpose, name string) error {
	return withCatalogImportHint(cause, fmt.Sprintf("Check %s in the export package (path SHA-256 %s).", purpose, sha256Hex([]byte(name))))
}

// Infrastructure errors can contain the storage endpoint, a local staging path
// or backend details. Keep the original error for the worker; persist only
// the user-facing message in the job, history and notification.
func catalogImportFailureMessage(err error) string {
	var input catalogImportInputError
	var operation *aliyunoss.OperationError
	var service *aliyunoss.ServiceError
	var client *aliyunoss.ClientError
	var transport *url.Error
	var file *os.PathError
	var database *pgconn.PgError
	var connection *pgconn.ConnectError
	switch {
	case errors.Is(err, errLayoutResourceLimit):
		return errLayoutResourceLimit.Error()
	case errors.As(err, &input):
		return input.message
	case errors.As(err, &operation), errors.As(err, &service), errors.As(err, &client), errors.As(err, &transport):
		return "Object storage is unavailable. Retry the import or contact an administrator with the job ID."
	case errors.As(err, &file):
		return "The import worker could not access its temporary files. Contact an administrator with the job ID."
	case errors.As(err, &database), errors.As(err, &connection):
		return "The import worker could not save its data. Contact an administrator with the job ID."
	default:
		return "The import failed. Contact an administrator with the job ID."
	}
}

func (s *Server) failModExportJob(jobID, runToken, code string, failure error) error {
	var lastErr error
	message := catalogImportFailureMessage(failure)
	detail, _ := json.Marshal(map[string]string{"message": message})
	for attempt := 0; attempt < 4; attempt++ {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		err := s.runModExportTransaction(ctx, func(tx pgx.Tx) error {
			if err := lockCatalogImportAttemptTx(ctx, tx, jobID, runToken); err != nil {
				if errors.Is(err, errModExportLeaseLost) {
					return nil
				}
				return err
			}
			tag, err := tx.Exec(ctx, `update catalog_import_jobs
    set status='failed',error_code=$3,error_detail=$4::jsonb,finished_at=now(),heartbeat_at=now(),updated_at=now(),run_token=''
    where id=$1 and run_token=$2`, jobID, runToken, code, string(detail))
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 {
				return nil
			}
			if _, err = tx.Exec(ctx, `insert into catalog_import_job_logs(job_id,level,stage,message) values($1,'error','failed',$2)`, jobID, message); err != nil {
				return err
			}
			return enqueueModExportResultTx(ctx, tx, jobID, "failed", message)
		})
		cancel()
		if err == nil {
			return nil
		}
		lastErr = err
		time.Sleep(time.Duration(attempt+1) * 250 * time.Millisecond)
	}
	return lastErr
}

func (s *Server) recoverStaleModExportJobs(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	return s.runModExportTransaction(ctx, func(tx pgx.Tx) error {
		_, err := s.recoverStaleModExportJobsTx(ctx, tx)
		return err
	})
}

func (s *Server) recoverStaleModExportJobsTx(ctx context.Context, tx pgx.Tx) (int, error) {
	rows, err := tx.Query(ctx, `with expired as (select id from catalog_import_jobs where status='confirmation_required' and confirmation_expires_at<=now()
 order by confirmation_expires_at,id limit 64 for update skip locked)
 update catalog_import_jobs j set status='failed',current_stage='confirmation_expired',error_code='modid_confirmation_expired',
 modid_confirmation_required=false,finished_at=now(),updated_at=now() from expired e where j.id=e.id returning j.id`)
	if err != nil {
		return 0, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return 0, err
	}
	for _, id := range ids {
		if src := takeCatalogSource(id); src != nil {
			src.close()
		}
	}
	if _, err := tx.Exec(ctx, `with stale as (
 select r.id from catalog_import_revisions r join catalog_import_jobs j on j.id=r.job_id
 where r.status='staging' and not r.is_active and (j.status not in ('validating','importing') or j.run_token<>r.import_run_token)
 order by r.id limit 32 for update of j,r skip locked)
 delete from catalog_import_revisions r using stale where stale.id=r.id`); err != nil {
		return 0, err
	}
	return s.visitStaleAttempts(ctx, tx, true)
}

// A missed heartbeat alone never authorizes a reader to fail a job. Only
// a permanently retired, immutable archive makes another attempt impossible.
// Both inspectors recheck the source and fence the attempt under the job lock.
func (s *Server) markStalledModExportJob(ctx context.Context, jobID string, modID, creatorID int64) (bool, error) {
	var updated bool
	err := s.runModExportTransaction(ctx, func(tx pgx.Tx) error {
		var token string
		err := tx.QueryRow(ctx, `select run_token from catalog_import_jobs
			where id=$1 and mod_id=$2 and created_by=$3 and status in ('validating','importing')
			and coalesce(heartbeat_at,updated_at)<now()-$4::interval for update skip locked`,
			jobID, modID, creatorID, pgInterval(modExportStaleAfter)).Scan(&token)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		updated, err = s.failRetiredImportTx(ctx, tx, jobID, token)
		return err
	})
	return err == nil && updated, err
}

func (s *Server) failRetiredImportTx(ctx context.Context, tx pgx.Tx, jobID, runToken string) (bool, error) {
	const failure = "The stalled import lost its source archive. Upload it again."
	detail, _ := json.Marshal(map[string]string{"message": failure})
	tag, err := tx.Exec(ctx, `update catalog_import_jobs j
		set status='failed',error_code='source_deleted_reupload_required',error_detail=$3::jsonb,finished_at=now(),run_token='',updated_at=now()
		where j.id=$1 and j.run_token=$2 and j.status in ('validating','importing')
		and coalesce(j.heartbeat_at,j.updated_at)<now()-$4::interval
		and exists(select 1 from catalog_import_packages p join oss_files f on f.id=p.archive_file_id
			where p.id=j.package_id and f.status='deleted')`, jobID, runToken, string(detail), pgInterval(modExportStaleAfter))
	if err != nil || tag.RowsAffected() == 0 {
		return false, err
	}
	if err = s.compensateCatalogImportArtifactsTx(ctx, tx, jobID, runToken, "catalog-import-stale-attempt"); err != nil {
		return false, err
	}
	if err = deleteCatalogImportStagingTx(ctx, tx, jobID, runToken); err != nil {
		return false, err
	}
	if err = enqueueModExportResultTx(ctx, tx, jobID, "failed", failure); err != nil {
		return false, err
	}
	return true, nil
}

func (s *Server) resetModExportJobForRetry(ctx context.Context, jobID string, modID, actorID int64) (bool, error) {
	return s.resetModExportJobForRetryWithRequest(ctx, jobID, modID, actorID, nil)
}

func (s *Server) resetModExportJobForRetryWithRequest(ctx context.Context, jobID string, modID, actorID int64, r *http.Request) (bool, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)
	retried, err := resetModExportJobForRetryTx(ctx, tx, jobID, modID, actorID)
	if err != nil || !retried {
		return retried, err
	}
	var projectID string
	if err = tx.QueryRow(ctx, `select project_code from mods where id=$1`, modID).Scan(&projectID); err != nil {
		return false, err
	}
	if _, err = catalogImportCreatorTx(ctx, tx, actorID, projectID); err != nil {
		return false, err
	}
	if err = s.compensateCatalogImportArtifactsTx(ctx, tx, jobID, "", "catalog-import-retried"); err != nil {
		return false, err
	}
	if r != nil {
		if err = enqueueRequestActivityTx(r, tx); err != nil {
			return false, fmt.Errorf("%w: %v", errImportActivityPersistence, err)
		}
	}
	if err = tx.Commit(ctx); err != nil {
		return false, err
	}
	return true, nil
}

func resetModExportJobForRetryTx(ctx context.Context, tx pgx.Tx, jobID string, modID, actorID int64) (bool, error) {
	var available bool
	err := tx.QueryRow(ctx, `select f.status='active' from catalog_import_jobs j join catalog_import_packages p on p.id=j.package_id join oss_files f on f.id=p.archive_file_id where j.id=$1 and j.mod_id=$2 and j.created_by=$3 for update of f`, jobID, modID, actorID).Scan(&available)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && !available {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var oldToken string
	if err := tx.QueryRow(ctx, `select run_token from catalog_import_jobs where id=$1 and mod_id=$2 and created_by=$3 for update`, jobID, modID, actorID).Scan(&oldToken); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	tag, err := tx.Exec(ctx, `
 update catalog_import_jobs
 set confirmation_expires_at=null,modid_confirmation_required=false,status='queued',progress=0,current_stage='recovery' ,error_code='',error_detail='{}'::jsonb,
			started_at=null,finished_at=null,heartbeat_at=null,run_token='',updated_at=now()
		where id=$1 and mod_id=$2 and created_by=$3 and right(error_code,18)<>'_reupload_required' and (
			status in ('failed','cancelled') or (status='confirmation_required' and confirmation_expires_at<=now()) or
			(status in ('validating','importing') and coalesce(heartbeat_at,updated_at) < now() - $4::interval)
		)`, jobID, modID, actorID, pgInterval(modExportStaleAfter))
	if err != nil || tag.RowsAffected() == 0 {
		return false, err
	}
	if err = deleteCatalogImportStagingTx(ctx, tx, jobID, oldToken); err != nil {
		return false, err
	}
	if err = enqueueModExportAttemptTx(ctx, tx, jobID, "mod.catalog_import.retried"); err != nil {
		return false, err
	}
	return true, nil
}

func enqueueModExportAttemptTx(ctx context.Context, tx pgx.Tx, jobID, eventType string) error {
	_, err := queue.EnqueueTx(ctx, tx, modExportTaskCode, eventType, "mod_export_job", jobID, "", modExportJobMessage{JobID: jobID})
	return err
}

func (s *Server) runModExportTransaction(ctx context.Context, action func(pgx.Tx) error) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err = action(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *Server) runCatalogImportStagingTransaction(ctx context.Context, jobID, runToken string, action func(pgx.Tx) error) error {
	return s.runStagingWithLockWait(ctx, jobID, runToken, 0, action)
}

func (s *Server) runStagingWithLockWait(ctx context.Context, jobID, runToken string, wait time.Duration, action func(pgx.Tx) error) error {
	for attempt := 0; ; attempt++ {
		err := s.runModExportTransaction(ctx, func(tx pgx.Tx) error {
			if wait > 0 {
				if _, err := tx.Exec(ctx, "select set_config('lock_timeout',$1,true)", fmt.Sprintf("%dms", wait.Milliseconds())); err != nil {
					return err
				}
			}
			// File -> package -> job matches submission. Acquire them in
			// separate statements so join-plan changes cannot reverse the order.
			for _, q := range []string{
				`select f.id from catalog_import_jobs j join catalog_import_packages p on p.id=j.package_id
 join oss_files f on f.id=p.archive_file_id where j.id=$1 and j.run_token=$2 for key share of f`,
				`select p.id from catalog_import_jobs j join catalog_import_packages p on p.id=j.package_id
 where j.id=$1 and j.run_token=$2 for no key update of p`,
			} {
				if _, err := tx.Exec(ctx, q, jobID, runToken); err != nil {
					return err
				}
			}
			if err := lockCatalogImportAttemptTx(ctx, tx, jobID, runToken); err != nil {
				return err
			}
			return action(tx)
		})
		var dbErr *pgconn.PgError
		if attempt == 2 || !errors.As(err, &dbErr) || dbErr.Code != "40P01" || ctx.Err() != nil {
			return err
		}
	}
}

type catalogImportMetadata struct {
	SchemaVersion    string
	ExporterVersion  string
	MinecraftVersion string
	Loader           string
	Manifest         json.RawMessage
	Namespaces       []string
	Profile          string
}

func (s *Server) startCatalogImportStaging(ctx context.Context, jobID, runToken string, metadata catalogImportMetadata, stage func(pgx.Tx) error) error {
	return s.runCatalogImportStagingTransaction(ctx, jobID, runToken, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `update catalog_import_packages package set
			schema_version=$2,exporter_version=$3,minecraft_version=$4,loader=$5,manifest=$6::jsonb,namespaces=$7,profile=$8
			from catalog_import_jobs job where package.id=job.package_id and job.id=$1`,
			jobID, metadata.SchemaVersion, metadata.ExporterVersion, metadata.MinecraftVersion, metadata.Loader,
			metadata.Manifest, metadata.Namespaces, metadata.Profile); err != nil {
			return err
		}
		// A replacement attempt can retire leftover rows while it owns the
		// job lock. A worker that lost its lease cannot retire any rows here.
		if _, err := tx.Exec(ctx, `delete from catalog_import_revisions
			where job_id=$1 and status='staging' and import_run_token<>$2`, jobID, runToken); err != nil {
			return err
		}
		return stage(tx)
	})
}

func deleteCatalogImportStagingTx(ctx context.Context, tx pgx.Tx, jobID, runToken string) error {
	if runToken == "" {
		return nil
	}
	_, err := tx.Exec(ctx, `delete from catalog_import_revisions
		where job_id=$1 and status='staging' and import_run_token=$2`, jobID, runToken)
	return err
}

func (s *Server) cleanupModExportStaging(ctx context.Context, jobID, runToken string) error {
	if jobID == "" || runToken == "" {
		return nil
	}
	return s.runModExportTransaction(ctx, func(tx pgx.Tx) error {
		if err := s.compensateCatalogImportArtifactsTx(ctx, tx, jobID, runToken, "catalog-import-failed"); err != nil {
			return err
		}
		return deleteCatalogImportStagingTx(ctx, tx, jobID, runToken)
	})
}

func (s *Server) visitStaleAttempts(ctx context.Context, tx pgx.Tx, requeue bool) (int, error) {
	rows, err := tx.Query(ctx, `select id,run_token from catalog_import_jobs
		where status in ('validating','importing') 
		  and coalesce(heartbeat_at,updated_at) < now() - $1::interval
		order by coalesce(heartbeat_at,updated_at),id limit 16 for update skip locked`, pgInterval(modExportStaleAfter))
	if err != nil {
		return 0, err
	}
	type staleAttempt struct {
		jobID    string
		runToken string
	}
	attempts := make([]staleAttempt, 0)
	for rows.Next() {
		var attempt staleAttempt
		if err = rows.Scan(&attempt.jobID, &attempt.runToken); err != nil {
			rows.Close()
			return 0, err
		}
		attempts = append(attempts, attempt)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	rows.Close()
	completed := 0
	for _, attempt := range attempts {
		err := pgx.BeginFunc(ctx, tx, func(tx pgx.Tx) error {
			if attempt.runToken != "" {
				failed, err := s.failRetiredImportTx(ctx, tx, attempt.jobID, attempt.runToken)
				if err != nil {
					return err
				}
				if failed {
					return nil
				}
				if err = s.compensateCatalogImportArtifactsTx(
					ctx, tx, attempt.jobID, attempt.runToken, "catalog-import-stale-attempt",
				); err != nil {
					return err
				}
				if err = deleteCatalogImportStagingTx(ctx, tx, attempt.jobID, attempt.runToken); err != nil {
					return err
				}
			}
			if requeue {
				tag, err := tx.Exec(ctx, `update catalog_import_jobs
                set status='queued',progress=0,current_stage='recovery',run_token='',heartbeat_at=null,
                started_at=null,finished_at=null,error_code='',error_detail='{}'::jsonb,updated_at=now()
                where id=$1 and run_token=$2 and status in ('validating','importing')
                and coalesce(heartbeat_at,updated_at)<now()-$3::interval`, attempt.jobID, attempt.runToken, pgInterval(modExportStaleAfter))
				if err != nil {
					return err
				}
				if tag.RowsAffected() != 1 {
					return errModExportLeaseLost
				}
				if err = enqueueModExportAttemptTx(ctx, tx, attempt.jobID, "mod.catalog_import.recovered"); err != nil {
					return err
				}
			}

			return nil
		})
		if err != nil {
			// Roll back only this compensation and enqueue. Delay the next sweep
			// without releasing ownership to a replacement attempt.
			if _, delayErr := tx.Exec(ctx, `update catalog_import_jobs set heartbeat_at=now(),error_code='recovery_retry'
 where id=$1 and run_token=$2 and status in ('validating','importing')`, attempt.jobID, attempt.runToken); delayErr != nil {
				return 0, errors.Join(err, delayErr)
			}
			continue
		}
		completed++
	}
	return completed, nil
}

func pgInterval(value time.Duration) string {
	return fmt.Sprintf("%f seconds", value.Seconds())
}
