package httpapi

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

var errCatalogImportArtifactState = errors.New("catalog import artifact state changed")

type modExportUploadAsset struct {
	ObjectKey     string
	Original      string
	Digest        string
	ContentType   string
	ByteLength    int64
	Data          []byte
	Width, Height int
	Reused        bool
}

// registerCatalogImportArtifacts records both the pending OSS file and its
// exact job attempt before any provider request is started. A process crash
// can therefore never leave an uploaded import object without a durable
// deletion target.
func (s *Server) registerCatalogImportArtifacts(
	ctx context.Context,
	jobID string,
	runToken string,
	cfg ossConfigPayload,
	uploaderID int64,
	source string,
	assets []modExportUploadAsset,
) (map[string]int64, error) {
	result := make(map[string]int64, len(assets))
	if len(assets) == 0 {
		return result, nil
	}
	byObjectKey := make(map[string]modExportUploadAsset, len(assets))
	for _, asset := range assets {
		if len(asset.Data) > 0 && (int64(len(asset.Data)) != asset.ByteLength || sha256Hex(asset.Data) != asset.Digest) {
			return nil, errCatalogImportArtifactState
		}
		if asset.Width > 0 || asset.Height > 0 {
			if asset.ContentType != "image/png" || asset.Width < 1 || asset.Height < 1 || asset.ByteLength != int64(len(asset.Data)) {
				return nil, errors.New("catalog media digest or dimensions invalid")
			}
		}
		asset.ObjectKey = strings.TrimSpace(asset.ObjectKey)
		if !validOSSKey(asset.ObjectKey) || asset.Digest == "" || asset.ByteLength < 0 || asset.ContentType == "" {
			return nil, errors.New("catalog import artifact metadata is incomplete")
		}
		if existing, ok := byObjectKey[asset.ObjectKey]; ok {
			if existing.Digest != asset.Digest || existing.ByteLength != asset.ByteLength || existing.ContentType != asset.ContentType {
				return nil, fmt.Errorf("conflicting catalog import artifact %s", asset.ObjectKey)
			}
			continue
		}
		byObjectKey[asset.ObjectKey] = asset
	}
	objectKeys := make([]string, 0, len(byObjectKey))
	for objectKey := range byObjectKey {
		objectKeys = append(objectKeys, objectKey)
	}
	sort.Strings(objectKeys)

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	if cfg.revision != [32]byte{} {
		if err = s.lockOSSSettingsRevision(ctx, tx, cfg); err != nil {
			return nil, err
		}
	}
	// COPY and validate before taking the lease row. All writes below are
	// ordered sets and the reconciliation query fences retries and collisions.
	if _, err = tx.Exec(ctx, `create temp table import_objects(k text primary key,category text,original text,mime text,n bigint,digest text,w int,h int,reused bigint) on commit drop`); err != nil {
		return nil, err
	}
	if err = copyImportRows(ctx, tx, "import_objects", []string{"k", "category", "original", "mime", "n", "digest", "w", "h"}, len(objectKeys), func(i int) ([]any, error) {
		k := objectKeys[i]
		a := byObjectKey[k]
		return []any{k, ossCategoryFromObjectKey(ossBusinessKey(cfg, k), cfg.Prefix), a.Original, a.ContentType, a.ByteLength, a.Digest, a.Width, a.Height}, nil
	}); err != nil {
		return nil, err
	}
	if err = lockCatalogImportAttemptTx(ctx, tx, jobID, runToken); err != nil {
		return nil, err
	}
	if uploaderID > 0 {
		if _, err = tx.Exec(ctx, `with matches as materialized(
 select o.k,match.id from import_objects o cross join lateral(
 select f.id from oss_files f
 join catalog_import_media m on m.oss_file_id=f.id join catalog_import_revisions r on r.id=m.revision_id
 join catalog_import_jobs j on j.mod_id=r.mod_id
 left join catalog_media_keys mk on mk.file_id=f.id
 where j.id=$1 and j.run_token=$2 and j.created_by=$3 and f.uploader_id=$3 and r.status in ('ready','partial','superseded')
 and f.bucket=$4 and f.api_endpoint=$5 and f.region=$8 and f.use_cname=$9 and f.stored_sha256=o.digest and (o.mime<>'image/png' or f.raster_digest=o.digest) and f.source=$6 and f.status='active' and f.scan_status='clean'
 and f.sha256=o.digest and f.size_bytes=o.n and f.content_type=o.mime
 and m.content_type=o.mime and m.sha256=o.digest and m.byte_length=o.n
 and ((o.w>0 and m.media_kind='png' and m.width=o.w and m.height=o.h and mk.encoder=$7 and mk.width=o.w and mk.height=o.h and mk.digest=o.digest)
 or (o.mime='application/gzip' and m.media_kind='translation_bundle' and lower(m.asset_path)='_locales/' || o.original))
 order by f.id limit 1 for share of f
 ) match
 ), held as (insert into catalog_media_holds(job_id,run_token,file_id) select distinct $1,$2,id from matches order by id on conflict do nothing)
 update import_objects o set reused=m.id from matches m where m.k=o.k`, jobID, runToken, uploaderID, cfg.Bucket, cfg.Endpoint, source, catalogPNGEncoder, cfg.Region, cfg.UseCName); err != nil {
			return nil, err
		}
	}
	if _, err = tx.Exec(ctx, `with files as (
 insert into oss_files(bucket,endpoint,region,object_key,category,source,original_name,source_original_name,content_type,size_bytes,source_size_bytes,sha256,uploader_id,status,scan_status,api_endpoint,use_cname)
 select $1,$2,$3,k,category,$4,original,original,mime,n,n,digest,$5,'pending','clean',$2,$6 from import_objects where reused is null order by k
 on conflict(object_key) do nothing returning id,object_key
 ), artifacts as(
 insert into catalog_import_job_artifacts(job_id,run_token,object_key,oss_file_id)
 select $7,$8,object_key,id from files order by object_key)
 insert into catalog_media_keys(file_id,encoder,width,height,digest)
 select f.id,$9,o.w,o.h,o.digest from files f join import_objects o on o.k=f.object_key where o.w>0`,
		cfg.Bucket, cfg.Endpoint, cfg.Region, source, nullableUserID(uploaderID), cfg.UseCName || isCustomOSSEndpoint(cfg.Endpoint), jobID, runToken, catalogPNGEncoder); err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, `select o.k,coalesce(o.reused,f.id),o.reused is not null from import_objects o
 left join catalog_import_job_artifacts a on a.job_id=$1 and a.run_token=$2 and a.object_key=o.k and a.status='planned'
 left join oss_files f on f.id=a.oss_file_id and f.object_key=o.k and f.status='pending' and f.sha256=o.digest and f.size_bytes=o.n
 and f.content_type=o.mime and f.bucket=$3 and f.endpoint=$4 and f.uploader_id is not distinct from $5 and f.source=$6
 where o.reused is not null or f.id is not null`, jobID, runToken, cfg.Bucket, cfg.Endpoint, nullableUserID(uploaderID), source)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var key string
		var id int64
		var reused bool
		if err = rows.Scan(&key, &id, &reused); err != nil {
			rows.Close()
			return nil, err
		}
		result[key] = id
		item := byObjectKey[key]
		item.Reused = reused
		byObjectKey[key] = item
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	if len(result) != len(objectKeys) {
		return nil, fmt.Errorf("%w: object key is already owned", errCatalogImportArtifactState)
	}
	if err = tx.Commit(ctx); err != nil {
		return nil, err
	}
	for i := range assets {
		assets[i].Reused = byObjectKey[assets[i].ObjectKey].Reused
	}
	return result, nil
}

