package httpapi

import (
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/jackc/pgx/v5/pgconn"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	aliyunoss "github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"mcmods-cn-backend/internal/config"

	"mcmods-cn-backend/internal/lifecycle"
)

const (
	projectAutomationTick                    = 30 * time.Second
	projectAutomationLease                   = 10 * time.Minute
	projectAutomationMaxFileBytes            = int64(256 << 20)
	projectAutomationMaxFilesPerRun          = 25
	projectAutomationMirrorBufferBytes       = 128 << 10
	projectAutomationMirrorGlobalConcurrency = 4
)

var errRedistributionNotAllowed = errors.New("license is not approved for redistribution")

var errProjectAutomationParentUnavailable = errors.New("automation target is not approved")

var errProjectMirrorScanRejected = errors.New("automated project mirror failed security scan")

type ProjectAutomationWorker struct {
	server *Server
}

func NewProjectAutomationWorker(cfg config.Config, db *pgxpool.Pool) *ProjectAutomationWorker {
	return &ProjectAutomationWorker{server: &Server{cfg: cfg, db: db}}
}

func (worker *ProjectAutomationWorker) Start(ctx context.Context) {
	if worker == nil || worker.server == nil || worker.server.db == nil {
		return
	}
	lifecycle.Go(ctx, func() { worker.run(ctx) })
}

func (worker *ProjectAutomationWorker) run(ctx context.Context) {
	lifecycle.Run(ctx, func() {
		if err := worker.tick(ctx); err != nil {
			log.Printf("project automation tick: %v", err)
		}
	})
	ticker := time.NewTicker(projectAutomationTick)
	defer ticker.Stop()
	for {
		select {
		case <-lifecycle.Stopping(ctx):
			return
		case <-ticker.C:
			lifecycle.Run(ctx, func() {
				if err := worker.tick(ctx); err != nil {
					log.Printf("project automation tick: %v", err)
				}
			})
		}
	}
}

func (worker *ProjectAutomationWorker) tick(ctx context.Context) error {
	if err := worker.server.aggregateProjectSignatures(ctx); err != nil {
		log.Printf("aggregate signed downloads: %v", err)
	}
	if err := worker.recoverExpiredLeases(ctx); err != nil {
		return fmt.Errorf("recover expired project automation leases: %w", err)
	}
	if err := worker.scheduleDue(ctx); err != nil {
		return err
	}
	if err := worker.promoteCleanMirrors(ctx); err != nil {
		log.Printf("reconcile project mirror scans: %v", err)
	}
	for index := 0; index < 4 && lifecycle.CanClaim(ctx); index++ {
		processed, err := worker.processOne(ctx)
		if err != nil {
			return fmt.Errorf("process project automation run: %w", err)
		}
		if !processed {
			return nil
		}
	}
	return nil
}

func (worker *ProjectAutomationWorker) scheduleDue(ctx context.Context) error {
	tx, err := worker.server.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin project automation schedule: %w", err)
	}
	defer tx.Rollback(ctx)
	var locked bool
	if err = tx.QueryRow(ctx, `select pg_try_advisory_xact_lock(hashtext('mcmods.project_auto_update.schedule'))`).Scan(&locked); err != nil {
		return fmt.Errorf("lock project automation schedule: %w", err)
	}
	if !locked {
		return nil
	}
	rows, err := tx.Query(ctx, `select id from project_auto_update_settings setting
		where setting.enabled and setting.next_run_at<=now() and exists(select from project_external_sources b where b.project_route_id=setting.project_route_id and b.source_type=setting.source_type)
		and not exists(select 1 from project_auto_update_runs run where run.setting_id=setting.id and run.status in ('pending','running'))
		order by setting.next_run_at,setting.id for update skip locked limit 50`)
	if err != nil {
		return fmt.Errorf("read due project automation settings: %w", err)
	}
	ids := make([]int64, 0, 50)
	for rows.Next() {
		var id int64
		if err = rows.Scan(&id); err != nil {
			rows.Close()
			return fmt.Errorf("scan due project automation setting: %w", err)
		}
		ids = append(ids, id)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("iterate due project automation settings: %w", err)
	}
	rows.Close()
	for _, id := range ids {
		if _, err = tx.Exec(ctx, `insert into project_auto_update_runs(setting_id,trigger_kind) values($1,'scheduled') on conflict do nothing`, id); err != nil {
			return fmt.Errorf("schedule project automation setting %d: %w", id, err)
		}
	}
	if err = tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit project automation schedule: %w", err)
	}
	return nil
}

type projectAutomationJob struct {
	Manifest        modrinthProjectFileManifest
	SourceURL       string
	GameVersions    []string
	Checkpoint      automationCheckpoint
	Next            *automationCheckpoint
	RunID           int64
	LeaseOwner      string
	SettingID       int64
	RouteID         int64
	InternalID      int64
	ProjectType     string
	ProjectPublicID string
	Kind            string
	SourceType      string
	ExternalID      string
	Interval        string
	ConfiguredAt    time.Time
	ActorID         int64
	LicenseOverride bool
	OverrideReason  string
	OverrideSource  string
}

func (worker *ProjectAutomationWorker) processOne(ctx context.Context) (bool, error) {
	tx, err := worker.server.db.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)
	var job projectAutomationJob
	if err = cancelStaleAutomationRuns(ctx, tx, 0); err != nil {
		return false, err
	}
	err = tx.QueryRow(ctx, `select run.id,setting.id,route.id,route.internal_id,route.entity_type,route.public_id,
		setting.update_kind,setting.source_type,source.external_project_id,setting.interval_code,setting.updated_at,
		setting.license_override,setting.license_override_reason,setting.license_override_source,source.external_project_url,source.game_versions,run.checkpoint
		from project_auto_update_runs run
		join project_auto_update_settings setting on setting.id=run.setting_id
		join public_routes route on route.id=setting.project_route_id
		join project_external_sources source on source.project_route_id=setting.project_route_id and source.source_type=setting.source_type
		where run.status='pending' and run.next_attempt_at<=now() and run.source_id=source.id and run.binding_generation=source.binding_generation and run.execution_generation=setting.execution_generation and (run.trigger_kind='manual' or setting.enabled)
		order by run.next_attempt_at,run.id for update of run skip locked limit 1`).Scan(
		&job.RunID, &job.SettingID, &job.RouteID, &job.InternalID, &job.ProjectType, &job.ProjectPublicID,
		&job.Kind, &job.SourceType, &job.ExternalID, &job.Interval, &job.ConfiguredAt,
		&job.LicenseOverride, &job.OverrideReason, &job.OverrideSource, &job.SourceURL, &job.GameVersions, &job.Checkpoint)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, tx.Commit(ctx)
	}
	if err != nil {
		return false, err
	}
	job.LeaseOwner = "project-auto-update:" + newExportID()
	if _, err = tx.Exec(ctx, `update project_auto_update_runs set status='running',lease_owner=$3,
		lease_expires_at=now()+$2::interval,attempts=attempts+1,started_at=coalesce(started_at,now()),leased_configured_at=$4 where id=$1`,
		job.RunID, projectAutomationLease.String(), job.LeaseOwner, job.ConfiguredAt); err != nil {
		return false, err
	}
	if err = tx.Commit(ctx); err != nil {
		return false, err
	}
	actor, actorErr := worker.server.automationActor(ctx)
	if actorErr != nil {
		return true, worker.fail(ctx, job, "automation_actor_unavailable", actorErr, []byte(`{}`))
	}
	job.ActorID = actor.Subject
	if _, actorErr = worker.mutateProjectAutomationRun(ctx, job, `update project_auto_update_runs set actor_id=$2 where id=$1`, job.RunID, job.ActorID); actorErr != nil {
		return true, worker.fail(ctx, job, "automation_actor_unavailable", actorErr, []byte(`{}`))
	}

	workCtx, stopHeartbeat := worker.startLeaseHeartbeat(ctx, job, projectAutomationLease)
	job.Next = &automationCheckpoint{}
	result, code, runErr := worker.execute(workCtx, job)
	if leaseErr := stopHeartbeat(); leaseErr != nil {
		return true, leaseErr
	}
	if job.Kind == "changelog" && runErr != nil && result["created"] == nil {
		var receipts map[string]string
		if err = worker.server.db.QueryRow(ctx, `select coalesce(checkpoint->'receipts','{}') from project_auto_update_runs where id=$1`, job.RunID).Scan(&receipts); err != nil {
			return true, err
		}
		result = releaseReceiptCounts(receipts)
	}
	result = accumulateAutomationResult(job.Checkpoint.Summary, result)
	if runErr == nil && job.Next.more() {
		job.Next.Summary = result
	}
	raw, _ := json.Marshal(result)
	if runErr != nil {
		return true, worker.fail(ctx, job, code, runErr, raw)
	}
	tx, err = worker.server.db.Begin(ctx)
	if err != nil {
		return true, err
	}
	defer tx.Rollback(ctx)
	if err = lockProjectAutomationRunTx(ctx, tx, job); err != nil {
		return true, err
	}
	if job.Next.more() {
		if _, err = tx.Exec(ctx, `update project_auto_update_runs set status='pending',result=$2,checkpoint=$3,completed_batches=completed_batches+1,
            lease_owner='',lease_expires_at=null,attempts=0,next_attempt_at=clock_timestamp(),last_error_code='',last_error='' where id=$1`, job.RunID, raw, job.Next); err != nil {
			return true, err
		}
		return true, tx.Commit(ctx)
	}
	if _, err = tx.Exec(ctx, `update project_auto_update_runs set status='completed',completed_batches=completed_batches+1,result=$2::jsonb,last_error_code='',last_error='',
		lease_owner='',lease_expires_at=null,finished_at=now() where id=$1`, job.RunID, raw); err != nil {
		return true, err
	}
	if err = updateProjectAutomationRunSummaryTx(ctx, tx, job, "completed", "", "", true); err != nil {
		return true, err
	}
	return true, tx.Commit(ctx)
}

