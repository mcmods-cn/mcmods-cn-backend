package httpapi

import (
	"context"
	"fmt"
	"image"
	"sync"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/sync/singleflight"
)

const catalogPNGEncoder = "catalog-png-v1"

// Only successful renders from fully decoded inputs enter this bounded cache.
// No raw private input or provider credentials survive the call.
var renderedIcons = struct {
	sync.Mutex
	group singleflight.Group
	png   map[string][]byte
	bytes int
}{png: make(map[string][]byte)}

func cachedCatalogPNG(cfg ossConfigPayload, project, source, input string, decoded image.Image, size int) ([]byte, error) {
	key := sha256Hex([]byte(fmt.Sprintf("%q/%q/%q/%q/%q/%d/%s", cfg.Bucket, cfg.Endpoint, project, source, catalogPNGEncoder, size, sha256Hex([]byte(input)))))
	v, err, _ := renderedIcons.group.Do(key, func() (any, error) {
		renderedIcons.Lock()
		hit, ok := renderedIcons.png[key]
		renderedIcons.Unlock()
		if ok {
			return hit, nil
		}
		b, e := renderEmbeddedIconPNG(decoded, size)
		if e != nil {
			return nil, e
		}
		renderedIcons.Lock()
		defer renderedIcons.Unlock()
		if len(renderedIcons.png) >= 1024 || renderedIcons.bytes+len(b) > 16<<20 {
			clear(renderedIcons.png)
			renderedIcons.bytes = 0
		}
		renderedIcons.png[key] = b
		renderedIcons.bytes += len(b)
		return b, nil
	})
	if err != nil {
		return nil, err
	}
	return v.([]byte), nil
}

func (s *Server) retireCatalogMedia(ctx context.Context, c *pgxpool.Conn) error {
	return pgx.BeginFunc(ctx, c, func(tx pgx.Tx) error {
		// Preserve review evidence for 30 days and respect explicit legal holds,
		// manual resources, retained templates and concurrent import reservations.
		if _, err := tx.Exec(ctx, `with expired as(
 select m.revision_id,m.asset_path from catalog_import_revisions r join catalog_import_media m on m.revision_id=r.id
 where not r.is_active and not r.retain_media and r.status in ('rejected','superseded') and r.retired_at<now()-interval '30 days'
 and not exists(select from mod_resource_version_details d where m.oss_file_id in(d.icon_file_id,d.icon_small_file_id,d.render_file_id))
 and not exists(select from recipe_layout_templates t where t.background_file_id=m.oss_file_id)
 and not exists(select from catalog_resource_definitions where m.oss_file_id in(icon_file_id,render_file_id)) and not exists(select from catalog_media_holds h where h.file_id=m.oss_file_id)
 order by r.retired_at,r.id,m.asset_path limit 100 for update of r,m skip locked)
 delete from catalog_import_media m using expired e where (m.revision_id,m.asset_path)=(e.revision_id,e.asset_path)`); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `select f.id from oss_files f
 where f.status='active' and (exists(select from catalog_media_keys k where k.file_id=f.id) or exists(select from catalog_import_job_artifacts a where a.oss_file_id=f.id and a.status='active')) and not exists(select from mod_resource_version_details d where f.id in(d.icon_file_id,d.icon_small_file_id,d.render_file_id))
 and not exists(select from recipe_layout_templates where background_file_id=f.id)
 and not exists(select from catalog_import_media where oss_file_id=f.id)
 and not exists(select from catalog_resource_definitions where f.id in(icon_file_id,render_file_id)) and not exists(select from catalog_media_holds where file_id=f.id)
 order by f.id limit 50 for update of f skip locked`)
		if err != nil {
			return err
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
		if err != nil {
			return err
		}
		for _, id := range ids {
			if used, e := hasOSSOwner(ctx, tx, id); e != nil {
				return e
			} else if used {
				continue
			}
			if _, err = tx.Exec(ctx, `update catalog_import_job_artifacts set status='abandoned',updated_at=now() where oss_file_id=$1 and status='active'`, id); err != nil {
				return err
			}
			if err = s.tombstoneOSSFileTx(ctx, tx, id, "catalog_media_retired"); err != nil {
				return err
			}
		}
		return nil
	})
}