func bindCatalogImportArtifactFileIDs(pngMedia []modExportPNGMedia, localeBundles []modExportLocaleBundleMedia, fileIDs map[string]int64) error {
	for index := range pngMedia {
		pngMedia[index].FileID = fileIDs[pngMedia[index].ObjectKey]
		if pngMedia[index].FileID <= 0 {
			return fmt.Errorf("PNG artifact is not registered: %s", pngMedia[index].ObjectKey)
		}
	}
	for index := range localeBundles {
		localeBundles[index].FileID = fileIDs[localeBundles[index].ObjectKey]
		if localeBundles[index].FileID <= 0 {
			return fmt.Errorf("locale artifact is not registered: %s", localeBundles[index].ObjectKey)
		}
	}
	return nil
}

func activateCatalogImportArtifactsTx(ctx context.Context, tx pgx.Tx, jobID, runToken string) error {
	if err := lockCatalogImportAttemptTx(ctx, tx, jobID, runToken); err != nil {
		return err
	}
	var planned int64
	if err := tx.QueryRow(ctx, `select count(*) from catalog_import_job_artifacts
		where job_id=$1 and run_token=$2 and status='planned'`, jobID, runToken).Scan(&planned); err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, `update oss_files set status='active',stored_sha256=sha256,raster_digest=case when content_type='image/png' then sha256 else '' end,updated_at=now()
		where status='pending' and id in (
			select oss_file_id from catalog_import_job_artifacts
			where job_id=$1 and run_token=$2 and status='planned' and uploaded_at is not null and cleanup_reason is null
		)`, jobID, runToken)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != planned {
		return errCatalogImportArtifactState
	}
	tag, err = tx.Exec(ctx, `update catalog_import_job_artifacts set status='active',updated_at=now()
		where job_id=$1 and run_token=$2 and status='planned'`, jobID, runToken)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != planned {
		return errCatalogImportArtifactState
	}
	return nil
}