func (worker *ProjectAutomationWorker) fail(ctx context.Context, job projectAutomationJob, code string, runErr error, result []byte) error {
	if code == "" {
		code = "external_service_unavailable"
	}
	log.Printf("automation run %d failed (%s): %T", job.RunID, code, runErr)
	message := "project update failed (" + code + ")"
	tx, err := worker.server.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err = lockProjectAutomationRunTx(ctx, tx, job); err != nil {
		return err
	}
	var attempts int
	if err = tx.QueryRow(ctx, `select attempts from project_auto_update_runs where id=$1 for update`, job.RunID).Scan(&attempts); err != nil {
		return err
	}
	terminal := attempts >= 5 || code == "license_denied" || code == "unsupported_source" || code == automationInvalidSource || code == "github_versions_required" || code == "invalid_release"
	status := "pending"
	if terminal {
		status = "dead_letter"
	}
	if _, err = tx.Exec(ctx, `update project_auto_update_runs set status=$2,result=$3::jsonb,last_error_code=$4,last_error=$5,
 checkpoint=case when $3::jsonb ? 'failedReleaseIds' then jsonb_set(checkpoint,'{failed}',$3::jsonb->'failedReleaseIds') else checkpoint end,
		lease_owner='',lease_expires_at=null,next_attempt_at=now()+make_interval(secs=>least(7200,(30*power(2,least(attempts,7)))::integer)),
		finished_at=case when $2='dead_letter' then now() else null end where id=$1`, job.RunID, status, result, code, message); err != nil {
		return err
	}
	if err = updateProjectAutomationRunSummaryTx(ctx, tx, job, status, code, message, terminal); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

const automationInvalidSource = "source_binding_invalid"

func (worker *ProjectAutomationWorker) execute(ctx context.Context, job projectAutomationJob) (map[string]any, string, error) {
	if _, err := authorizeAutomationProject(ctx, worker.server.db, job.ActorID, job.ProjectPublicID, false, true); err != nil {
		return nil, "automation_permission_denied", err
	}
	cfg, err := worker.server.modImportConfigFromSettings(ctx)
	if err != nil {
		return nil, "configuration_error", err
	}
	if err = ensureModImportProviderAvailable(cfg, job.SourceType); err != nil {
		return nil, "credentials_invalid", err
	}
	if job.Kind == "site_downloads" {
		if job.SourceType == "github" && len(job.GameVersions) == 0 {
			return nil, "github_versions_required", errors.New("configure verified gameVersions before mirroring GitHub assets")
		}
		if _, err = requireProjectRedistribution(ctx, worker.server.db, job); err != nil {
			if errors.Is(err, errRedistributionNotAllowed) {
				return nil, "license_denied", err
			}
			return nil, "configuration_error", err
		}
	}
	if job.SourceType == "modrinth" {
		id, verifyErr := verifyModrinthBinding(ctx, cfg, job.ProjectType, job.ExternalID, &job.Manifest)
		if errors.Is(verifyErr, errInvalidAutomationSource) || verifyErr == nil && id != job.ExternalID {
			return nil, automationInvalidSource, errInvalidAutomationSource
		}
		if verifyErr != nil {
			return nil, providerFailureCode(verifyErr), verifyErr
		}
	}
	switch job.Kind {
	case "minecraft_versions":
		if job.SourceType == "github" {
			return nil, "unsupported_source", errors.New("GitHub does not provide authoritative Minecraft compatibility")
		}
		files, loadErr := worker.loadProviderFiles(ctx, job, cfg)
		if loadErr != nil {
			return nil, providerFailureCode(loadErr), loadErr
		}
		result, updateErr := worker.mergeCompatibility(ctx, job, files)
		if errors.Is(updateErr, errProjectAutomationParentUnavailable) {
			return result, "update_conflict", updateErr
		}
		if errors.Is(updateErr, errAutomationPermissionDenied) {
			return result, "automation_permission_denied", updateErr
		}
		result, maintenanceErr := worker.withMaintenanceResult(ctx, job, result, latestProviderFileActivity(files))
		if updateErr == nil && maintenanceErr != nil {
			return result, "maintenance_status_update_failed", maintenanceErr
		}
		return result, "minecraft_version_unmapped", updateErr
	case "changelog":
		releases, loadErr := worker.loadReleases(ctx, job, cfg)
		if loadErr != nil {
			return nil, providerFailureCode(loadErr), loadErr
		}
		result, updateErr := worker.syncChangelogs(ctx, job, releases)
		if updateErr == nil {
			if failed, ok := result["failedReleaseIds"].([]string); ok && len(failed) > 0 {
				return result, "external_service_unavailable", errors.New("release retrieval incomplete")
			}
			if result["partial"] == true {
				return result, "invalid_release", errors.New("invalid provider release data")
			}
		}
		if errors.Is(updateErr, errProjectAutomationParentUnavailable) {
			return result, "update_conflict", updateErr
		}
		if errors.Is(updateErr, errAutomationPermissionDenied) {
			return result, "automation_permission_denied", updateErr
		}
		result, maintenanceErr := worker.withMaintenanceResult(ctx, job, result, latestProviderReleaseActivity(releases))
		if updateErr == nil && maintenanceErr != nil {
			return result, "maintenance_status_update_failed", maintenanceErr
		}
		return result, "update_conflict", updateErr
	case "site_downloads":
		files, loadErr := worker.loadProviderFiles(ctx, job, cfg)
		if loadErr != nil {
			return nil, providerFailureCode(loadErr), loadErr
		}
		result, mirrorErr := worker.mirrorFiles(ctx, job, cfg, files)
		switch {
		case errors.Is(mirrorErr, errRedistributionNotAllowed):
			return result, "license_denied", mirrorErr
		case errors.Is(mirrorErr, errAutomationPermissionDenied):
			return result, "automation_permission_denied", mirrorErr
		case errors.Is(mirrorErr, errProjectAutomationParentUnavailable):
			return result, "update_conflict", mirrorErr
		}
		result, maintenanceErr := worker.withMaintenanceResult(ctx, job, result, latestProviderFileActivity(files))
		if mirrorErr == nil && maintenanceErr != nil {
			return result, "maintenance_status_update_failed", maintenanceErr
		}
		failureCode := "download_failed"
		if errors.Is(mirrorErr, errProjectMirrorScanRejected) {
			failureCode = "project_mirror_scan_rejected"
		}
		return result, failureCode, mirrorErr
	default:
		return nil, "unsupported_source", errors.New("unsupported update kind")
	}
}

func (worker *ProjectAutomationWorker) withMaintenanceResult(ctx context.Context, job projectAutomationJob, result map[string]any, observedAt time.Time) (map[string]any, error) {
	maintenance, err := worker.applyProjectMaintenancePolicy(ctx, job, observedAt, time.Now().UTC())
	if result == nil {
		result = map[string]any{}
	}
	if err == nil {
		result["maintenance"] = maintenance
	}
	return result, err
}

func providerFailureCode(err error) string {
	if errors.Is(err, errInvalidAutomationSource) || errors.Is(err, errProviderSourceNotPublic) {
		return automationInvalidSource
	}
	message := strings.ToLower(err.Error())
	switch {
	case strings.Contains(message, "http 401") || strings.Contains(message, "http 403"):
		return "credentials_invalid"
	case strings.Contains(message, "http 404"):
		return "source_not_found"
	case strings.Contains(message, "http 429"):
		return "provider_rate_limited"
	default:
		return "external_service_unavailable"
	}
}

func (worker *ProjectAutomationWorker) loadProviderFiles(ctx context.Context, job projectAutomationJob, cfg modImportConfig) ([]providerProjectFile, error) {
	switch job.SourceType {
	case "modrinth":
		versions, err := worker.loadModrinthBatch(ctx, job, cfg)
		if err != nil {
			return nil, err
		}
		var files []providerProjectFile
		for _, v := range versions {
			if publicModrinthVersionStatus(v.Status) {
				files = append(files, modrinthVersionProjectFiles(v, job.ExternalID, job.ProjectType)...)
			}
		}
		return files, nil
	case "curseforge":
		return forgeFileBatch(ctx, job, cfg)
	case "github":
		releases, err := worker.loadGitHubReleases(ctx, job, cfg)
		if err != nil {
			return nil, err
		}
		files := make([]providerProjectFile, 0)
		for _, release := range releases {
			for _, asset := range release.Files {
				asset.GameVersions = job.GameVersions
				asset.ProviderProjectID = job.ExternalID
				files = append(files, asset)
			}
		}
		offset := min(job.Checkpoint.Offset, len(files))
		end := min(offset+projectAutomationMaxFilesPerRun, len(files))
		if end < len(files) && job.Next != nil {
			job.Next.GitHubPage = max(job.Checkpoint.GitHubPage, 1)
			job.Next.Offset = end
		}
		return files[offset:end], nil
	default:
		return nil, errors.New("unsupported provider")
	}
}

func (worker *ProjectAutomationWorker) mergeCompatibility(ctx context.Context, job projectAutomationJob, files []providerProjectFile) (map[string]any, error) {
	catalog, err := loadMinecraftVersionConfig(ctx, worker.server.db)
	if err != nil {
		return nil, fmt.Errorf("load Minecraft version configuration for project automation: %w", err)
	}
	versions := make(map[string]bool, len(catalog.Versions))
	for _, version := range catalog.Versions {
		versions[version.Code] = true
	}
	loaders := map[string]bool{}
	for _, loader := range catalog.Loaders {
		loaders[strings.ToLower(loader.Code)] = true
	}
	if job.ProjectType != "mod" {
		loaders = simpleProjectLoaders[job.ProjectType]
	}
	recognizedVersions, recognizedLoaders := map[string]bool{}, map[string]bool{}
	unmappedVersions, unmappedLoaders := map[string]bool{}, map[string]bool{}
	pairs := map[string][2]string{}
	for _, file := range files {
		for _, version := range uniqueTrimmed(file.GameVersions, 100) {
			if versions[version] {
				recognizedVersions[version] = true
			} else {
				unmappedVersions[version] = true
			}
		}
		for _, loader := range projectLoaders(job.ProjectType, file.Loaders) {
			loader = strings.ToLower(loader)
			if loaders[loader] {
				recognizedLoaders[loader] = true
			} else {
				unmappedLoaders[loader] = true
			}
		}
		for _, version := range file.GameVersions {
			if !versions[version] {
				continue
			}
			for _, loader := range projectLoaders(job.ProjectType, file.Loaders) {
				loader = strings.ToLower(loader)
				if loaders[loader] {
					pairs[loader+"\x00"+version] = [2]string{loader, version}
				}
			}
		}
	}
	tx, err := worker.server.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	if err = lockProjectAutomationRunTx(ctx, tx, job); err != nil {
		return nil, err
	}
	aggregate := simpleProjectAggregate
	if job.ProjectType == "mod" {
		aggregate = "mod"
	}
	target, err := lockProjectRevisionTargetTx(ctx, tx, aggregate, job.InternalID)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && (target.reviewStatus != "approved" || target.publicID != job.ProjectPublicID || target.projectType != job.ProjectType) {
		return nil, errProjectAutomationParentUnavailable
	}
	if err != nil {
		return nil, err
	}
	if _, err = authorizeAutomationProject(ctx, tx, job.ActorID, job.ProjectPublicID, false, true); err != nil {
		return nil, err
	}
	var added int64
	if job.ProjectType == "mod" {
		if len(pairs) > 0 {
			pairLoaders := make([]string, 0, len(pairs))
			pairVersions := make([]string, 0, len(pairs))
			for _, pair := range pairs {
				pairLoaders = append(pairLoaders, pair[0])
				pairVersions = append(pairVersions, pair[1])
			}
			tag, err := tx.Exec(ctx, `insert into mod_loader_compatibilities(mod_id,loader,minecraft_version)
                select $1,item.loader,item.version from unnest($2::text[],$3::text[]) item(loader,version)
                order by item.loader,item.version on conflict do nothing`, job.InternalID, pairLoaders, pairVersions)
			if err != nil {
				return nil, err
			}
			added = tag.RowsAffected()
		}
	} else {
		err = tx.QueryRow(ctx, `with additions as (
            select array(select v from unnest($3::text[]) v where v<>all(p.minecraft_versions) order by v) versions,
                array(select l from unnest($4::text[]) l where l<>all(p.loaders) order by l) loaders
            from simple_projects p where p.id=$1 and p.project_type=$2
        ), updated as (
            update simple_projects p set minecraft_versions=p.minecraft_versions||a.versions,loaders=p.loaders||a.loaders,updated_at=now()
            from additions a where p.id=$1 and p.project_type=$2 and (cardinality(a.versions)>0 or cardinality(a.loaders)>0)
            returning cardinality(a.versions)+cardinality(a.loaders) as added
        ) select coalesce(max(added),0) from updated`, job.InternalID, job.ProjectType, mapKeys(recognizedVersions), mapKeys(recognizedLoaders)).Scan(&added)
		if err != nil {
			return nil, err
		}
	}
	if added > 0 {
		if target.publishedRevisionID == nil {
			return nil, errProjectAutomationParentUnavailable
		}
		if err = publishAutomatedCompatibility(ctx, tx, job, target.publishedRevisionID); err != nil {
			return nil, err
		}
	}
	if err = tx.Commit(ctx); err != nil {
		return nil, err
	}
	result := map[string]any{"relationsAdded": added, "versionsSeen": mapKeys(recognizedVersions), "loadersSeen": mapKeys(recognizedLoaders),
		"unmappedVersions": mapKeys(unmappedVersions), "unmappedLoaders": mapKeys(unmappedLoaders)}
	if len(unmappedVersions) > 0 || len(unmappedLoaders) > 0 {
		result["partial"] = true
	}
	return result, nil
}

func mapKeys(values map[string]bool) []string {
	result := make([]string, 0, len(values))
	for value := range values {
		if strings.TrimSpace(value) != "" {
			result = append(result, value)
		}
	}
	sort.Strings(result)
	return result
}

type projectAutomationRelease struct {
	Issue        string
	ID           string
	Version      string
	Body         string
	PublishedAt  time.Time
	GameVersions []string
	Loaders      []string
	URL          string
	Files        []providerProjectFile
}

func (worker *ProjectAutomationWorker) loadReleases(ctx context.Context, job projectAutomationJob, cfg modImportConfig) ([]projectAutomationRelease, error) {
	switch job.SourceType {
	case "modrinth":
		raw, err := worker.loadModrinthBatch(ctx, job, cfg)
		if err != nil {
			return nil, err
		}
		result := make([]projectAutomationRelease, 0, len(raw))
		for _, item := range raw {
			if !publicModrinthVersionStatus(item.Status) {
				continue
			}
			published, _ := time.Parse(time.RFC3339, item.DatePublished)
			release := projectAutomationRelease{ID: item.ID, Version: firstNonEmpty(item.VersionNumber, item.Name, item.ID), Body: item.Changelog,
				PublishedAt: published, GameVersions: item.GameVersions, Loaders: projectLoaders(job.ProjectType, item.Loaders), URL: "https://modrinth.com/project/" + job.ExternalID + "/version/" + item.ID}
			for _, file := range item.Files {
				release.Files = append(release.Files, providerProjectFile{ID: item.ID + ":" + file.FileName, Source: "modrinth", DisplayName: item.Name,
					FileName: file.FileName, VersionName: release.Version, ReleaseChannel: normalizeReleaseChannel(item.VersionType), GameVersions: item.GameVersions,
					Loaders: release.Loaders, PublishedAt: published, SizeBytes: file.Size, SHA1: file.Hashes["sha1"], SHA512: file.Hashes["sha512"], DirectURL: file.URL})
			}
			result = append(result, release)
		}
		return result, nil
	case "curseforge":
		files, err := forgeFileBatch(ctx, job, cfg)
		if err != nil {
			return nil, err
		}
		return worker.forgeReleases(ctx, job, cfg, files)
	case "github":
		return worker.loadGitHubReleases(ctx, job, cfg)
	default:
		return nil, errors.New("unsupported provider")
	}
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			return value
		}
	}
	return "external-release"
}

