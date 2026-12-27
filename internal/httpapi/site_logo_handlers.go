package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image/png"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

const (
	siteLogoPendingSource      = "site_logo_pending"
	siteLogoRetention          = time.Hour
	siteLogoMaximumInputBytes  = 1024 * 1024
	siteLogoMaximumOutputBytes = 2 * 1024 * 1024
	siteLogoMaximumEdge        = 512
)

var errSiteLogoUnavailable = errors.New("shared site logo is unavailable")

func (s *Server) uploadSiteLogo(w http.ResponseWriter, r *http.Request) {
	contentType := normalizeRasterContentType(r.Header.Get("Content-Type"))
	if contentType != "image/png" && contentType != "image/webp" {
		writeAPIError(w, http.StatusUnsupportedMediaType, "SITE_LOGO_FORMAT_INVALID", "logo derivative must be PNG or WebP", 0, nil)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, siteLogoMaximumInputBytes)
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		writeAPIError(w, http.StatusRequestEntityTooLarge, "SITE_LOGO_SIZE_LIMIT", "logo derivative is too large or incomplete", 0, nil)
		return
	}
	data, err := sanitizeSharedSiteLogo(raw, contentType)
	if err != nil {
		writeAPIError(w, http.StatusUnprocessableEntity, "SITE_LOGO_IMAGE_INVALID", "logo must be a complete bounded static raster", 0, nil)
		return
	}
	client, cfg, err := s.ossClient(r.Context())
	if err != nil {
		writeAPIError(w, http.StatusServiceUnavailable, "SITE_LOGO_STORAGE_UNAVAILABLE", "shared logo storage is unavailable", 0, nil)
		return
	}
	objectKey := buildOSSObjectKeyForFile(ossRoleRoot(cfg, ossPrivate), "site/logo", "logo.png")
	actor := currentClaims(r).Subject
	receipt, err := s.storeGeneratedObject(r.Context(), client, cfg, objectKey, "site-logo.png", "image/png", data, actor, siteLogoPendingSource, func(tx pgx.Tx, receipt generatedOSSReceipt) error {
		if e := s.lockOSSSettingsRevision(r.Context(), tx, cfg); e != nil {
			return e
		}
		_, e := tx.Exec(r.Context(), `insert into site_logo_assets(file_id,creator_id) values($1,$2)`, receipt.id, actor)
		return e
	})
	if err != nil {
		status := http.StatusBadGateway
		var databaseError *pgconn.PgError
		if errors.As(err, &databaseError) {
			status = http.StatusInternalServerError
		}
		slog.Warn("shared site logo upload failed", "error", err)
		writeAPIError(w, status, "SITE_LOGO_UPLOAD_FAILED", "failed to store the shared logo", 0, nil)
		return
	}
	writeJSON(w, 201, map[string]string{"url": "/site-assets/site-logo-" + receipt.publicID + ".png", "previewUrl": "/api/v1/admin/config/general/logo/" + receipt.publicID})
}

func reservedLogoSource(source string) bool {
	switch strings.ToLower(strings.TrimSpace(source)) {
	case siteLogoPendingSource, "site_logo":
		return true
	}
	return false
}

func sanitizeSharedSiteLogo(data []byte, contentType string) ([]byte, error) {
	if len(data) == 0 || len(data) > siteLogoMaximumInputBytes {
		return nil, errors.New("invalid logo byte budget")
	}
	decoded, err := decodeBoundedStaticRaster(data, contentType, siteLogoMaximumEdge)
	if err != nil {
		return nil, err
	}
	var output bytes.Buffer
	if err = png.Encode(&output, decoded); err != nil {
		return nil, err
	}
	if output.Len() > siteLogoMaximumOutputBytes {
		return nil, errors.New("invalid logo output budget")
	}
	return output.Bytes(), nil
}

func siteLogoPublicID(value string) string {
	match := publicSiteLogoPathPattern.FindStringSubmatch(strings.TrimSpace(value))
	if len(match) != 2 {
		return ""
	}
	return match[1]
}

const verifiedSiteLogoSQL = ` from site_logo_assets logo join oss_files file on file.id=logo.file_id
 where file.public_id=$1 and file.status='active' and file.scan_status='trusted_generated' and file.content_type='image/png'
 and file.stored_sha256=file.sha256 and length(file.stored_sha256)=64 `
const pendingSiteLogoSQL = ` and not logo.published and file.source='site_logo_pending' and logo.creator_id=$2
 and file.created_at>now()-make_interval(secs=>$3) `

func (s *Server) publicSiteLogo(w http.ResponseWriter, r *http.Request)  { s.serveSiteLogo(w, r, false) }
func (s *Server) previewSiteLogo(w http.ResponseWriter, r *http.Request) { s.serveSiteLogo(w, r, true) }
func (s *Server) serveSiteLogo(w http.ResponseWriter, r *http.Request, preview bool) {
	w.Header().Set("Cache-Control", "private, no-store")
	id := r.PathValue("id")
	if !validCatalogPublicID(id) {
		writeError(w, 404, "site logo not found")
		return
	}
	var a verifiedPreview
	sql := `select file.object_key,file.content_type,file.size_bytes,file.stored_sha256,file.bucket,file.api_endpoint,file.region` + verifiedSiteLogoSQL
	args := []any{id}
	if preview {
		sql += pendingSiteLogoSQL
		args = append(args, currentClaims(r).Subject, int(siteLogoRetention/time.Second))
	} else {
		sql += ` and logo.published and file.source='site_logo' and exists(select from system_settings where key='site.general' and value->>'logoUrl'='/site-assets/site-logo-'||file.public_id||'.png')`
	}
	err := s.db.QueryRow(r.Context(), sql, args...).Scan(&a.key, &a.kind, &a.size, &a.hash, &a.bucket, &a.endpoint, &a.region)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, 404, "site logo not found")
		return
	}
	if err != nil {
		writeAPIError(w, 503, "SITE_LOGO_UNAVAILABLE", "shared logo is temporarily unavailable", 0, nil)
		return
	}
	if !preview {
		w.Header().Set("Cache-Control", "public, no-cache, must-revalidate")
	}
	s.streamVerifiedPreview(w, r, a)
}