func (s *Server) compensateCatalogImportArtifactsTx(ctx context.Context, tx pgx.Tx, jobID, runToken, reason string) error {
	// Never retire an object during PUT. Mark outstanding claims for the
	// recovery worker, including when a new generation takes over the job.
	var lockedJobID string
	if err := tx.QueryRow(ctx, `select id from catalog_import_jobs where id=$1 for update`, jobID).Scan(&lockedJobID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `update catalog_import_job_artifacts set cleanup_reason=$3 where job_id=$1 and ($2='' or run_token=$2) and status='planned' and cleanup_reason is null`, jobID, runToken, reason); err != nil {
		return err
	}
	rows, err := tx.Query(ctx, `select oss_file_id,cleanup_reason,false from catalog_import_job_artifacts where job_id=$1 and ($2='' or run_token=$2) and status='planned' and (upload_until is null or upload_until<=clock_timestamp()) order by oss_file_id limit 32 for update skip locked`, jobID, runToken)
	if err != nil {
		return err
	}
	type retired struct {
		id     int64
		reason string
	}
	var pending []retired
	for rows.Next() {
		var item retired
		var live bool
		if err = rows.Scan(&item.id, &item.reason, &live); err != nil {
			rows.Close()
			return err
		}
		if !live {
			pending = append(pending, item)
		}
	}
	if err = rows.Err(); err != nil {
		return err
	}
	sort.Slice(pending, func(i, j int) bool { return pending[i].id < pending[j].id })
	ids := make([]int64, 0, len(pending))
	for _, item := range pending {
		if err = s.tombstoneOSSFileTx(ctx, tx, item.id, item.reason); err != nil {
			return err
		}
		ids = append(ids, item.id)
	}
	if _, err = tx.Exec(ctx, `update catalog_import_job_artifacts set status='abandoned',upload_until=null,upload_token=null,updated_at=now()
 where oss_file_id=any($1) and status='planned'`, ids); err != nil {
		return err
	}
	return nil
}