func (worker *ProjectAutomationWorker) loadGitHubReleases(ctx context.Context, job projectAutomationJob, cfg modImportConfig) ([]projectAutomationRelease, error) {
	repository := job.ExternalID
	page := max(job.Checkpoint.GitHubPage, 1)
	client, err := newProviderHTTPClient(time.Duration(cfg.RequestTimeoutSeconds)*time.Second, cfg.GitHub.BaseURL)
	if err != nil {
		return nil, err
	}
	var raw []struct {
		ID          int64  `json:"id"`
		TagName     string `json:"tag_name"`
		Name        string `json:"name"`
		Body        string `json:"body"`
		HTMLURL     string `json:"html_url"`
		PublishedAt string `json:"published_at"`
		Prerelease  bool   `json:"prerelease"`
		Draft       *bool  `json:"draft"`
		Assets      []struct {
			ID                 int64  `json:"id"`
			Name               string `json:"name"`
			Size               int64  `json:"size"`
			DownloadCount      int64  `json:"download_count"`
			BrowserDownloadURL string `json:"browser_download_url"`
			ContentType        string `json:"content_type"`
		} `json:"assets"`
	}
	var hasNext bool
	body, err := readProviderPage(ctx, client, cfg.GitHub.BaseURL+"/repos/"+repository+fmt.Sprintf("/releases?per_page=100&page=%d", page), publicProviderHeaders(cfg.UserAgent), maxModImportResponseBytes, &hasNext)
	if err != nil {
		return nil, err
	}
	if err = json.Unmarshal(body, &raw); err != nil || raw == nil || len(raw) > 100 {
		return nil, errors.New("invalid release page")
	}
	// Count raw results, including draft releases.
	if (len(raw) == 100 || hasNext) && job.Next != nil {
		job.Next.GitHubPage = page + 1
	}
	result := make([]projectAutomationRelease, 0, len(raw))
	for _, item := range raw {
		if item.Draft == nil || *item.Draft {
			continue
		}
		published, _ := time.Parse(time.RFC3339, item.PublishedAt)
		release := projectAutomationRelease{ID: fmt.Sprint(item.ID), Version: firstNonEmpty(item.TagName, item.Name, fmt.Sprint(item.ID)), Body: item.Body,
			PublishedAt: published, URL: item.HTMLURL}
		channel := "release"
		if item.Prerelease {
			channel = "beta"
		}
		for _, asset := range item.Assets {
			release.Files = append(release.Files, providerProjectFile{ID: fmt.Sprint(asset.ID), Source: "github", DisplayName: firstNonEmpty(item.Name, item.TagName),
				FileName: asset.Name, VersionName: release.Version, ReleaseChannel: channel, PublishedAt: published, SizeBytes: asset.Size,
				DownloadCount: asset.DownloadCount, DirectURL: asset.BrowserDownloadURL})
		}
		result = append(result, release)
	}
	return result, nil
}

