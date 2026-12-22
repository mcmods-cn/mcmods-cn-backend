package httpapi

import (
	"context"
	"errors"
	"time"
)

var errOSSRawUploadRetired = errors.New("original OSS upload has been retired")

func (s *Server) persistOSSByteBindingPreparation(ctx context.Context, b *ossUploadByteBinding, req ossCompleteUploadRequest, owner, sourceSize int64) error {
	b.Owner = owner
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err = lockOSSOriginalUploadKeyTx(ctx, tx, b.cfg, b.UploadKey); err != nil {
		return err
	}
	if err := requireOSSOriginalUploadLiveTx(ctx, tx, b.cfg, b.UploadKey); err != nil {
		return err
	}
	if req.location != nil {
		if err = verifyUploadIntent(ctx, tx, b.cfg, req, owner, true); err != nil {
			return err
		}
	}
	if _, err = tx.Exec(ctx, `insert into oss_upload_byte_bindings(id,owner_id,bucket,endpoint,region,use_cname,upload_object_key,logical_category,source,original_name,declared_sha256,declared_size_bytes,sealed_source_key,stored_object_key,run_token,lease_expires_at,file_endpoint)
 values($1::uuid,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$13,$14,clock_timestamp()+make_interval(secs=>$15),$16)`, b.ID, owner, b.cfg.Bucket, b.cfg.Endpoint, b.cfg.Region, b.cfg.UseCName || isCustomOSSEndpoint(b.cfg.Endpoint), b.UploadKey, req.Category, req.Source, req.OriginalName, req.SHA256, sourceSize, b.SourceKey, b.Token, int(ossByteBindingLease/time.Second), b.cfg.displayEndpoint()); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
