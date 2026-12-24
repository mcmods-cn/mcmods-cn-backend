package httpapi

import (
	"context"
	"errors"
	"fmt"
	"github.com/jackc/pgx/v5"
	"strings"
)

func loadRestorationPolicy(ctx context.Context, tx pgx.Tx, p projectFileContext, id string) (projectAutomationJob, bool, error) {
	job := projectAutomationJob{ProjectType: p.ProjectType, InternalID: p.ProjectInternalID, ProjectPublicID: p.ProjectID}
	err := tx.QueryRow(ctx, `select m.project_route_id,m.source_type,b.external_project_id,s.license_override,s.license_override_reason,s.license_override_source
 from project_files f join mirrored_project_files m on f.mirror_id=m.id
 join project_auto_update_settings s on s.project_route_id=m.project_route_id and s.source_type=m.source_type and s.update_kind='site_downloads'
 join project_external_sources b on b.project_route_id=m.project_route_id and b.source_type=m.source_type and b.external_project_id=m.metadata->>'providerProjectId'
 where f.public_id=$1 and f.project_type=$2 and f.project_internal_id=$3 and m.metadata ? 'withdrawn' for share of s,b`, id, p.ProjectType, p.ProjectInternalID).
		Scan(&job.RouteID, &job.SourceType, &job.ExternalID, &job.LicenseOverride, &job.OverrideReason, &job.OverrideSource)
	if errors.Is(err, pgx.ErrNoRows) {
		return job, false, nil
	}
	return job, err == nil, err
}

// Each event represents one issued signature. No inference about bytes served
// by the storage provider is made. Both counters and the receipt commit together.
func (s *Server) aggregateProjectSignatures(ctx context.Context) error {
	for range 16 {
		tag, err := s.db.Exec(ctx, `with batch as materialized(
    select id from project_file_signatures where aggregated_at is null order by id limit 1000 for update skip locked
  ), signed as (
    update project_file_signatures e set aggregated_at=now() from batch where e.id=batch.id returning e.file_id,e.signed_at
  ), totals as materialized(select file_id,count(*) n,max(signed_at) latest from signed group by file_id),
  locked as materialized(select f.id from project_files f join totals t on f.id=t.file_id order by f.id for no key update of f),
  counted as (
    update project_files f set download_count=download_count+t.n from totals t join locked l on t.file_id=l.id
    where f.id=t.file_id returning f.oss_file_id,t.n,t.latest
  ) insert into oss_download_stats(object_key,downloads,last_download_at)
    select f.object_key,sum(c.n),max(c.latest) from counted c join oss_files f on f.id=c.oss_file_id
    group by f.object_key order by f.object_key
    on conflict(object_key) do update set downloads=oss_download_stats.downloads+excluded.downloads,
    last_download_at=greatest(oss_download_stats.last_download_at,excluded.last_download_at)`)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			break
		}
	}
	_, err := s.db.Exec(ctx, `delete from project_file_signatures where id in
 (select id from project_file_signatures where aggregated_at<now()-interval '30 days' order by aggregated_at limit 16000 for update skip locked)`)
	return err
}

// Hold the storage row before examining the last reference. An attachment
// attempting to take the FK lock has to revalidate the storage status.
func (s *Server) releaseExpiredProjectFiles(ctx context.Context) error {
	var failures []error
	for range 20 {
		tx, err := s.db.Begin(ctx)
		if err != nil {
			return err
		}
		var fileID, ossID int64
		err = tx.QueryRow(ctx, `select p.id,f.id from project_files p join oss_files f on f.id=p.oss_file_id
     where p.status='deleted' and p.released_at is null and p.retain_until<=now() and p.check_after<=now()
     order by p.check_after,p.id limit 1 for update of f,p skip locked`).Scan(&fileID, &ossID)
		if errors.Is(err, pgx.ErrNoRows) {
			tx.Rollback(ctx)
			break
		}
		if err == nil {
			err = s.releaseProjectFileTx(ctx, tx, fileID, ossID)
		}
		if err == nil {
			err = tx.Commit(ctx)
		} else {
			tx.Rollback(ctx)
		}
		if err != nil {
			failures = append(failures, fmt.Errorf("file %d: %w", fileID, err))
			if fileID == 0 {
				break
			}
			if _, e := s.db.Exec(ctx, `update project_files set check_after=now()+interval '1 hour' where id=$1 and status='deleted' and released_at is null`, fileID); e != nil {
				return errors.Join(err, e)
			}
		}
	}
	return errors.Join(failures...)
}

func (s *Server) releaseProjectFileTx(ctx context.Context, tx pgx.Tx, fileID, ossID int64) error {
	var busy bool
	if err := tx.QueryRow(ctx, `with keys as (
  select object_key k from oss_files where id=$1
  union select unnest(array[upload_object_key,stored_object_key,sealed_source_key]) from oss_upload_byte_bindings where file_id=$1)
  select exists(select from oss_upload_capabilities where object_key in(select k from keys) and max_expires_at>now())
  or exists(select from oss_multipart_sessions where object_key in(select k from keys) and status not in ('aborted','completed'))
  or exists(select from oss_upload_intents where object_key in(select k from keys) and state in ('issued','quarantined'))
  or exists(select from oss_user_upload_quota_reservations where object_key in(select k from keys) and expires_at>now())
  or exists(select from oss_upload_byte_bindings where (file_id=$1 and (repair_until>now() or reconcile_hold<>'')) or
     (upload_object_key in(select k from keys) and status='preparing'))
  or exists(select from project_file_signatures where file_id=$2 and (aggregated_at is null or signed_at>now()-interval '1 hour'))`, ossID, fileID).Scan(&busy); err != nil {
		return err
	}
	postpone := func() error {
		_, err := tx.Exec(ctx, `update project_files set check_after=now()+interval '1 hour' where id=$1`, fileID)
		return err
	}
	if busy {
		return postpone()
	}
	// Metadata, logs and previous deletion receipts are not live byte owners.
	rows, err := tx.Query(ctx, ossFileReferenceColumnsSQL)
	if err != nil {
		return err
	}
	var checks []string
	for rows.Next() {
		var table, col string
		if err = rows.Scan(&table, &col); err != nil {
			rows.Close()
			return err
		}
		if ossMaintenanceNonBindingTables[table] || table == "project_files" || table == "mirrored_project_files" || table == "oss_object_deletion_outbox" {
			continue
		}
		checks = append(checks, "exists(select from "+pgx.Identifier{"public", table}.Sanitize()+" where "+pgx.Identifier{col}.Sanitize()+"=$1)")
	}
	if err = finishRows(rows); err != nil {
		return err
	}
	if len(checks) > 0 {
		if err = tx.QueryRow(ctx, "select "+strings.Join(checks, " or "), ossID).Scan(&busy); err != nil {
			return err
		}
		if busy {
			return postpone()
		}
	}
	if _, err = tx.Exec(ctx, `update mirrored_project_files set oss_file_id=null where id=(select mirror_id from project_files where id=$1) and metadata ? 'withdrawn'`, fileID); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `update project_files set released_at=now(),check_after=null where id=$1`, fileID); err != nil {
		return err
	}
	if err = tx.QueryRow(ctx, `select exists(select from project_files where oss_file_id=$1 and released_at is null)
    or exists(select from mirrored_project_files where oss_file_id=$1)`, ossID).Scan(&busy); err != nil {
		return err
	}
	if busy {
		return nil
	}
	return s.tombstoneOSSFileTx(ctx, tx, ossID, "expired-project-download")
}