func (worker *ProjectAutomationWorker) syncChangelogs(ctx context.Context, job projectAutomationJob, releases []projectAutomationRelease) (map[string]any, error) {
	skippedUnknownVersions := 0
	catalog, err := loadMinecraftVersionConfig(ctx, worker.server.db)
	if err != nil {
		return nil, fmt.Errorf("load Minecraft version configuration for changelog synchronization: %w", err)
	}
	var currentVersions []string
	issues := map[string]string{}
	receipts := job.Checkpoint.Receipts
	if receipts == nil {
		receipts = map[string]string{}
	}
	failed := map[string]bool{}
	for _, id := range job.Checkpoint.Failed {
		failed[id] = true
	}
	for _, release := range releases {
		if release.Issue == "" && len(release.GameVersions) == 0 {
			currentVersions, err = worker.currentProjectVersions(ctx, job)
			if err != nil {
				return nil, fmt.Errorf("load project versions for changelog synchronization: %w", err)
			}
			break
		}
	}
	for _, release := range releases {
		delete(failed, release.ID)
		if _, done := receipts[release.ID]; done {
			continue
		}
		if release.Issue != "" {
			if release.Issue == "changelog fetch failed" {
				failed[release.ID] = true
			}
			issues[release.ID] = release.Issue
			continue
		}
		if release.PublishedAt.IsZero() || release.ID == "" {
			issues[release.ID] = "missing release ID or invalid publication date"
			continue
		}
		release.PublishedAt = release.PublishedAt.UTC()
		release.Version = strings.TrimSpace(release.Version)
		release.URL = strings.TrimSpace(release.URL)
		rawMinecraftVersions := uniqueTrimmed(release.GameVersions, 100)
		candidateVersions := release.GameVersions
		if len(candidateVersions) == 0 {
			candidateVersions = currentVersions
		}
		resolvedVersions, unmappedVersions, resolveErr := classifyMinecraftVersionCodes(catalog, candidateVersions, 100)
		if resolveErr != nil || len(resolvedVersions) == 0 {
			skippedUnknownVersions++
			issues[release.ID] = "no recognized Minecraft version"
			continue
		}
		release.GameVersions = resolvedVersions
		body := strings.TrimSpace(release.Body)
		if body == "" {
			body = "[View the external release](" + release.URL + ")"
		}
		candidate := projectChangelogSnapshot{EventAt: release.PublishedAt, MinecraftVersions: release.GameVersions, ProjectVersion: release.Version, DefaultLocale: "en-US", Localizations: []projectChangelogLocalization{{Locale: "en-US", BodyMarkdown: body}}}
		if err := normalizeProjectChangelogSnapshot(&candidate); err != nil || strings.ContainsRune(body, 0) || strings.ContainsRune(release.Version, 0) {
			issues[release.ID] = "invalid date, version or changelog text"
			if err != nil {
				issues[release.ID] = err.Error()
			}
			continue
		}
		releaseMetadata := map[string]any{"minecraftVersions": release.GameVersions, "loaders": release.Loaders,
			"rawMinecraftVersions": rawMinecraftVersions, "unmappedMinecraftVersions": unmappedVersions}
		legacySignature, _ := json.Marshal(map[string]any{"body": body, "metadata": releaseMetadata})
		legacyHash := fmt.Sprintf("%x", sha256.Sum256(legacySignature))
		bodyHash := changelogReleaseHash(release, body, releaseMetadata)
		tx, err := worker.server.db.Begin(ctx)
		if err != nil {
			return nil, err
		}
		if err = lockProjectAutomationRunTx(ctx, tx, job); err != nil {
			_ = tx.Rollback(ctx)
			return nil, err
		}
		_, status, err := readProjectNameAndStatus(ctx, tx, job.ProjectType, job.InternalID, true)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && status != "approved") {
			_ = tx.Rollback(ctx)
			return nil, errProjectAutomationParentUnavailable
		}
		if err != nil {
			_ = tx.Rollback(ctx)
			return nil, err
		}
		binding, lookupErr := lockManagedChangelogReleaseTx(ctx, tx, job.RouteID, job.SourceType, release.ID, bodyHash)
		if lookupErr != nil && !errors.Is(lookupErr, pgx.ErrNoRows) {
			_ = tx.Rollback(ctx)
			return nil, lookupErr
		}
		if _, err = authorizeAutomationProject(ctx, tx, job.ActorID, job.ProjectPublicID, false, true); err != nil {
			_ = tx.Rollback(ctx)
			return nil, err
		}
		// The previous signature omitted the version, timestamp and URL. Recover
		// them from the last approved upstream revision, even after a manual edit.
		if lookupErr == nil && binding.bodyHash == legacyHash && binding.publicID != nil {
			var old projectChangelogSnapshot
			var oldURL string
			err = tx.QueryRow(ctx, `select revision.snapshot,coalesce(request.metadata->>'externalURL','')
				from content_revisions revision join change_requests request on request.proposed_revision_id=revision.id
				where revision.aggregate_type=$1 and revision.aggregate_key=$2 and revision.source='auto_update'
					and request.status='approved' and request.metadata->>'externalReleaseId'=$3
				order by revision.revision_no desc limit 1`, projectChangelogAggregate, *binding.publicID, release.ID).Scan(&old, &oldURL)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				_ = tx.Rollback(ctx)
				return nil, err
			}
			if err == nil && old.ProjectVersion == release.Version && oldURL == release.URL &&
				old.EventAt.Equal(release.PublishedAt) {
				if _, err = tx.Exec(ctx, `update external_release_bindings set external_body_hash=$4
					where project_route_id=$1 and source_type=$2 and external_release_id=$3`, job.RouteID, job.SourceType, release.ID, bodyHash); err != nil {
					_ = tx.Rollback(ctx)
					return nil, err
				}
				binding.bodyHash = bodyHash
			}
			err = nil
		}
		outcome := ""
		if errors.Is(lookupErr, pgx.ErrNoRows) {
			var internalID int64
			var publicID string
			if err = tx.QueryRow(ctx, `insert into project_changelogs(object_route_id,event_at,minecraft_versions,project_version,default_locale,created_by)
				values($1,$2,$3,$4,'en-US',$5) returning id,public_id`, job.RouteID, release.PublishedAt, uniqueTrimmed(release.GameVersions, 100), release.Version, job.ActorID).Scan(&internalID, &publicID); err != nil {
				_ = tx.Rollback(ctx)
				return nil, err
			}
			snapshot := projectChangelogSnapshot{EventAt: release.PublishedAt, MinecraftVersions: uniqueTrimmed(release.GameVersions, 100), ProjectVersion: release.Version,
				DefaultLocale: "en-US", Localizations: []projectChangelogLocalization{{Locale: "en-US", BodyMarkdown: body}}, Reason: "Automated external release synchronization"}
			raw, _ := json.Marshal(snapshot)
			revision, createErr := createContentRevisionTx(ctx, tx, createContentRevisionParams{EntityType: projectChangelogAggregate, EntityID: internalID,
				AggregateType: projectChangelogAggregate, AggregateKey: publicID, Snapshot: raw, Reason: snapshot.Reason, ActorID: job.ActorID,
				Source: "auto_update", Status: "approved", Metadata: map[string]any{"source": job.SourceType, "externalReleaseId": release.ID, "externalURL": release.URL}})
			if createErr != nil {
				_ = tx.Rollback(ctx)
				return nil, createErr
			}
			if err = applyProjectChangelogSnapshotTx(ctx, tx, internalID, job.RouteID, revision.RevisionID, job.ActorID, snapshot); err != nil {
				_ = tx.Rollback(ctx)
				return nil, err
			}
			metadata, _ := json.Marshal(releaseMetadata)
			_, err = tx.Exec(ctx, `insert into external_release_bindings(project_route_id,source_type,external_release_id,changelog_public_id,external_body_hash,external_url,metadata)
				values($1,$2,$3,$4,$5,$6,$7::jsonb)`, job.RouteID, job.SourceType, release.ID, publicID, bodyHash, release.URL, metadata)
			outcome = "created"
		} else if binding.bodyHash == bodyHash {
			outcome = "unchanged"
		} else if binding.manual || binding.publicID == nil {
			outcome = "manualOverrideConflicts"
			metadata, _ := json.Marshal(map[string]any{"upstreamChanged": true, "latestHash": bodyHash, "externalURL": release.URL,
				"minecraftVersions": release.GameVersions, "loaders": release.Loaders, "rawMinecraftVersions": rawMinecraftVersions,
				"unmappedMinecraftVersions": unmappedVersions})
			_, err = tx.Exec(ctx, `update external_release_bindings set metadata=metadata||$4::jsonb,external_url=$5,updated_at=now()
				where project_route_id=$1 and source_type=$2 and external_release_id=$3`,
				job.RouteID, job.SourceType, release.ID, metadata, release.URL)
		} else {
			if binding.entryID == 0 {
				_ = tx.Rollback(ctx)
				return nil, pgx.ErrNoRows
			}
			snapshot := projectChangelogSnapshot{EventAt: release.PublishedAt, MinecraftVersions: uniqueTrimmed(release.GameVersions, 100), ProjectVersion: release.Version,
				DefaultLocale: "en-US", Localizations: []projectChangelogLocalization{{Locale: "en-US", BodyMarkdown: body}}, Reason: "Automated external release synchronization"}
			raw, _ := json.Marshal(snapshot)
			revision, createErr := createContentRevisionTx(ctx, tx, createContentRevisionParams{EntityType: projectChangelogAggregate, EntityID: binding.entryID,
				AggregateType: projectChangelogAggregate, AggregateKey: *binding.publicID, BaseRevision: binding.publishedRevisionID, Snapshot: raw, Reason: snapshot.Reason,
				ActorID: job.ActorID, Source: "auto_update", Status: "approved", Metadata: map[string]any{"source": job.SourceType, "externalReleaseId": release.ID, "externalURL": release.URL}})
			if createErr != nil {
				_ = tx.Rollback(ctx)
				return nil, createErr
			}
			if err = applyProjectChangelogSnapshotTx(ctx, tx, binding.entryID, job.RouteID, revision.RevisionID, job.ActorID, snapshot); err == nil {
				metadata, _ := json.Marshal(releaseMetadata)
				_, err = tx.Exec(ctx, `update external_release_bindings set external_body_hash=$4,external_url=$5,metadata=$6::jsonb,updated_at=now()
					where project_route_id=$1 and source_type=$2 and external_release_id=$3`,
					job.RouteID, job.SourceType, release.ID, bodyHash, release.URL, metadata)
			}
			outcome = "updated"
		}
		if err != nil {
			_ = tx.Rollback(ctx)
			return nil, err
		}
		// The page receipt and the revision/notification commit together.
		if job.RunID > 0 {
			var tag pgconn.CommandTag
			if tag, err = tx.Exec(ctx, `update project_auto_update_runs set checkpoint=jsonb_set(coalesce(checkpoint,'{}'),'{receipts}',coalesce(checkpoint->'receipts','{}')||jsonb_build_object($2::text,$3::text)) where id=$1`, job.RunID, release.ID, outcome); err != nil || tag.RowsAffected() != 1 {
				if err == nil {
					err = errProjectAutomationLeaseLost
				}
				_ = tx.Rollback(ctx)
				return nil, err
			}
		}
		if err = tx.Commit(ctx); err != nil {
			return nil, err
		}
		receipts[release.ID] = outcome
	}
	ids := mapKeys(failed)
	for _, id := range ids {
		issues[id] = "changelog fetch failed"
	}
	result := releaseReceiptCounts(receipts)
	result["partial"] = len(issues) > 0
	result["failedReleaseIds"] = ids
	result["releaseIssues"] = issues
	result["skippedUnknownMinecraftVersions"] = skippedUnknownVersions
	return result, nil
}

