package httpapi

import (
	"errors"
	"github.com/jackc/pgx/v5"
	"net/http"
)

// modExportRevisionDetail is an import review record, not a project metadata
// revision. Every child API repeats the same current authorization check.
func (s *Server) modExportRevisionDetail(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("revisionId")
	if !s.canReadModExportRevision(w, r, id) {
		return
	}
	tx, err := s.db.BeginTx(r.Context(), pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		reviewReadError(w, err, "import comparison")
		return
	}
	defer tx.Rollback(r.Context())
	var current, baseline string
	var currentNo int64
	var published bool
	var revisionNo, submittedBy int64
	var status, siteID, projectID, sourceKind, namespace, mc, loader, versionID, versionLabel, digest, archiveName, previous string
	var active, overwrite, captured bool
	var versionInternal int64
	err = tx.QueryRow(r.Context(), `select revision.revision_no,revision.status,revision.is_active,
 mod.slug,mod.project_code,revision.source_kind,revision.source_namespace,revision.minecraft_version,revision.loader,
 version.public_id,version.label,package.sha256,package.archive_name,coalesce(revision.submitted_by,job.created_by,0),
 job.overwrite_existing,revision.baseline_captured,revision.target_version_id,coalesce(revision.previous_revision_id,''),coalesce(a.id,''),coalesce(a.revision_no,0),revision.activated_at is not null
 from catalog_import_revisions revision join mods mod on mod.id=revision.mod_id
 left join catalog_import_revisions a on a.mod_id=revision.mod_id and a.target_version_id=revision.target_version_id
 and a.source_namespace=revision.source_namespace and a.source_kind=revision.source_kind and a.is_active
 join mod_content_versions version on version.id=revision.target_version_id
 join catalog_import_packages package on package.id=revision.package_id
 join catalog_import_jobs job on job.id=revision.job_id where revision.id=$1`, id).Scan(
		&revisionNo, &status, &active, &siteID, &projectID, &sourceKind, &namespace, &mc, &loader, &versionID, &versionLabel, &digest, &archiveName, &submittedBy, &overwrite, &captured, &versionInternal, &baseline, &current, &currentNo, &published)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "export revision not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to read export review detail")
		return
	}
	previous = baseline
	if !captured && !published {
		previous = current
	}
	stale := !active && !published && (captured && baseline != current || currentNo >= revisionNo)
	eligible := canReviewProjectSubmission(currentClaims(r), projectID, submittedBy) && (status == "ready" || status == "partial") && !active
	var added, changed, removed, resourceCount int64
	err = tx.QueryRow(r.Context(), `with observations as (
 select snapshot.revision_id,snapshot.resource_id,snapshot.data,snapshot.names,snapshot.translation_key,
 snapshot.icon_path,snapshot.preview_path,icon.sha256 icon_hash,preview.sha256 preview_hash
 from resource_import_snapshots snapshot
 left join catalog_import_media icon on icon.revision_id=snapshot.revision_id and icon.asset_path=snapshot.icon_path
 left join catalog_import_media preview on preview.revision_id=snapshot.revision_id and preview.asset_path=snapshot.preview_path
 where snapshot.revision_id in ($1,$2)
 ),incoming as (select * from observations where revision_id=$1), prior as (select * from observations where revision_id=$2)
 select (select count(*) from incoming),
 count(*) filter(where prior.resource_id is null),
 count(*) filter(where incoming.resource_id is not null and prior.resource_id is not null
 and (incoming.data is distinct from prior.data or incoming.names is distinct from prior.names or incoming.translation_key is distinct from prior.translation_key or incoming.icon_path is distinct from prior.icon_path or incoming.preview_path is distinct from prior.preview_path or incoming.icon_hash is distinct from prior.icon_hash or incoming.preview_hash is distinct from prior.preview_hash)),
 count(*) filter(where incoming.resource_id is null)
 from incoming full join prior using(resource_id)`, id, previous).Scan(&resourceCount, &added, &changed, &removed)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to compare export review resources")
		return
	}
	w.Header().Set("Cache-Control", "private, no-store")
	response := map[string]any{
		"id": id, "revisionNo": revisionNo, "status": status, "isActive": active, "modSiteId": siteID, "modPublicId": projectID,
		"sourceKind": sourceKind, "namespace": namespace, "minecraftVersion": mc, "loader": loader,
		"targetVersionPublicId": versionID, "targetVersionLabel": versionLabel, "overwriteExistingImportData": overwrite, "baselineCaptured": captured,
		"previousRevisionId": previous, "counts": map[string]int64{"resources": resourceCount},
		"resourceChanges": map[string]int64{"added": added, "changed": changed, "removed": removed},
		"canReview":       eligible && !stale, "canApprove": eligible && !stale, "canReject": eligible, "stale": stale,
		"capturedRevisionId": baseline, "currentRevisionId": current,
	}
	claims := currentClaims(r)
	reviewer := canReviewProjectSubmission(claims, projectID, submittedBy)
	if reviewer || claims.Subject > 0 && claims.Subject == submittedBy {
		response["package"] = map[string]string{"sha256": digest, "archiveName": archiveName}
		var count int64
		var sample []string
		if !active && !stale && overwrite && status == "ready" {
			err = tx.QueryRow(r.Context(), `with candidates as (
 select e.public_id from mod_resource_version_details detail
 join catalog_entities e on e.id=detail.resource_id
 join resource_import_snapshots old on old.revision_id=detail.import_revision_id and old.resource_id=detail.resource_id
 join catalog_import_revisions scope on scope.id=$1 and old.registry=any(scope.complete_registries)
 where detail.version_id=$2 and detail.projection_source='import' and detail.status='active'
 and scope.source_kind=detail.import_source_kind and scope.source_namespace=detail.import_source_namespace
 and not exists(select 1 from resource_import_snapshots incoming where incoming.revision_id=$1 and incoming.resource_id=detail.resource_id))
 select count(*),array(select public_id from candidates order by public_id limit 100) from candidates`, id, versionInternal).Scan(&count, &sample)
			if err != nil {
				writeError(w, 500, "failed to preview import archives")
				return
			}
		}
		if sample == nil {
			sample = []string{}
		}
		response["archiveCandidateCount"], response["archiveCandidatePublicIds"] = count, sample
	}
	if err = tx.Commit(r.Context()); err != nil {
		reviewReadError(w, err, "import comparison")
		return
	}
	writeJSON(w, 200, response)
}
