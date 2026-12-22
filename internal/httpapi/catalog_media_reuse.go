package httpapi

import (
	"context"
	"errors"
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

// A successful attempt keeps its own media rows. Protect the interval between
// lookup and staging with a hold tied to the locked job attempt. A stale
// attempt can only abandon pending objects it created itself.
func reuseCatalogMedia(ctx context.Context, tx pgx.Tx, cfg ossConfigPayload, job, token string, owner int64, source string, a modExportUploadAsset) (int64, error) {
	var id int64
	err := tx.QueryRow(ctx, `select f.id from catalog_media_keys k
 join oss_files f on f.id=k.file_id
 join catalog_import_media m on m.oss_file_id=f.id
 join catalog_import_revisions r on r.id=m.revision_id
 join catalog_import_jobs j on j.mod_id=r.mod_id
 where j.id=$1 and j.run_token=$2 and j.created_by=$3 and f.uploader_id=$3 and r.status in ('ready','partial','superseded')
 and f.bucket=$4 and f.endpoint=$5 and f.source=$6 and f.status='active' and f.scan_status='clean'
 and k.encoder=$7 and k.width=$8 and k.height=$9 and k.digest=$10 and f.sha256=$10 and f.size_bytes=$11 and f.content_type='image/png'
 and m.width=k.width and m.height=k.height and m.media_kind='png' and m.sha256=k.digest
 order by f.id limit 1 for share of f`, job, token, owner, cfg.Bucket, cfg.Endpoint, source, catalogPNGEncoder, a.Width, a.Height, a.Digest, a.ByteLength).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	_, err = tx.Exec(ctx, `insert into catalog_media_holds(job_id,run_token,file_id)values($1,$2,$3) on conflict do nothing`, job, token, id)
	return id, err
}

func (s *Server) retireCatalogMedia(ctx context.Context, c *pgxpool.Conn) error {
	return pgx.BeginFunc(ctx, c, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `select f.id from catalog_media_keys k join oss_files f on f.id=k.file_id
 where f.status='active' and not exists(select from catalog_import_media where oss_file_id=f.id)
 and not exists(select from catalog_media_holds where file_id=f.id)
 order by f.id limit 50 for update of f skip locked`)
		if err != nil {
			return err
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
		if err != nil {
			return err
		}
		for _, id := range ids {
			if err = s.tombstoneOSSFileTx(ctx, tx, id, "catalog_media_retired"); err != nil {
				return err
			}
		}
		return nil
	})
}