func releaseReceiptCounts(receipts map[string]string) map[string]any {
	counts := map[string]any{"created": 0, "updated": 0, "unchanged": 0, "manualOverrideConflicts": 0}
	for _, kind := range receipts {
		if v, ok := counts[kind].(int); ok {
			counts[kind] = v + 1
		}
	}
	return counts
}

func changelogReleaseHash(release projectAutomationRelease, body string, metadata map[string]any) string {
	data, _ := json.Marshal(map[string]any{
		"version": release.Version, "publishedAt": release.PublishedAt.UTC(), "url": release.URL,
		"body": body, "metadata": metadata,
	})
	return fmt.Sprintf("v2:%x", sha256.Sum256(data))
}

type managedChangelogRelease struct {
	publicID            *string
	entryID             int64
	publishedRevisionID *int64
	bodyHash            string
	manual              bool
}

func lockManagedChangelogReleaseTx(ctx context.Context, tx pgx.Tx, routeID int64, sourceType, releaseID, bodyHash string) (managedChangelogRelease, error) {
	var binding managedChangelogRelease
	err := tx.QueryRow(ctx, `select changelog_public_id,external_body_hash,manual_override from external_release_bindings
		where project_route_id=$1 and source_type=$2 and external_release_id=$3`,
		routeID, sourceType, releaseID).Scan(&binding.publicID, &binding.bodyHash, &binding.manual)
	if err != nil || binding.bodyHash == bodyHash {
		return binding, err
	}

	// Editors lock the revision aggregate and its entry before marking a binding
	// as manual. Keep the same order and reread the binding after waiting.
	if binding.publicID != nil {
		if err = lockContentAggregateTx(ctx, tx, projectChangelogAggregate, *binding.publicID); err != nil {
			return binding, fmt.Errorf("lock content aggregate: %w", err)
		}
		err = tx.QueryRow(ctx, `select id,published_revision_id from project_changelogs
			where public_id=$1 and object_route_id=$2 and status='active' for update`,
			*binding.publicID, routeID).Scan(&binding.entryID, &binding.publishedRevisionID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return binding, fmt.Errorf("lock managed changelog: %w", err)
		}
	}
	err = tx.QueryRow(ctx, `select external_body_hash,manual_override from external_release_bindings
		where project_route_id=$1 and source_type=$2 and external_release_id=$3
		and changelog_public_id is not distinct from $4::text for update`,
		routeID, sourceType, releaseID, binding.publicID).Scan(&binding.bodyHash, &binding.manual)
	if errors.Is(err, pgx.ErrNoRows) {
		return binding, errors.New("managed changelog binding changed while synchronizing release")
	}
	return binding, err
}

func (worker *ProjectAutomationWorker) currentProjectVersions(ctx context.Context, job projectAutomationJob) ([]string, error) {
	var versions []string
	var err error
	if job.ProjectType == "mod" {
		err = worker.server.db.QueryRow(ctx, `select coalesce(array_agg(distinct minecraft_version order by minecraft_version),'{}'::text[])
			from mod_loader_compatibilities where mod_id=$1`, job.InternalID).Scan(&versions)
	} else {
		err = worker.server.db.QueryRow(ctx, `select minecraft_versions from simple_projects where id=$1 and project_type=$2`, job.InternalID, job.ProjectType).Scan(&versions)
	}
	return versions, err
}

func requireProjectRedistribution(ctx context.Context, query databaseQuery, job projectAutomationJob) (string, error) {
	license, allowed, err := projectRedistributionPolicy(ctx, query, job.ProjectType, job.InternalID)
	if err != nil {
		return "", fmt.Errorf("read project redistribution policy: %w", err)
	}
	if !allowed && !(job.LicenseOverride && strings.TrimSpace(job.OverrideReason) != "" && strings.TrimSpace(job.OverrideSource) != "") {
		return "", fmt.Errorf("%w: %q", errRedistributionNotAllowed, license)
	}
	return license, nil
}

type mirrorState struct {
	id, size                 int64
	status, fileStatus, scan string
	metadata                 []byte
	held, withdrawn          bool
}

