package httpapi

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"golang.org/x/sync/errgroup"
)

const maxOSSRehomeConcurrency = 4

type modGalleryObjectForRehome struct {
	fileID                   int64
	filePublicID, objectKey  string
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
	// Preserve legacy literal keys too. Only repair past physical relocations.
	_, cfg, err := s.ossClient(ctx)
	if err != nil {
		return err
	}
	var mismatch bool
	if err = s.db.QueryRow(ctx, `select exists(select from mod_gallery_images g join oss_files f on f.id=g.oss_file_id where g.mod_id=$1 and f.status='active' and (f.bucket,coalesce(nullif(f.api_endpoint,''),f.endpoint),f.region,f.use_cname) is distinct from ($2::text,$3::text,$4::text,$5::boolean))`, modID, cfg.Bucket, cfg.Endpoint, cfg.Region, cfg.UseCName).Scan(&mismatch); err != nil {
		return err
	}
	if mismatch {
		return errOSSDeletionCredentialsUnavailable
	}
	rows, err := s.db.Query(ctx, `select file.id,file.public_id,file.object_key,file.bucket,coalesce(nullif(file.api_endpoint,''),file.endpoint),file.region,file.use_cname from oss_files file
		where file.status='active' and file.category=$1 and exists(select 1 from oss_upload_byte_bindings b
			where b.file_id=file.id and b.status='committed' and b.stored_object_key<>file.object_key)
		order by 2`, category)
	if err != nil {
		return err
	}
	items := make([]modGalleryObjectForRehome, 0)
	for rows.Next() {
		var item modGalleryObjectForRehome
		if err = rows.Scan(&item.fileID, &item.filePublicID, &item.objectKey, &item.bucket, &item.endpoint, &item.region, &item.cname); err != nil {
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
			if !historicalGalleryObject(item.objectKey, category, item.filePublicID) {
				return errors.New("historical gallery location does not identify its registered file")
			}
			return s.restoreGalleryReceipt(groupContext, cfg, item.fileID, item.objectKey, category)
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
