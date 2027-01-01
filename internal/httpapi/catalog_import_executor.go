package httpapi

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"
)

type importAttempt func(context.Context, string, string) error

func (s *Server) executeCatalogImport(ctx context.Context, jobID string, run importAttempt) (resultErr error) {
	runToken, err := s.claimModExportJob(ctx, jobID)
	if errors.Is(err, errModExportLeaseLost) {
		return nil
	}
	if err != nil {
		return err
	}
	ctx, stopHeartbeat := s.startModExportHeartbeat(ctx, jobID, runToken)
	defer func() {
		interrupted := ctx.Err() != nil || errors.Is(resultErr, context.Canceled) || errors.Is(resultErr, context.DeadlineExceeded) || errors.Is(resultErr, errModExportLeaseLost)
		stopHeartbeat()
		if resultErr == nil {
			return
		}
		// A heartbeat waiting behind publication can observe the cleared lease
		// before the worker receives COMMIT's response. Resolve that ambiguity
		// using this attempt's durable receipt before compensating its uploads.
		if interrupted && s.importAttemptCommitted(jobID, runToken) {
			resultErr = nil
			return
		}
		cleanupContext, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		if cleanupErr := s.cleanupModExportStaging(cleanupContext, jobID, runToken); cleanupErr != nil {
			resultErr = errors.Join(resultErr, fmt.Errorf("compensate catalog import artifacts: %w", cleanupErr))
		}
		cancel()
		if errors.Is(resultErr, errModExportLeaseLost) || errors.Is(context.Cause(ctx), errModExportLeaseLost) {
			return
		}
		policyContext, stopPolicy := context.WithTimeout(context.Background(), 30*time.Second)
		cancelled, policyErr := s.enforceCatalogImportExecutionPolicy(policyContext, jobID, runToken)
		stopPolicy()
		if policyErr == nil && cancelled {
			resultErr = nil
			return
		}
		if err := s.failModExportJob(jobID, runToken, "import_failed", resultErr); err != nil {
			resultErr = errors.Join(resultErr, fmt.Errorf("persist failed import result: %w", err))
		}
	}()

	if cancelled, err := s.enforceCatalogImportExecutionPolicy(ctx, jobID, runToken); err != nil || cancelled {
		return err
	}
	return run(ctx, jobID, runToken)
}