func (worker *ProjectAutomationWorker) mirrorStates(ctx context.Context, job projectAutomationJob, files []providerProjectFile) (map[string]mirrorState, error) {
	ids := make([]string, len(files))
	for i, file := range files {
		ids[i] = file.ID
	}
	rows, err := worker.server.db.Query(ctx, `select mirror.external_file_id,mirror.id,mirror.byte_size,mirror.status,mirror.metadata,mirror.metadata ? 'publicationHold',mirror.metadata ? 'withdrawn',
 coalesce(file.status,''),coalesce(file.scan_status,'')
 from mirrored_project_files mirror left join oss_files file on file.id=mirror.oss_file_id
 where mirror.project_route_id=$1 and mirror.source_type=$2 and mirror.external_file_id=any($3::text[])`, job.RouteID, job.SourceType, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	states := make(map[string]mirrorState, len(files))
	for rows.Next() {
		var id string
		var state mirrorState
		if err = rows.Scan(&id, &state.id, &state.size, &state.status, &state.metadata, &state.held, &state.withdrawn, &state.fileStatus, &state.scan); err != nil {
			return nil, err
		}
		states[id] = state
	}
	return states, rows.Err()
}

func (worker *ProjectAutomationWorker) mirrorFiles(ctx context.Context, job projectAutomationJob, cfg modImportConfig, files []providerProjectFile) (map[string]any, error) {
	client, ossCfg, err := worker.server.ossClient(ctx)
	if err != nil {
		return nil, fmt.Errorf("OSS unavailable: %w", err)
	}
	queued, existing, awaitingScan, scanFailures, review := 0, 0, 0, 0, 0
	result := func() map[string]any {
		return map[string]any{
			"queuedForScan": queued,
			"existing":      existing,
			"awaitingScan":  awaitingScan,
			"scanFailures":  scanFailures,
			"needsReview":   review,
		}
	}
	// A content digest may be listed under several versions on the same page.
	// Process a provider file just once, including the initial unregistered case.
	seen := make(map[string]bool, len(files))
	files = slices.DeleteFunc(slices.Clone(files), func(f providerProjectFile) bool {
		if seen[f.ID] {
			return true
		}
		seen[f.ID] = true
		return false
	})
	states, err := worker.mirrorStates(ctx, job, files)
	if err != nil {
		return result(), fmt.Errorf("load mirror state: %w", err)
	}
	for _, file := range files {
		if queued >= projectAutomationMaxFilesPerRun {
			// Revisit this bounded batch. Existing file IDs are skipped on
			// the next pass, so a multi-file version cannot lose its tail.
			if job.Next != nil {
				*job.Next = job.Checkpoint
				job.Next.Revisit = true
			}
			break
		}
		if file.SizeBytes <= 0 || file.SizeBytes > projectAutomationMaxFileBytes || !validProviderDownloadURL(file.DirectURL) || !projectFileExtensionAllowed(job.ProjectType, strings.ToLower(filepath.Ext(file.FileName))) {
			review++
			continue
		}
		if state, ok := states[file.ID]; ok {
			mirrorID, currentSize, currentStatus, currentMetadata, heldForPublication, currentFileStatus, currentScanStatus := state.id, state.size, state.status, state.metadata, state.held, state.fileStatus, state.scan
			if state.withdrawn {
				review++
				continue
			}
			existing++
			var previous providerProjectFile
			if decodeErr := json.Unmarshal(currentMetadata, &previous); decodeErr != nil {
				if _, updateErr := worker.mutateProjectAutomationRun(ctx, job, `update mirrored_project_files set status='review'
					where id=$1 and status<>'ready'`, mirrorID); updateErr != nil {
					return result(), fmt.Errorf("mark corrupt project mirror metadata for review: %w", updateErr)
				}
				review++
				continue
			}
			previousSignature, incomingSignature := providerFileHashSignature(previous), providerFileHashSignature(file)
			if currentSize != file.SizeBytes || previousSignature != "" && incomingSignature != "" && previousSignature != incomingSignature {
				if _, updateErr := worker.mutateProjectAutomationRun(ctx, job, `update mirrored_project_files set status='source_changed'
					where id=$1 and metadata=$2::jsonb and not(metadata ? 'withdrawn')`, mirrorID, currentMetadata); updateErr != nil {
					return result(), fmt.Errorf("mark changed project mirror source: %w", updateErr)
				}
				review++
				continue
			}
			switch currentStatus {
			case "failed":
				scanFailures++
				review++
			case "review":
				corrected := job.SourceType == "github" && len(job.GameVersions) > 0 && len(previous.GameVersions) == 0
				if (!heldForPublication && !corrected) || previous.ProviderProjectID != job.ExternalID {
					review++
					continue
				}
				// Only a clean mirror held by a publication policy can be reconsidered.
				// Other review reasons (metadata and Minecraft versions) remain manual.
				tag, updateErr := worker.mutateProjectAutomationRun(ctx, job, `update mirrored_project_files
					set status='scanning', promote_after=now(), promote_attempts=0,promote_error='',
            metadata=case when $3 then jsonb_set(metadata-'publicationHold','{gameVersions}',to_jsonb($4::text[])) else metadata-'publicationHold' end
            where id=$1 and status='review' and (metadata ? 'publicationHold' or $3)
            and metadata->>'providerProjectId'=$2 and not(metadata ? 'withdrawn') and metadata=$5::jsonb`, mirrorID, job.ExternalID, corrected, job.GameVersions, currentMetadata)
				if updateErr != nil {
					return result(), fmt.Errorf("resume project mirror publication: %w", updateErr)
				}
				if tag.RowsAffected() == 1 {
					awaitingScan++
				} else {
					review++
				}
			case "source_changed":
				review++
			case "scanning", "ready":
				if currentScanStatus == "rejected" || currentFileStatus == "deleted" || currentFileStatus == "" {
					// Only the locked reconciler persists scan transitions.
					scanFailures++
					review++
				} else if currentScanStatus == "pending" {
					awaitingScan++
				} else if currentStatus == "scanning" {
					awaitingScan++
				}
			}
			continue
		}
		objectKey := buildOSSObjectKeyForFile(ossRoleRoot(ossCfg, ossPrivate), "project/download/automated/"+job.ProjectPublicID, file.FileName)
		size, digest, downloadErr := worker.uploadProviderFile(ctx, job, client, ossCfg, objectKey, file, cfg)
		if downloadErr != nil {
			return result(), downloadErr
		}
		if size > 0 {
			if err = worker.registerDownloadedProjectMirror(ctx, job, ossCfg, file, objectKey, size, digest); err != nil {
				// The registration may still commit. Only its precommitted expiry owns deletion.
				return result(), err
			}
		}
		queued++
	}
	if scanFailures > 0 {
		return result(), fmt.Errorf("%w: %d file(s) require a clean rescan", errProjectMirrorScanRejected, scanFailures)
	}
	return result(), nil
}

// Verify current project authority after the external download. The run fence
// holds the setting and bound source, including any written redistribution grant.
var errNoReusableMirror = errors.New("no matching verified project bytes")

func (worker *ProjectAutomationWorker) registerDownloadedProjectMirror(ctx context.Context, job projectAutomationJob, cfg ossConfigPayload, file providerProjectFile, objectKey string, size int64, digest string) error {
	tx, err := worker.server.db.Begin(ctx)
	if err != nil {
		return err
	}
	if cfg.revision != [32]byte{} {
		if err = worker.server.lockOSSSettingsRevision(ctx, tx, cfg); err != nil {
			_ = tx.Rollback(ctx)
			return err
		}
	}
	return registerProjectMirrorTx(ctx, tx, job, cfg, file, objectKey, size, digest)
}

// Register the verified copy and consume its staging receipt atomically.
func registerProjectMirrorTx(ctx context.Context, tx pgx.Tx, job projectAutomationJob, cfg ossConfigPayload, file providerProjectFile, objectKey string, size int64, digest string) error {
	defer tx.Rollback(ctx)
	if err := lockProjectAutomationRunTx(ctx, tx, job); err != nil {
		return err
	}
	approved, err := projectFileTargetIsApprovedTx(ctx, tx, job.ProjectType, job.InternalID)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && !approved {
		return errProjectAutomationParentUnavailable
	}
	if err != nil {
		return err
	}
	if _, err = authorizeAutomationProject(ctx, tx, job.ActorID, job.ProjectPublicID, false, true); err != nil {
		return err
	}
	license, err := requireProjectRedistribution(ctx, tx, job)
	if err != nil {
		return err
	}
	// The external project is taken from the validated source binding. Keep it
	// with the provider snapshot for inspection after the project is rebound.
	if job.ExternalID != "" {
		file.ProviderProjectID = job.ExternalID
	}
	metadata, err := json.Marshal(file)
	if err != nil {
		return err
	}
	var ossFileID int64
	policy, _ := json.Marshal([]any{job.ExternalID, license, job.LicenseOverride, job.OverrideReason, job.OverrideSource})
	boundary := fmt.Sprintf("%x", sha256.Sum256(policy))
	if objectKey == "" {
		err = tx.QueryRow(ctx, `select f.id from mirrored_project_files m join oss_files f on f.id=m.oss_file_id
       where m.project_route_id=$1 and m.source_type=$2 and m.file_sha256=$3 and m.byte_size=$4 and m.license_spdx_id=$5
       and m.license_boundary=$6 and m.status in ('scanning','ready') and not(m.metadata ? 'withdrawn')
       and f.status='active' and f.scan_status in ('pending','clean','trusted_generated') and f.source='project_auto_update'
       and f.sha256=$3 and f.size_bytes=$4 and f.bucket=$7 and f.api_endpoint=$8 and f.region=$9 and f.use_cname=$10
       order by f.id limit 1 for share of f,m`, job.RouteID, job.SourceType, digest, size, license, boundary, cfg.Bucket, cfg.Endpoint, cfg.Region, cfg.UseCName || isCustomOSSEndpoint(cfg.Endpoint)).Scan(&ossFileID)
		if errors.Is(err, pgx.ErrNoRows) {
			return errNoReusableMirror
		}
		if err != nil {
			return err
		}
	} else {
		err = tx.QueryRow(ctx, `insert into oss_files(bucket,endpoint,region,object_key,category,source,original_name,source_original_name,
        content_type,size_bytes,source_size_bytes,sha256,status,scan_status,api_endpoint,use_cname,stored_sha256) values($1,$2,$3,$4,$5,'project_auto_update',$6,$6,
        'application/octet-stream',$7,$7,$8,'active','pending',$9,$10,$8) returning id`, cfg.Bucket, cfg.displayEndpoint(), cfg.Region, objectKey, ossCategoryFromObjectKey(ossBusinessKey(cfg, objectKey), cfg.Prefix), file.FileName, size, digest, cfg.Endpoint, cfg.UseCName || isCustomOSSEndpoint(cfg.Endpoint)).Scan(&ossFileID)
		if err != nil {
			return err
		}
	}
	_, err = tx.Exec(ctx, `insert into mirrored_project_files(project_route_id,source_type,external_file_id,file_sha256,byte_size,oss_file_id,
        license_spdx_id,status,metadata,license_boundary) values($1,$2,$3,$4,$5,$6,$7,'scanning',$8::jsonb,$9)`, job.RouteID, job.SourceType, file.ID, digest, size, ossFileID, license, metadata, boundary)
	if err != nil {
		return err
	}
	// A claimed or previously attempted deletion can still reach the provider.
	// Register only while this exact transfer's unclaimed receipt can be canceled.
	if objectKey == "" {
		return tx.Commit(ctx)
	}
	tag, err := tx.Exec(ctx, `delete from oss_object_deletion_outbox
		where bucket=$1 and endpoint=$2 and object_key=$3 and oss_file_id is null and reason=$4
		  and status='pending' and attempts=0 and replay_count=0 and put_until is null and put_token is null`, cfg.Bucket, cfg.Endpoint, objectKey, projectMirrorUploadExpiryReason)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return errors.New("project mirror upload is no longer available for registration")
	}
	return tx.Commit(ctx)
}

