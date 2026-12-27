package httpapi

import (
	"context"
	"errors"
	"log"
	"net/http"
	"strings"
	"time"

	aliyunoss "github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"mcmods-cn-backend/internal/lifecycle"
)

func writePhysicalCapacityError(w http.ResponseWriter, err error) bool {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.ConstraintName != "oss_physical_capacity" {
		return false
	}
	w.Header().Set("Retry-After", "60")
	writeAPIError(w, 503, "OSS_CAPACITY_EXHAUSTED", "storage capacity unavailable", 60, nil)
	return true
}

// Inventory is observational. An eventual list can never authorize deletion,
// mark a grant as unused or release the capacity reserved for that grant.
func (worker *OSSDeletionWorker) runInventory(ctx context.Context) {
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-lifecycle.Stopping(ctx):
			return
		case <-tick.C:
			if !worker.server.cfg.OSSGate.Blocked() && lifecycle.CanClaim(ctx) {
				lifecycle.Run(ctx, func() {
					if err := worker.server.reconcileOSSInventory(ctx); err != nil && ctx.Err() == nil {
						log.Printf("OSS inventory scan deferred (%s)", classifyOSSDeletionFailure(err).class)
					}
				})
			}
		}
	}
}

func (s *Server) reconcileOSSInventory(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	cfg, err := s.ossConfigFromSettingsStrictWithQueryer(ctx, s.db)
	if err != nil || !cfg.Enabled {
		return err
	}
	loc, root, token := storageLocation(cfg.Bucket, cfg.Endpoint), ossRoot(cfg.Prefix)+"/", newExportID()
	var marker string
	err = s.db.QueryRow(ctx, `insert into oss_inventory_scan as i(loc,root,lease,deadline) values($1,$2,$3,clock_timestamp()+interval '1 minute')
 on conflict(loc) do update set lease=$3,deadline=clock_timestamp()+interval '1 minute',root=$2,
 marker=case when i.root=$2 then i.marker else '' end,scanned=case when i.root=$2 then i.scanned else 0 end,
 unknown_bytes=case when i.root=$2 then i.unknown_bytes else 0 end,mismatches=case when i.root=$2 then i.mismatches else 0 end,
 completed_at=case when i.root=$2 then i.completed_at end
 where (i.next_scan<=clock_timestamp() or i.root<>$2) and (i.deadline is null or i.deadline<=clock_timestamp()) returning marker`, loc, root, token).Scan(&marker)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	client, err := configuredOSSClient(cfg, cfg.UseCName)
	if err != nil {
		return err
	}
	req := &aliyunoss.ListObjectsV2Request{Bucket: &cfg.Bucket, Prefix: &root, MaxKeys: 500}
	if marker != "" {
		req.ContinuationToken = &marker
	}
	page, err := client.ListObjectsV2(ctx, req)
	if err != nil {
		return err
	}
	next := ""
	if page.IsTruncated {
		if page.NextContinuationToken == nil || *page.NextContinuationToken == "" || *page.NextContinuationToken == marker || len(*page.NextContinuationToken) > 8192 {
			return errors.New("invalid inventory cursor")
		}
		next = *page.NextContinuationToken
	}
	keys, sizes := []string{}, []int64{}
	if len(page.Contents) > 500 {
		return errors.New("invalid inventory page")
	}
	for _, obj := range page.Contents {
		if obj.Key == nil || !strings.HasPrefix(*obj.Key, root) || obj.Size < 0 {
			return errors.New("invalid inventory entry")
		}
		keys = append(keys, *obj.Key)
		sizes = append(sizes, obj.Size)
	}
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		if err := s.lockOSSSettingsRevision(ctx, tx, cfg); err != nil {
			return err
		}
		var locked string
		if err := tx.QueryRow(ctx, `select lease from oss_inventory_scan where loc=$1 and lease=$2 for update`, loc, token).Scan(&locked); err != nil {
			return err
		}
		// A late write can wake a dormant receipt. The cleanup worker
		// independently verifies the object, current owner and disposition.
		if _, err := tx.Exec(ctx, `update oss_upload_byte_bindings set lease_expires_at=clock_timestamp(),absent_checks=0 where status='discarded' and reconcile_hold='' and file_id is null
 and bucket=$1 and endpoint=$2 and lease_expires_at='infinity' and (sealed_source_key=any($3) or stored_object_key=any($3))`, cfg.Bucket, cfg.Endpoint, keys); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `with page as (select coalesce(sum(bytes),0) as n,coalesce(sum(bytes) filter(where i.k is null),0) as unknown,
 count(*) filter(where i.n<>bytes) as mismatched from unnest($3::text[],$4::bigint[]) p(key,bytes) left join oss_object_inventory i on i.k=p.key and i.loc=$1)
 update oss_inventory_scan set lease=null,deadline=null,marker=$5,
 scanned=case when $5='' then 0 else scanned+n end,unknown_bytes=case when $5='' then 0 else unknown_bytes+unknown end,
 mismatches=case when $5='' then 0 else mismatches+mismatched end,
 provider_bytes=case when $5='' then scanned+n else provider_bytes end,
 untracked_bytes=case when $5='' then unknown_bytes+unknown else untracked_bytes end,
 size_conflicts=case when $5='' then mismatches+mismatched else size_conflicts end,
 completed_at=case when $5='' then clock_timestamp() else completed_at end,
 next_scan=case when $5='' then clock_timestamp()+interval '1 day' else clock_timestamp() end
 from page where loc=$1 and lease=$2 and deadline>clock_timestamp()`, loc, token, keys, sizes, next)
		if err == nil && tag.RowsAffected() != 1 {
			return errOSSDeletionLeaseLost
		}
		return err
	})
}