func (s *Server) importAttemptCommitted(jobID, runToken string) bool {
	if runToken == "" {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var committed bool
	err := s.db.QueryRow(ctx, `select exists(select from catalog_import_jobs j
 join catalog_import_revisions r on r.job_id=j.id and r.import_run_token=$2
 where j.id=$1 and j.run_token='' and j.progress=100 and j.status in ('ready','partial')
 and j.current_stage in ('complete','review') and r.status in ('ready','partial'))`, jobID, runToken).Scan(&committed)
	return err == nil && committed
}

func (s *Server) finishCatalogImport(ctx context.Context, jobID, runToken, packageID string, sourceFileID, targetVersionID, createdBy int64, overwriteExistingImportData bool, revisionIDs []string, jobStatus string, jobDetail []byte, logMessage string) error {
	err := s.runModExportTransaction(ctx, func(tx pgx.Tx) error {
		// Creation and consumption take this same lock before touching the package and job.
		var locked int64
		cfg, e := s.ossConfigFromSettingsStrictWithQueryer(ctx, tx)
		if e != nil {
			return e
		}
		if e = s.lockOSSSettingsRevision(ctx, tx, cfg); e != nil {
			return e
		}
		if err := tx.QueryRow(ctx, `select id from oss_files where id=$1 and status='active' for update`, sourceFileID).Scan(&locked); err != nil {
			return err
		}
		if e = checkCatalogLocation(ctx, tx, cfg, sourceFileID, createdBy, ""); e != nil {
			return e
		}
		canActivate, policyErr := catalogImportEligibilityTx(ctx, tx, jobID, runToken)
		if policyErr != nil {
			return policyErr
		}
		if lockErr := lockCatalogImportAttemptTx(ctx, tx, jobID, runToken); lockErr != nil {
			return lockErr
		}
		if err := finishStagedCatalogRevisionsTx(ctx, tx, jobID, runToken, jobStatus, revisionIDs); err != nil {
			return err
		}
		if canActivate {
			if err := publishCatalogRevisionsTx(ctx, tx, revisionIDs, targetVersionID, overwriteExistingImportData, createdBy); err != nil {
				return err
			}
		}
		if statsErr := refreshModExportRevisionStats(ctx, tx, revisionIDs); statsErr != nil {
			return statsErr
		}
		if artifactErr := activateCatalogImportArtifactsTx(ctx, tx, jobID, runToken); artifactErr != nil {
			return artifactErr
		}
		if _, logErr := tx.Exec(ctx, `insert into catalog_import_job_logs(job_id,level,stage,message) values($1,'info','performance',$2)`, jobID, logMessage); logErr != nil {
			return logErr
		}
		tag, updateErr := tx.Exec(ctx, `update catalog_import_jobs set status=$3,progress=100,current_stage=case when $4 then 'complete' else 'review' end,error_detail=$5::jsonb,finished_at=now(),heartbeat_at=now(),updated_at=now(),run_token='' where id=$1 and run_token=$2`, jobID, runToken, jobStatus, canActivate, string(jobDetail))
		if updateErr != nil {
			return updateErr
		}
		if tag.RowsAffected() == 0 {
			return errModExportLeaseLost
		}
		if _, updateErr = tx.Exec(ctx, `update catalog_import_packages set imported_at=now() where id=$1`, packageID); updateErr != nil {
			return updateErr
		}
		active, err := catalogImportSourceHasActiveJob(ctx, tx, sourceFileID)
		if err != nil {
			return err
		}
		if !active {
			if err := s.tombstoneOSSFileTx(ctx, tx, sourceFileID, "mod-export-import-consumed"); err != nil {
				return err
			}
		}
		return enqueueModExportResultTx(ctx, tx, jobID, jobStatus, "")
	})
	if errors.Is(err, errCatalogImportPolicyCancel) {
		return s.cancelCatalogImportForPolicy(ctx, jobID, runToken, err)
	}
	if err != nil {
		return err
	}
	return nil
}

// Sort all namespace locks before allocating a number. The lock tuple must
// exactly match the revision uniqueness constraint, including source kind.
func allocateImportRevisions(ctx context.Context, tx pgx.Tx, modID, version int64, pkg, job, token, kind string, meta catalogImportMetadata, complete []string, revisions map[string]string) error {
	names := append([]string(nil), meta.Namespaces...)
	sort.Strings(names)
	for _, ns := range names {
		if _, err := tx.Exec(ctx, `select pg_advisory_xact_lock(hashtextextended($1,0))`, fmt.Sprintf("catalog:%d:%d:%s:%s", modID, version, kind, ns)); err != nil {
			return err
		}
		id := newExportID()
		if _, err := tx.Exec(ctx, `insert into catalog_import_revisions(id,mod_id,target_version_id,source_kind,source_namespace,revision_no,package_id,job_id,import_run_token,minecraft_version,loader,exporter_version,previous_revision_id,baseline_captured,complete_registries)
 select $1,$2,$3,$4,$5,coalesce(max(revision_no),0)+1,$6,$7,$8,$9,$10,$11,max(id) filter(where is_active),true,coalesce($12::text[],'{}')
 from catalog_import_revisions where mod_id=$2 and target_version_id=$3 and source_kind=$4 and source_namespace=$5`, id, modID, version, kind, ns, pkg, job, token, meta.MinecraftVersion, meta.Loader, meta.ExporterVersion, complete); err != nil {
			return err
		}
		revisions[ns] = id
	}
	return nil
}

func checkCatalogLocation(ctx context.Context, q ossConfigQueryRower, cfg ossConfigPayload, id, owner int64, key string) error {
	var ok bool
	return q.QueryRow(ctx, `select true from oss_files file where id=$1 and uploader_id=$2 and ($3='' or object_key=$3) and bucket=$4 and api_endpoint=$5 and region=$6 and use_cname=$7 and status='active' and scan_status in ('pending','clean','trusted_generated') and source in ('mcmods_exporter','iconrenderer','letmeseesee','irr','iconexporter') and `+ossCommittedSourceHashProofSQL, id, owner, key, cfg.Bucket, cfg.Endpoint, cfg.Region, cfg.UseCName).Scan(&ok)
}