func providerFileHashSignature(file providerProjectFile) string {
	if value := strings.ToLower(strings.TrimSpace(file.SHA512)); value != "" {
		return "sha512:" + value
	}
	if value := strings.ToLower(strings.TrimSpace(file.SHA1)); value != "" {
		return "sha1:" + value
	}
	return ""
}

type spooledProviderFile struct {
	release func()
	File    *os.File
	Path    string
	Size    int64
	SHA256  string
}

func (file *spooledProviderFile) Close() {
	if file == nil {
		return
	}
	if file.File != nil {
		_ = file.File.Close()
	}
	if file.Path != "" {
		_ = os.Remove(file.Path)
	}
	if file.release != nil {
		file.release()
	}
}

func (worker *ProjectAutomationWorker) uploadProviderFile(ctx context.Context, job projectAutomationJob, client *aliyunoss.Client, ossCfg ossConfigPayload,
	objectKey string, file providerProjectFile, cfg modImportConfig) (int64, string, error) {
	acquireCtx, cancel := context.WithTimeout(ctx, time.Duration(cfg.RequestTimeoutSeconds)*time.Second)
	defer cancel()
	slot, err := acquireProjectAutomationMirrorSlot(acquireCtx, worker.server.db)
	if err != nil {
		return 0, "", fmt.Errorf("acquire global project mirror capacity: %w", err)
	}
	defer slot.Release()
	ctx, endTransfer := context.WithTimeout(ctx, 25*time.Minute)
	defer endTransfer()

	spooled, err := downloadProviderFile(ctx, file, cfg)
	if err != nil {
		return 0, "", err
	}
	defer spooled.Close()
	// Empty key requests a locked lookup only. Only a miss can start a PUT.
	tx, err := worker.server.db.Begin(ctx)
	if err != nil {
		return 0, "", err
	}
	if err = registerProjectMirrorTx(ctx, tx, job, ossCfg, file, "", spooled.Size, spooled.SHA256); err == nil {
		return 0, spooled.SHA256, nil
	} else if !errors.Is(err, errNoReusableMirror) {
		return 0, "", err
	}
	ioCtx, stop := context.WithTimeout(ctx, time.Duration(cfg.RequestTimeoutSeconds)*time.Second)
	defer stop()
	if err = putSpooledProjectMirror(ioCtx, worker.server.db, client, ossCfg, objectKey, spooled); err != nil {
		return 0, "", err
	}
	return spooled.Size, spooled.SHA256, nil
}

const projectMirrorUploadExpiryReason = "abandoned_project_mirror_upload"

func putSpooledProjectMirror(ctx context.Context, conn databaseQuery, client *aliyunoss.Client, cfg ossConfigPayload, key string, file *spooledProviderFile) error {
	// A committed expiry survives a timeout or lost acknowledgement.
	id, err := scheduleOSSUploadExpiry(ctx, conn, cfg, key, projectMirrorUploadExpiryReason, nil, file.Size)
	if err != nil {
		return err
	}
	token := newExportID()
	if err = conn.QueryRow(ctx, `update oss_object_deletion_outbox set put_token=$2,put_until=clock_timestamp()+interval '30 minutes' where id=$1 and status='pending' and attempts=0 and replay_count=0 returning id`, id, token).Scan(&id); err != nil {
		return err
	}
	_, err = client.PutObject(ctx, &aliyunoss.PutObjectRequest{Bucket: &cfg.Bucket, Key: &key, ForbidOverwrite: aliyunoss.Ptr("true"), CacheControl: aliyunoss.Ptr("private, no-store"), ContentType: aliyunoss.Ptr("application/octet-stream"), ContentLength: &file.Size, Body: file.File, Metadata: map[string]string{"sha256": file.SHA256}})
	if err != nil {
		return err
	}
	if err = verifyOSSUploadedSourceBytes(ctx, client, cfg, key, file.Size, file.SHA256); err != nil {
		return err
	}
	return conn.QueryRow(ctx, `update oss_object_deletion_outbox set put_token=null,put_until=null where id=$1 and put_token=$2 and put_until>clock_timestamp() and status='pending' and attempts=0 returning id`, id, token).Scan(&id)
}

func downloadProviderFile(ctx context.Context, file providerProjectFile, cfg modImportConfig) (*spooledProviderFile, error) {
	return downloadProviderFileWithClientFactory(ctx, file, cfg, newProviderDownloadHTTPClient)
}

// Production always enters through the fixed safe factory above. The explicit
// private dependency permits bounded TLS download regressions without changing
// DNS, redirect policy, trusted origins, or a runtime/global setting.
func downloadProviderFileWithClientFactory(ctx context.Context, file providerProjectFile, cfg modImportConfig, newClient func(time.Duration, string, ...string) (*http.Client, error)) (*spooledProviderFile, error) {
	client, err := newClient(time.Duration(cfg.RequestTimeoutSeconds)*time.Second, file.DirectURL, providerDownloadTrustedBase(file.Source, cfg))
	if err != nil {
		return nil, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, file.DirectURL, nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("User-Agent", cfg.UserAgent)
	response, err := requestProvider(client, request, true)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, fmt.Errorf("HTTP %d while downloading provider file", response.StatusCode)
	}
	if response.ContentLength > projectAutomationMaxFileBytes {
		return nil, errors.New("provider file exceeds the safe mirror limit")
	}
	if response.ContentLength >= 0 && file.SizeBytes > 0 && response.ContentLength != file.SizeBytes {
		return nil, errors.New("provider file size mismatch")
	}
	return spoolProviderFile(response.Body, file, projectAutomationMaxFileBytes)
}

func spoolProviderFile(source io.Reader, file providerProjectFile, maximumBytes int64) (*spooledProviderFile, error) {
	if maximumBytes < 1 || maximumBytes > projectAutomationMaxFileBytes {
		return nil, errors.New("invalid provider file limit")
	}
	root, release, err := reserveTemp(maximumBytes + 1)
	if err != nil {
		return nil, err
	}
	handedOff := false
	defer func() {
		if !handedOff {
			release()
		}
	}()
	temporary, err := os.CreateTemp(root, "mcmods-project-mirror-*")
	if err != nil {
		return nil, err
	}
	result := &spooledProviderFile{File: temporary, Path: temporary.Name(), release: release}
	defer func() {
		if !handedOff {
			result.Close()
		}
	}()
	fail := func(cause error) (*spooledProviderFile, error) {
		result.Close()
		return nil, cause
	}
	sha1Hash := sha1.New()
	sha256Hash := sha256.New()
	sha512Hash := sha512.New()
	writer := io.MultiWriter(temporary, sha1Hash, sha256Hash, sha512Hash)
	written, err := io.CopyBuffer(writer, io.LimitReader(source, maximumBytes+1), make([]byte, projectAutomationMirrorBufferBytes))
	if err != nil {
		return fail(err)
	}
	if written > maximumBytes {
		return fail(errors.New("provider file exceeds the safe mirror limit"))
	}
	if file.SizeBytes > 0 && written != file.SizeBytes {
		return fail(errors.New("provider file size mismatch"))
	}
	if file.SHA1 != "" {
		if !strings.EqualFold(hex.EncodeToString(sha1Hash.Sum(nil)), file.SHA1) {
			return fail(errors.New("provider SHA-1 mismatch"))
		}
	}
	if file.SHA512 != "" {
		if !strings.EqualFold(hex.EncodeToString(sha512Hash.Sum(nil)), file.SHA512) {
			return fail(errors.New("provider SHA-512 mismatch"))
		}
	}
	if _, err = temporary.Seek(0, io.SeekStart); err != nil {
		return fail(err)
	}
	result.Size = written
	result.SHA256 = hex.EncodeToString(sha256Hash.Sum(nil))
	handedOff = true
	return result, nil
}

type projectAutomationMirrorSlot struct {
	db    *pgxpool.Pool
	id    int
	token string
}

