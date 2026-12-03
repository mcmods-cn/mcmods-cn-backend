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
	galleryPublicID string
	fileID          int64
	filePublicID    string
	objectKey       string
	originalName    string
	restoreReceipt  bool
}

func (s *Server) rehomeModGalleryOSSObjects(ctx context.Context, modID int64) error {
	var projectPublicID string
	if err := s.db.QueryRow(ctx, `select project_code from mods where id=$1`, modID).Scan(&projectPublicID); err != nil {
		return err
	}
	category := ossProjectTextCategory("mod", projectPublicID, projectPublicID, "gallery")
	// The gallery row is the project alias for a sealed upload. Even if a
	// gallery entry is later removed, historical relocations remain discoverable
	// by their recorded destination category.
	rows, err := s.db.Query(ctx, `select gallery.public_id,file.id,file.public_id,file.object_key,file.original_name,false
		from mod_gallery_images gallery join oss_files file on file.id=gallery.oss_file_id and file.status='active'
		where gallery.mod_id=$1 and not exists(select 1 from oss_upload_byte_bindings b where b.file_id=file.id and b.status='committed')
		union all
		select '',file.id,file.public_id,file.object_key,file.original_name,true from oss_files file
		where file.status='active' and file.category=$2 and exists(select 1 from oss_upload_byte_bindings b
			where b.file_id=file.id and b.status='committed' and b.stored_object_key<>file.object_key)
		order by 2`, modID, category)
	if err != nil {
		return err
	}
	items := make([]modGalleryObjectForRehome, 0)
	for rows.Next() {
		var item modGalleryObjectForRehome
		if err = rows.Scan(&item.galleryPublicID, &item.fileID, &item.filePublicID, &item.objectKey, &item.originalName, &item.restoreReceipt); err != nil {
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
			extension := strings.ToLower(filepath.Ext(item.objectKey))
			if extension == "" {
				extension = strings.ToLower(filepath.Ext(item.originalName))
			}
			// The registered file owns its immutable bytes. Reordering or replacing a gallery entry must not reuse another file's object key.
			targetKey := path.Join(targetPrefix, "by-file", item.filePublicID+extension)
			if item.restoreReceipt {
				if !historicalGalleryObject(item.objectKey, category, item.filePublicID) {
					return errors.New("historical gallery location does not identify its registered file")
				}
				return s.restoreGalleryReceipt(groupContext, cfg, item.fileID, item.objectKey, category)
			}
			if isOSSSealedObjectKey(item.objectKey) || item.objectKey == targetKey {
				return nil
			}
			if _, copyErr := client.CopyObject(groupContext, &aliyunoss.CopyObjectRequest{
				Bucket:          aliyunoss.Ptr(cfg.Bucket),
				Key:             aliyunoss.Ptr(targetKey),
				SourceBucket:    aliyunoss.Ptr(cfg.Bucket),
				SourceKey:       aliyunoss.Ptr(item.objectKey),
				ForbidOverwrite: aliyunoss.Ptr("false"),
			}); copyErr != nil {
				return fmt.Errorf("copy gallery %s: %w", item.galleryPublicID, copyErr)
			}
			tx, updateErr := s.db.Begin(groupContext)
			if updateErr != nil {
				s.deleteOSSObjectIfUnregistered(groupContext, cfg, targetKey, "mod-gallery-rehome-begin-failed")
				return fmt.Errorf("begin gallery %s rehome transaction: %w", item.galleryPublicID, updateErr)
			}
			defer tx.Rollback(groupContext)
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
			command, updateErr := tx.Exec(groupContext, `update oss_files set object_key=$2,category=$3,updated_at=now()
				where id=$1 and object_key=$4 and status='active' and not exists(select 1 from oss_upload_byte_bindings b where b.file_id=$1 and b.status='committed')`, item.fileID, targetKey, category, item.objectKey)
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
				Bucket: cfg.Bucket, Endpoint: cfg.Endpoint, Region: cfg.Region, UseCName: cfg.UseCName,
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