// recoverOrphanedCatalogImportArtifacts is the durable safety net for a
// cleanup transaction that could not be persisted at the original failure
// site. It takes one attempt at a time so the maintenance worker remains
// resumable and competing instances use row locks instead of duplicating
// deletion work.
func (s *Server) recoverOrphanedCatalogImportArtifacts(ctx context.Context) (bool, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)
	var jobID, runToken string
	err = tx.QueryRow(ctx, `select artifact.job_id,artifact.run_token
		from catalog_import_job_artifacts artifact
		join catalog_import_jobs job on job.id=artifact.job_id
		where artifact.status='planned'
		  and (artifact.upload_until is null or artifact.upload_until<=clock_timestamp())
 and (artifact.cleanup_reason is not null or job.status not in ('validating','importing') or job.run_token<>artifact.run_token)
		order by artifact.oss_file_id for update of job skip locked limit 1`).Scan(&jobID, &runToken)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err = s.compensateCatalogImportArtifactsTx(
		ctx, tx, jobID, runToken, "catalog-import-orphaned-attempt",
	); err != nil {
		return false, err
	}
	if err = tx.Commit(ctx); err != nil {
		return false, err
	}
	return true, nil
}

func lockCatalogImportAttemptTx(ctx context.Context, tx pgx.Tx, jobID, runToken string) error {
	var lockedJobID string
	err := tx.QueryRow(ctx, `with locked as materialized (select id,coalesce(heartbeat_at,updated_at) as last_seen from catalog_import_jobs where id=$1 and run_token=$2 and status in ('validating','importing') for update) select id from locked where last_seen>clock_timestamp()-$3::interval`, jobID, runToken, pgInterval(modExportStaleAfter)).Scan(&lockedJobID)
	if errors.Is(err, pgx.ErrNoRows) {
		return errModExportLeaseLost
	}
	return err
}

func (s *Server) catalogImportUploadGuard(jobID, runToken string) func(context.Context, string, func(context.Context) error) error {
	return func(ctx context.Context, objectKey string, upload func(context.Context) error) error {
		// A statement-level shared lock orders the claim against cancellation.
		// The provider receives neither a connection nor a transaction.
		var token string
		err := s.db.QueryRow(ctx, `with current_job as materialized (
 select id from catalog_import_jobs where id=$1 and run_token=$2 and status in ('validating','importing')
 and coalesce(heartbeat_at,updated_at)>clock_timestamp()-$4::interval for share)
 update catalog_import_job_artifacts a set upload_token=gen_random_uuid(),upload_until=clock_timestamp()+interval '60 seconds'
 from current_job j where a.job_id=j.id and a.run_token=$2 and a.object_key=$3 and a.status='planned'
 and a.upload_token is null and a.uploaded_at is null and a.cleanup_reason is null returning a.upload_token::text`,
			jobID, runToken, objectKey, pgInterval(modExportStaleAfter)).Scan(&token)
		if errors.Is(err, pgx.ErrNoRows) {
			return errModExportLeaseLost
		}
		if err != nil {
			return err
		}
		putCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		putErr := upload(putCtx)
		// A cancelled caller still needs to release its own claim. Losing either
		// fence leaves a durable cleanup request, never a publishable file.
		finish, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer stop()
		var confirmed bool
		err = s.db.QueryRow(finish, `with job as materialized (
 select run_token=$2 and status in ('validating','importing') and coalesce(heartbeat_at,updated_at)>clock_timestamp()-$4::interval valid
 from catalog_import_jobs where id=$1 for share),
 result as (select a.oss_file_id,job.valid and $6 and a.cleanup_reason is null and a.upload_until>clock_timestamp() ok
 from catalog_import_job_artifacts a cross join job where a.job_id=$1 and a.run_token=$2 and a.object_key=$3 and a.upload_token=$5::uuid and a.status='planned')
 update catalog_import_job_artifacts a set upload_token=null,upload_until=null,
 uploaded_at=case when result.ok then clock_timestamp() end,
 cleanup_reason=case when not result.ok then coalesce(a.cleanup_reason,'catalog-import-unconfirmed') end
 from result where result.oss_file_id=a.oss_file_id and a.upload_token=$5::uuid and a.status='planned'
 returning a.uploaded_at is not null`, jobID, runToken, objectKey, pgInterval(modExportStaleAfter), token, putErr == nil && putCtx.Err() == nil).Scan(&confirmed)
		if errors.Is(err, pgx.ErrNoRows) || err == nil && !confirmed && putErr == nil {
			err = errModExportLeaseLost
		}
		return errors.Join(putErr, err)
	}
}