func acquireProjectAutomationMirrorSlot(ctx context.Context, db *pgxpool.Pool) (*projectAutomationMirrorSlot, error) {
	if db == nil {
		return nil, errOSSConfigurationUnavailable
	}
	slot := &projectAutomationMirrorSlot{db: db, token: newExportID()}
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		err := db.QueryRow(ctx, `update oss_mirror_slots set token=$1,deadline=clock_timestamp()+interval '30 minutes'
 where id=(select id from oss_mirror_slots where id<=$2 and (deadline is null or deadline<=statement_timestamp()) order by id limit 1 for update skip locked) returning id`, slot.token, projectAutomationMirrorGlobalConcurrency).Scan(&slot.id)
		if err == nil {
			return slot, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ticker.C:
		}
	}
}
func (slot *projectAutomationMirrorSlot) Release() {
	if slot == nil || slot.db == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, err := slot.db.Exec(ctx, `update oss_mirror_slots set token=null,deadline=null where id=$1 and token=$2`, slot.id, slot.token); err != nil {
		log.Print("mirror slot deferred to lease expiry")
	}
}
func (worker *ProjectAutomationWorker) promoteCleanMirrors(ctx context.Context) error {
	rows, err := worker.server.db.Query(ctx, `select mirror.id,mirror.project_route_id,route.entity_type,route.internal_id,route.public_id,mirror.source_type,
		coalesce(mirror.oss_file_id,0),mirror.file_sha256,mirror.byte_size,mirror.metadata,mirror.status,
		coalesce(file.status,''),coalesce(file.scan_status,'')
		from mirrored_project_files mirror join public_routes route on route.id=mirror.project_route_id
		left join oss_files file on file.id=mirror.oss_file_id
		where mirror.promote_after<=now() and not(mirror.metadata ? 'withdrawn') and ((mirror.status in ('scanning','ready') and (file.id is null or file.status='deleted' or file.scan_status='rejected'))
		or (mirror.status='ready' and file.scan_status='pending')
		or (mirror.status in ('scanning','failed') and file.status='active' and file.scan_status in ('clean','trusted_generated'))
		) order by mirror.promote_after,mirror.id limit 50`)
	if err != nil {
		return fmt.Errorf("read project mirror scan transitions: %w", err)
	}
	items := make([]projectMirrorCandidate, 0)
	for rows.Next() {
		var item projectMirrorCandidate
		if err = rows.Scan(&item.id, &item.routeID, &item.projectType, &item.internalID, &item.projectID, &item.source, &item.ossID, &item.sha, &item.size,
			&item.metadata, &item.mirrorStatus, &item.fileStatus, &item.scanStatus); err != nil {
			rows.Close()
			return fmt.Errorf("scan project mirror transition: %w", err)
		}
		items = append(items, item)
	}
	if err = finishRows(rows); err != nil {
		return fmt.Errorf("iterate project mirror transitions: %w", err)
	}
	if len(items) == 0 {
		return nil
	}
	catalog, err := loadMinecraftVersionConfig(ctx, worker.server.db)
	if err != nil {
		return fmt.Errorf("load Minecraft versions for promotion: %w", err)
	}
	var failures []error
	for _, item := range items {
		var file providerProjectFile
		var versions []string
		if json.Unmarshal(item.metadata, &file) == nil {
			if v, _, e := classifyMinecraftVersionCodes(catalog, file.GameVersions, 100); e == nil {
				versions = v
			}
		}
		if err = worker.promoteScannedMirror(ctx, item, file, versions); err != nil {
			failures = append(failures, fmt.Errorf("promote project mirror %d: %w", item.id, err))
			if _, e := worker.server.db.Exec(ctx, `update mirrored_project_files set promote_attempts=promote_attempts+1,
            promote_after=clock_timestamp()+interval '30 seconds'*(1<<least(promote_attempts,10)),promote_error=$2,
            status=case when promote_attempts>=9 then 'review' else status end
            where id=$1 and status=$3 and metadata=$4::jsonb and promote_after<=now()`, item.id, truncateOSSDeletionError(err), item.mirrorStatus, item.metadata); e != nil {
				failures = append(failures, e)
			}
		}
	}
	return errors.Join(failures...)
}

type projectMirrorCandidate struct {
	id, routeID, internalID, ossID, size int64
	projectType, projectID, source, sha  string
	metadata                             []byte
	mirrorStatus, fileStatus, scanStatus string
}

// The source/configuration locks precede the file and mirror locks, as on
// normal runs. A completed publication stays bound to its own scanned bytes.
func (worker *ProjectAutomationWorker) promoteScannedMirror(ctx context.Context, item projectMirrorCandidate, file providerProjectFile, versions []string) error {
	tx, err := worker.server.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	job := projectAutomationJob{RouteID: item.routeID, ProjectType: item.projectType, InternalID: item.internalID,
		ProjectPublicID: item.projectID, SourceType: item.source, ExternalID: file.ProviderProjectID}
	err = tx.QueryRow(ctx, `select setting.license_override,setting.license_override_reason,setting.license_override_source
		from project_auto_update_settings setting join project_external_sources source
		on source.project_route_id=setting.project_route_id and source.source_type=setting.source_type
		where setting.project_route_id=$1 and setting.update_kind='site_downloads' and setting.source_type=$2
		and source.external_project_id=$3 for share of setting,source`, job.RouteID, job.SourceType, job.ExternalID).
		Scan(&job.LicenseOverride, &job.OverrideReason, &job.OverrideSource)
	sourceMatches := err == nil && job.ExternalID != ""
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}

	var liveStatus, liveScan string
	err = tx.QueryRow(ctx, `select status,scan_status from oss_files where id=$1 for share`, item.ossID).Scan(&liveStatus, &liveScan)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	var lockedStatus string
	var same bool
	if err = tx.QueryRow(ctx, `select status,coalesce(oss_file_id,0)=$2 and metadata=$3::jsonb and not(metadata ? 'withdrawn')
        from mirrored_project_files where id=$1 for update`, item.id, item.ossID, item.metadata).Scan(&lockedStatus, &same); err != nil {
		return err
	}
	if !same || lockedStatus != item.mirrorStatus || lockedStatus != "ready" && lockedStatus != "scanning" && lockedStatus != "failed" {
		return nil
	}
	if _, err = tx.Exec(ctx, `update mirrored_project_files set promote_attempts=0,promote_error='',promote_after='-infinity' where id=$1 and promote_attempts>0`, item.id); err != nil {
		return err
	}
	if liveStatus != "active" || liveScan != "clean" && liveScan != "trusted_generated" {
		status := "failed"
		if liveStatus == "active" && liveScan == "pending" {
			status = "scanning"
		}
		if _, err = tx.Exec(ctx, `update mirrored_project_files set status=$2 where id=$1`, item.id, status); err != nil {
			return err
		}
		return tx.Commit(ctx)
	}
	if lockedStatus == "ready" {
		return tx.Commit(ctx)
	}
	if len(versions) == 0 {
		if _, err = tx.Exec(ctx, `update mirrored_project_files set status='review' where id=$1`, item.id); err != nil {
			return err
		}
		return tx.Commit(ctx)
	}
	var published, withdrawn bool
	if err = tx.QueryRow(ctx, `select exists(select from project_files where mirror_id=$1 and status<>'deleted'),
        exists(select from project_files where mirror_id=$1 and status='deleted')`, item.id).Scan(&published, &withdrawn); err != nil {
		return err
	}
	if withdrawn {
		return nil
	}
	if !published {
		reason, policyErr := firstMirrorPublicationHold(ctx, tx, job, sourceMatches)
		if policyErr != nil {
			return policyErr
		}
		if reason != "" {
			if _, err = tx.Exec(ctx, `update mirrored_project_files set status='review',
				metadata=jsonb_set(metadata,'{publicationHold}',to_jsonb($2::text)) where id=$1`, item.id, reason); err != nil {
				return err
			}
			return tx.Commit(ctx)
		}
		var filePublicID string
		const generation = 1
		err = tx.QueryRow(ctx, `insert into project_files(project_type,project_internal_id,oss_file_id,display_name,version_name,release_channel,
			game_versions,loaders,file_name,content_type,size_bytes,sha256,status,publication_generation,mirror_id)
			values($1,$2,$3,$4,$5,$6,$7,$8,$9,'application/octet-stream',$10,$11,'active',$12,$13)
			on conflict(mirror_id) do nothing returning public_id`, item.projectType, item.internalID, item.ossID,
			firstNonEmpty(file.DisplayName, file.FileName), firstNonEmpty(file.VersionName, file.DisplayName), normalizeReleaseChannel(file.ReleaseChannel),
			versions, projectLoaders(job.ProjectType, file.Loaders), file.FileName, item.size, item.sha, generation, item.id).Scan(&filePublicID)
		if err == nil {
			if err = enqueueProjectFileUpdateEventByRouteTx(ctx, tx, item.routeID, 0, "download_added", filePublicID, generation); err != nil {
				return err
			}
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
	}
	if _, err = tx.Exec(ctx, `update mirrored_project_files set status='ready' where id=$1`, item.id); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func firstMirrorPublicationHold(ctx context.Context, tx pgx.Tx, job projectAutomationJob, sourceMatches bool) (string, error) {
	if !sourceMatches {
		return "source_changed", nil
	}
	approved, err := projectFileTargetIsApprovedTx(ctx, tx, job.ProjectType, job.InternalID)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && !approved {
		return "project_unavailable", nil
	}
	if err != nil {
		return "", err
	}
	if _, err = authorizeAutomationProject(ctx, tx, 0, job.ProjectPublicID, false, true); err != nil {
		if errors.Is(err, errAutomationPermissionDenied) || errors.Is(err, pgx.ErrNoRows) {
			return "actor_unavailable", nil
		}
		return "", err
	}
	if _, err = requireProjectRedistribution(ctx, tx, job); errors.Is(err, errRedistributionNotAllowed) {
		return "redistribution_unavailable", nil
	}
	return "", err
}