type siteGeneralConflict struct{ Current siteGeneralConfig }

func (*siteGeneralConflict) Error() string { return "site settings changed" }

var errSiteRevisionRequired = errors.New("missing site revision")

func (s *Server) saveSiteGeneralConfig(ctx context.Context, payload *siteGeneralConfig, filing siteFilingUpdate, actorID int64) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	initial, err := json.Marshal(defaultSiteGeneralConfig())
	if err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `insert into system_settings(key,value) values($1,$2::jsonb) on conflict(key) do nothing`, siteGeneralSettingKey, initial); err != nil {
		return err
	}
	var previousRaw []byte
	err = tx.QueryRow(ctx, `select value from system_settings where key=$1 for update`, siteGeneralSettingKey).Scan(&previousRaw)
	previous, err := decodeSiteGeneralSetting(previousRaw, err)
	if err != nil {
		return err
	}
	if payload.Revision <= 0 {
		return errSiteRevisionRequired
	}
	if payload.Revision != previous.Revision {
		return &siteGeneralConflict{Current: previous}
	}
	filing.preserveOmitted(payload, previous)
	newID, oldID := siteLogoPublicID(payload.LogoURL), siteLogoPublicID(previous.LogoURL)
	if newID != "" && newID != oldID {
		var fileID int64
		var bucket, endpoint, region string
		err = tx.QueryRow(ctx, `select file.id,file.bucket,file.api_endpoint,file.region`+verifiedSiteLogoSQL+pendingSiteLogoSQL+` for update of file,logo`, newID, actorID, int(siteLogoRetention/time.Second)).Scan(&fileID, &bucket, &endpoint, &region)
		if errors.Is(err, pgx.ErrNoRows) {
			return errSiteLogoUnavailable
		}
		if err != nil {
			return err
		}
		cfg, e := s.ossConfigFromSettingsStrictWithQueryer(ctx, tx)
		if e != nil || !fileMatchesConfig(cfg, bucket, endpoint, region) {
			return errSiteLogoUnavailable
		}
		if e = s.lockOSSSettingsRevision(ctx, tx, cfg); e != nil {
			return e
		}
		if _, err = tx.Exec(ctx, `update site_logo_assets set published=true where file_id=$1`, fileID); err != nil {
			return err
		}
		if _, err = tx.Exec(ctx, `update oss_files set source='site_logo',updated_at=now() where id=$1`, fileID); err != nil {
			return err
		}
	}
	payload.Revision++
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `update system_settings set value=$2::jsonb,updated_by=$3,updated_at=now() where key=$1`, siteGeneralSettingKey, raw, actorID); err != nil {
		return err
	}
	if oldID != "" && oldID != newID {
		var fileID int64
		err = tx.QueryRow(ctx, `select file.id from oss_files file join site_logo_assets logo on logo.file_id=file.id where file.public_id=$1 and file.source='site_logo' and logo.published for update`, oldID).Scan(&fileID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if err == nil {
			if _, err = tx.Exec(ctx, `update site_logo_assets set published=false where file_id=$1`, fileID); err != nil {
				return err
			}
			if err = s.tombstoneOSSFileTx(ctx, tx, fileID, "site_logo_replaced"); err != nil {
				return err
			}
			// New requests lose access immediately. Give in-flight streams time to finish.
			if _, err = tx.Exec(ctx, `update oss_object_deletion_outbox set next_attempt_at=greatest(next_attempt_at,now()+interval '5 minutes')
 where oss_file_id=$1 and reason='site_logo_replaced' and status='pending'`, fileID); err != nil {
				return err
			}
		}
	}
	return tx.Commit(ctx)
}

func (worker *MaintenanceWorker) pruneSiteLogoUploads(ctx context.Context) {
	for batch := 0; batch < maintenanceMaxBatches && ctx.Err() == nil; batch++ {
		tx, err := worker.server.db.Begin(ctx)
		if err != nil {
			slog.Warn("begin shared logo cleanup failed", "error", err)
			return
		}
		rows, err := tx.Query(ctx, `select file.id from oss_files file join site_logo_assets logo on logo.file_id=file.id where not logo.published and file.source='site_logo_pending' and file.status='active'
			and file.created_at<=now()-make_interval(secs=>$2) order by file.created_at,file.id for update skip locked limit $1`, maintenanceBatchSize, int(siteLogoRetention/time.Second))
		if err != nil {
			_ = tx.Rollback(ctx)
			slog.Warn("claim shared logo cleanup failed", "error", err)
			return
		}
		ids := make([]int64, 0, maintenanceBatchSize)
		for rows.Next() {
			var id int64
			if err = rows.Scan(&id); err != nil {
				break
			}
			ids = append(ids, id)
		}
		rows.Close()
		if err == nil {
			err = rows.Err()
		}
		if err == nil {
			for _, id := range ids {
				if err = worker.server.tombstoneOSSFileTx(ctx, tx, id, "site_logo_upload_expired"); err != nil {
					break
				}
			}
		}
		if err != nil {
			_ = tx.Rollback(ctx)
			slog.Warn("queue shared logo cleanup failed", "error", err)
			return
		}
		if err = tx.Commit(ctx); err != nil {
			slog.Warn("commit shared logo cleanup failed", "error", err)
			return
		}
		if len(ids) < maintenanceBatchSize {
			return
		}
	}
}
