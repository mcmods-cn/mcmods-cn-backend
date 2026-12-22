package httpapi

import (
	"context"
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"strings"

	aliyunoss "github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss"
	"github.com/jackc/pgx/v5"
	"golang.org/x/sync/errgroup"
)

const maxOSSRehomeConcurrency = 4

type modGalleryObjectForRehome struct {
	galleryPublicID          string
	fileID                   int64
	owner, size              int64
	sha                      string
	filePublicID             string
	objectKey                string
	originalName             string
	restoreReceipt           bool
	bucket, endpoint, region string
	cname                    bool
}

func (s *Server) rehomeModGalleryOSSObjects(ctx context.Context, modID int64) error {
	if err := checkRehomeGeneration(ctx, s.db, modID); err != nil {
		return err
	}
	var projectPublicID string
	if err := s.db.QueryRow(ctx, `select project_code from mods where id=$1`, modID).Scan(&projectPublicID); err != nil {
		return err
	}
	category := ossProjectTextCategory("mod", projectPublicID, projectPublicID, "gallery")
	// The gallery row is the project alias for a sealed upload. Even if a
	// gallery entry is later removed, historical relocations remain discoverable
	// by their recorded destination category.
	rows, err := s.db.Query(ctx, `select gallery.public_id,file.id,file.public_id,file.object_key,file.original_name,coalesce(file.uploader_id,0),file.size_bytes,coalesce(nullif(file.stored_sha256,''),file.sha256),file.bucket,coalesce(nullif(file.api_endpoint,''),file.endpoint),file.region,file.use_cname,false
		from mod_gallery_images gallery join oss_files file on file.id=gallery.oss_file_id and file.status='active'
		where gallery.mod_id=$1 and not exists(select 1 from oss_upload_byte_bindings b where b.file_id=file.id and b.status='committed')
		union all
		select '',file.id,file.public_id,file.object_key,file.original_name,coalesce(file.uploader_id,0),file.size_bytes,coalesce(nullif(file.stored_sha256,''),file.sha256),file.bucket,coalesce(nullif(file.api_endpoint,''),file.endpoint),file.region,file.use_cname,true from oss_files file
		where file.status='active' and file.category=$2 and exists(select 1 from oss_upload_byte_bindings b
			where b.file_id=file.id and b.status='committed' and b.stored_object_key<>file.object_key)
		order by 2`, modID, category)
	if err != nil {
		return err
	}
	items := make([]modGalleryObjectForRehome, 0)
	for rows.Next() {
		var item modGalleryObjectForRehome
		if err = rows.Scan(&item.galleryPublicID, &item.fileID, &item.filePublicID, &item.objectKey, &item.originalName, &item.owner, &item.size, &item.sha, &item.bucket, &item.endpoint, &item.region, &item.cname, &item.restoreReceipt); err != nil {
			rows.Close()
			return err
		}
		items = append(items, item)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	if len(items) == 0 {
		return nil
	}

	client, cfg, err := s.ossClient(ctx)
	if err != nil {
		return err
	}
	targetPrefix := ossObjectPrefix(cfg.Prefix, category)
	group, groupContext := errgroup.WithContext(ctx)
	group.SetLimit(maxOSSRehomeConcurrency)
	for index := range items {
		item := items[index]
		group.Go(func() error {
			if err := checkRehomeGeneration(groupContext, s.db, modID); err != nil {
				return err
			}
			if !fileMatchesConfig(cfg, item.bucket, item.endpoint, item.region) || item.cname != cfg.UseCName {
				return errOSSDeletionCredentialsUnavailable
			}
			extension := strings.ToLower(filepath.Ext(item.objectKey))
			if extension == "" {
				extension = strings.ToLower(filepath.Ext(item.originalName))
			}
			// The registered file owns its immutable bytes. Reordering or replacing a gallery entry must not reuse another file's object key.
			base := path.Join(targetPrefix, "by-file", item.filePublicID)
			targetKey := path.Join(base, newExportID()+extension)
			if item.restoreReceipt {
				if !historicalGalleryObject(item.objectKey, category, item.filePublicID) {
					return errors.New("historical gallery location does not identify its registered file")
				}
				return s.restoreGalleryReceipt(groupContext, cfg, item.fileID, item.objectKey, category)
			}
			if isOSSSealedObjectKey(item.objectKey) || item.objectKey == base+extension || path.Dir(item.objectKey) == base {
				return nil
			}
			source := cfg
			source.Bucket, source.Endpoint, source.Region, source.UseCName = item.bucket, item.endpoint, item.region, item.cname
			reader := newOSSClient(source, source.Endpoint, source.UseCName || isCustomOSSEndpoint(source.Endpoint))
			if err := verifyOSSUploadedSourceBytes(groupContext, reader, source, item.objectKey, item.size, item.sha); err != nil {
				return err
			}
			if err := checkRehomeGeneration(groupContext, s.db, modID); err != nil {
				return err
			}
			// Commit cleanup intent before COPY. The winning transaction must still
			// own the pending intent when it adopts the independent candidate.
			expiry, err := scheduleOSSUploadExpiry(groupContext, s.db, cfg, targetKey, "gallery-candidate", nil)
			if err != nil {
				return err
			}
			if _, copyErr := client.CopyObject(groupContext, &aliyunoss.CopyObjectRequest{
				Bucket:          aliyunoss.Ptr(cfg.Bucket),
				Key:             aliyunoss.Ptr(targetKey),
				SourceBucket:    aliyunoss.Ptr(source.Bucket),
				SourceKey:       aliyunoss.Ptr(item.objectKey),
				ForbidOverwrite: aliyunoss.Ptr("true"),
			}); copyErr != nil {
				return fmt.Errorf("copy gallery %s: %w", item.galleryPublicID, copyErr)
			}
			if err = verifyOSSUploadedSourceBytes(groupContext, client, cfg, targetKey, item.size, item.sha); err != nil {
				return err
			}
			tx, updateErr := s.db.Begin(groupContext)
			if updateErr != nil {
				s.deleteOSSObjectIfUnregistered(groupContext, cfg, targetKey, "mod-gallery-rehome-begin-failed")
				return fmt.Errorf("begin gallery %s rehome transaction: %w", item.galleryPublicID, updateErr)
			}
			defer tx.Rollback(groupContext)
			if err = checkRehomeGeneration(groupContext, tx, modID); err != nil {
				return err
			}
			if err = s.lockOSSSettingsRevision(groupContext, tx, cfg); err != nil {
				return err
			}
			if err = adoptOSSCandidate(groupContext, tx, expiry, targetKey); err != nil {
				return err
			}
			var galleryID int64
			updateErr = tx.QueryRow(groupContext, `select id from mod_gallery_images
				where mod_id=$1 and oss_file_id=$2 for key share`, modID, item.fileID).Scan(&galleryID)
			if updateErr != nil {
				rollbackErr := tx.Rollback(groupContext)
				cleanupErr := s.deleteOSSObjectIfUnregistered(groupContext, cfg, targetKey, "mod-gallery-rehome-binding-changed")
				if errors.Is(updateErr, pgx.ErrNoRows) {
					return errors.Join(rollbackErr, cleanupErr)
				}
				return errors.Join(fmt.Errorf("lock gallery %s binding: %w", item.galleryPublicID, updateErr), rollbackErr, cleanupErr)
			}
			command, updateErr := tx.Exec(groupContext, `update oss_files set object_key=$2,category=$3,bucket=$12,endpoint=$13,api_endpoint=$14,region=$15,use_cname=$16,updated_at=now()
				where id=$1 and object_key=$4 and bucket=$8 and coalesce(nullif(api_endpoint,''),endpoint)=$9 and region=$10 and use_cname=$11 and status='active' and coalesce(uploader_id,0)=$5 and size_bytes=$6 and coalesce(nullif(stored_sha256,''),sha256)=$7 and not exists(select 1 from oss_upload_byte_bindings b where b.file_id=$1 and b.status='committed')`, item.fileID, targetKey, category, item.objectKey, item.owner, item.size, item.sha, item.bucket, item.endpoint, item.region, item.cname, cfg.Bucket, cfg.displayEndpoint(), cfg.Endpoint, cfg.Region, cfg.UseCName)
			if updateErr != nil {
				rollbackErr := tx.Rollback(groupContext)
				s.deleteOSSObjectIfUnregistered(groupContext, cfg, targetKey, "mod-gallery-rehome-record-failed")
				return errors.Join(fmt.Errorf("record gallery %s destination: %w", item.galleryPublicID, updateErr), rollbackErr)
			}
			if command.RowsAffected() != 1 {
				var currentKey string
				if queryErr := tx.QueryRow(groupContext, `select object_key from oss_files where id=$1 and status='active'`, item.fileID).Scan(&currentKey); queryErr == nil && currentKey == targetKey {
					return nil
				}
				rollbackErr := tx.Rollback(groupContext)
				s.deleteOSSObjectIfUnregistered(groupContext, cfg, targetKey, "mod-gallery-rehome-source-changed")
				return errors.Join(fmt.Errorf("record gallery %s destination: source changed", item.galleryPublicID), rollbackErr)
			}
			if updateErr = enqueueOSSObjectDeletionTx(groupContext, tx, ossDeletionTarget{
				Bucket: item.bucket, Endpoint: item.endpoint, Region: item.region, UseCName: item.cname,
				ObjectKey: item.objectKey, Reason: "mod-gallery-rehome",
			}); updateErr != nil {
				rollbackErr := tx.Rollback(groupContext)
				s.deleteOSSObjectIfUnregistered(groupContext, cfg, targetKey, "mod-gallery-rehome-source-delete-queue-failed")
				return errors.Join(fmt.Errorf("queue gallery %s source deletion: %w", item.galleryPublicID, updateErr), rollbackErr)
			}
			if updateErr = tx.Commit(groupContext); updateErr != nil {
				s.deleteOSSObjectIfUnregistered(groupContext, cfg, targetKey, "mod-gallery-rehome-commit-failed")
				return fmt.Errorf("commit gallery %s rehome: %w", item.galleryPublicID, updateErr)
			}
			return nil
		})
	}
	return group.Wait()
}

func checkRehomeGeneration(ctx context.Context, q revisionQuery, modID int64) error {
	job, ok := ctx.Value(rehomeClaimKey{}).(ossRehomeJob)
	if !ok {
		return ctx.Err()
	}
	var valid bool
	if err := q.QueryRow(ctx, liveOSSRehomeJobSQL+`select exists(select 1 from live_rehome_job l join oss_rehome_jobs j on j.id=l.id where j.generation=$3 and j.mod_id=$4)`, job.ID, job.LockToken, job.Generation, modID).Scan(&valid); err != nil {
		return err
	}
	if !valid {
		return errOSSRehomeLeaseLost
	}
	return nil
}

func (s *Server) lockOSSSettingsRevision(ctx context.Context, tx pgx.Tx, cfg ossConfigPayload) error {
	if _, err := tx.Exec(ctx, `select 1 from system_settings where key='oss.aliyun' for share`); err != nil {
		return err
	}
	current, err := readOSSConfig(ctx, tx, s.cfg.SettingsEncryptionKey, s.cfg.SettingsEncryptionKeyPrevious)
	if err != nil {
		return err
	}
	if current.revision != cfg.revision || !fileMatchesConfig(current, cfg.Bucket, cfg.Endpoint, cfg.Region) || cfg.UseCName != current.UseCName {
		return errOSSDeletionCredentialsUnavailable
	}
	return nil
}
