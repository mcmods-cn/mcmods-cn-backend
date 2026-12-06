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
)

var errModExportLeaseLost = errors.New("mod export job lease was lost")
var errImportActivityPersistence = errors.New("failed to persist import activity")

func (s *Server) claimModExportJob(ctx context.Context, jobID string) (string, error) {
	runToken := newExportID()
	tag, err := s.db.Exec(ctx, `
		update catalog_import_jobs
		set status='validating',progress=5,current_stage='download',started_at=now(),finished_at=null,
			heartbeat_at=now(),updated_at=now(),run_token=$2,attempt_count=attempt_count+1,
			error_code='',error_detail='{}'::jsonb
		where id=$1 and status='queued'`, jobID, runToken)
	if err != nil {
		return "", err
	}
	if tag.RowsAffected() == 0 {
		return "", errModExportLeaseLost
	}
	return runToken, nil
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
				err := s.runCatalogImportStagingTransaction(ctx, jobID, runToken, func(tx pgx.Tx) error {
					_, err := tx.Exec(ctx, `update catalog_import_jobs set heartbeat_at=clock_timestamp(),updated_at=now() where id=$1`, jobID)
					return err
				})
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

func (s *Server) updateModExportJob(ctx context.Context, jobID, runToken, status string, progress int, stage string) error {
	return s.runCatalogImportStagingTransaction(ctx, jobID, runToken, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `update catalog_import_jobs set status=$2,progress=$3,current_stage=$4,heartbeat_at=clock_timestamp(),updated_at=now() where id=$1`, jobID, status, progress, stage)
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
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err = s.compensateStaleCatalogImportArtifactsTx(ctx, tx); err != nil {
		return err
	}
	if _, err = recoverStaleModExportJobsTx(ctx, tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func recoverStaleModExportJobsTx(ctx context.Context, tx pgx.Tx) (int, error) {
	rows, err := tx.Query(ctx, `
		update catalog_import_jobs
		set status='queued',progress=0,current_stage='recovery',run_token='',heartbeat_at=null,
			started_at=null,finished_at=null,error_code='',error_detail='{}'::jsonb,updated_at=now()
		where status in ('validating','importing')
		  and coalesce(heartbeat_at,updated_at) < now() - $1::interval
		returning id`, pgInterval(modExportStaleAfter))
	if err != nil {
		return 0, err
	}
	jobIDs := make([]string, 0)
	for rows.Next() {
		var jobID string
		if err = rows.Scan(&jobID); err != nil {
			rows.Close()
			return 0, err
		}
		jobIDs = append(jobIDs, jobID)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	rows.Close()
	for _, jobID := range jobIDs {
		if err = enqueueModExportAttemptTx(ctx, tx, jobID, "mod.catalog_import.recovered"); err != nil {
			return 0, err
		}
	}
	return len(jobIDs), nil
}

func (s *Server) markStalledModExportJob(ctx context.Context, jobID string, modID int64) (bool, error) {
	const failure = "The import worker stopped updating this job. Retry the import."
	detail, _ := json.Marshal(map[string]string{"message": failure})
	updated := false
	err := s.runModExportTransaction(ctx, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `update catalog_import_jobs
   set status='failed',error_code='worker_stalled',error_detail=$3::jsonb,finished_at=now(),run_token='',updated_at=now()
   where id=$1 and mod_id=$2 and status in ('validating','importing')
    and coalesce(heartbeat_at,updated_at)<now()-$4::interval`, jobID, modID, string(detail), pgInterval(modExportStaleAfter))
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return nil
		}
		if err = enqueueModExportResultTx(ctx, tx, jobID, "failed", failure); err != nil {
			return err
		}
		updated = true
		return nil
	})
	return err == nil && updated, err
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
	tag, err := tx.Exec(ctx, `
		update catalog_import_jobs
		set status='queued',progress=0,current_stage='recovery',error_code='',error_detail='{}'::jsonb,
			started_at=null,finished_at=null,heartbeat_at=null,run_token='',updated_at=now()
		where id=$1 and mod_id=$2 and created_by=$3 and right(error_code,18)<>'_reupload_required' and (
			status in ('failed','cancelled') or
			(status in ('validating','importing') and coalesce(heartbeat_at,updated_at) < now() - $4::interval)
		)`, jobID, modID, actorID, pgInterval(modExportStaleAfter))
	if err != nil || tag.RowsAffected() == 0 {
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
	return s.runModExportTransaction(ctx, func(tx pgx.Tx) error {
		if err := lockCatalogImportAttemptTx(ctx, tx, jobID, runToken); err != nil {
			return err
		}
		return action(tx)
	})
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

func (s *Server) compensateStaleCatalogImportArtifactsTx(ctx context.Context, tx pgx.Tx) error {
	rows, err := tx.Query(ctx, `select id,run_token from catalog_import_jobs
		where status in ('validating','importing') and run_token<>''
		  and coalesce(heartbeat_at,updated_at) < now() - $1::interval
		order by id for update`, pgInterval(modExportStaleAfter))
	if err != nil {
		return err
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
			return err
		}
		attempts = append(attempts, attempt)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, attempt := range attempts {
		if err = s.compensateCatalogImportArtifactsTx(
			ctx, tx, attempt.jobID, attempt.runToken, "catalog-import-stale-attempt",
		); err != nil {
			return err
		}
		if err = deleteCatalogImportStagingTx(ctx, tx, attempt.jobID, attempt.runToken); err != nil {
			return err
		}
	}
	return nil
}

func pgInterval(value time.Duration) string {
	return fmt.Sprintf("%f seconds", value.Seconds())
}
