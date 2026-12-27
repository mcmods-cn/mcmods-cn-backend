package httpapi

import (
	"context"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"log"
	"mcmods-cn-backend/internal/database"
	"mcmods-cn-backend/internal/querycache"
	"sync"
	"sync/atomic"
	"time"

	"mcmods-cn-backend/internal/lifecycle"
)

const (
	maintenanceBatchSize  = 1000
	maintenanceMaxBatches = 4
)

const stickerUploadRetention = time.Hour

// MaintenanceWorker keeps expiration cleanup outside user-facing request
// transactions. Each delete is bounded so a large backlog cannot hold a long
// table lock or delay API responses.
type MaintenanceWorker struct {
	server *Server
}

func NewMaintenanceWorker(server *Server) *MaintenanceWorker {
	return &MaintenanceWorker{server: server}
}

func (worker *MaintenanceWorker) Start(ctx context.Context) <-chan struct{} {
	done := make(chan struct{})
	lifecycle.Go(ctx, func() {
		defer close(done)
		if worker != nil && worker.server != nil && worker.server.db != nil {
			worker.run(ctx)
		}
	})
	return done
}

func (worker *MaintenanceWorker) run(ctx context.Context) {
	lifecycle.Run(ctx, func() { worker.prune(ctx) })
	ticker := time.NewTicker(10 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-lifecycle.Stopping(ctx):
			return
		case <-ticker.C:
			lifecycle.Run(ctx, func() { worker.prune(ctx) })
		}
	}
}

func (worker *MaintenanceWorker) prune(ctx context.Context) {
	worker.pruneWithTimeout(ctx, 30*time.Second)
}

func (worker *MaintenanceWorker) pruneWithTimeout(ctx context.Context, timeout time.Duration) {
	// Security state goes first. Every category gets its own deadline and a
	// fixed batch budget; a blocked or backlogged category cannot consume the
	// next category's time. All deadlines still inherit shutdown cancellation.
	for _, prune := range []func(context.Context){
		worker.expireBans,
		worker.refreshDashboardOSS,
		worker.publishExpiredBanVersions,
		worker.pruneBlueprintUploads,
		worker.pruneReportEvidence,
		worker.pruneStickerUploads,
		worker.pruneSiteLogoUploads,
		worker.pruneSkinTextureBlobs,
		worker.pruneCatalogImportArtifacts,
		worker.upgradeLogShares,
		worker.reconcileSeedBudget,
	} {
		if !lifecycle.CanClaim(ctx) {
			return
		}
		pruneCtx, cancel := context.WithTimeout(ctx, timeout)
		prune(pruneCtx)
		cancel()
	}
	// Claim only unlocked rows. A renewal or deletion may already be in progress
	// while the preceding row version still looks expired.
	for _, statement := range []string{
		`delete from ai_task_logs where id in (select id from ai_task_logs where request_state='settled' and created_at<now()-interval '90 days'
 order by created_at,id for update skip locked limit $1)`,
		`delete from ai_quota_periods where ctid in (select ctid from ai_quota_periods where starts_at<now()-interval '120 days'
 order by starts_at for update skip locked limit $1)`,
		`delete from nats_instances where instance_id in (
         select instance_id from nats_instances where heartbeat_at<now()-interval '1 day'
         order by heartbeat_at,instance_id for update skip locked limit $1
        )`,
		`update log_shares set title='',original_name='',redaction_counts='{}',skipped_entries='[]' where id in (
 select id from log_shares where status in ('expired','deleted','source_deleted','failed')
 and (title<>'' or original_name<>'' or redaction_counts<>'{}' or skipped_entries<>'[]') order by coalesce(deleted_at,expires_at),id for update skip locked limit $1)`,
		`delete from log_shares where id in (select s.id from log_shares s where status in ('expired','deleted','source_deleted','failed') and coalesce(deleted_at,expires_at)<now()-interval '30 days'
 and not exists(select from comment_log_bindings b where b.log_share_id=s.id) and not exists(select from log_share_entries e where e.log_share_id=s.id)
 order by coalesce(deleted_at,expires_at),s.id for update skip locked limit $1)`,
		`update log_shares set status='expired',title='',original_name=''  where id in (
			select id from log_shares where expires_at<=now() and status in ('processing','ready')
			order by expires_at,id for update skip locked limit $1
		)`,
		`delete from log_share_entries where id in (
			select entry.id from log_share_entries entry join log_shares share on share.id=entry.log_share_id
			where share.status in ('expired','deleted','source_deleted','failed') order by entry.id for update of entry skip locked limit $1
		)`,
		`delete from user_drafts where id in (
			select id from user_drafts where expires_at<=now() order by expires_at,id for update skip locked limit $1
		)`,
		`delete from yggdrasil_join_sessions where server_id in (
			select server_id from yggdrasil_join_sessions where expires_at<=now() order by expires_at,server_id for update skip locked limit $1
		)`,
		`delete from user_presence_sessions where session_hash in (
			select session_hash from user_presence_sessions where last_active_at<now()-interval '1 day' order by last_active_at,session_hash for update skip locked limit $1
		)`,
	} {
		if !lifecycle.CanClaim(ctx) {
			return
		}
		pruneCtx, cancel := context.WithTimeout(ctx, timeout)
		for batch := 0; batch < maintenanceMaxBatches && lifecycle.CanClaim(pruneCtx); batch++ {
			command, err := worker.server.db.Exec(pruneCtx, statement, maintenanceBatchSize)
			if err != nil {
				log.Printf("background expiration cleanup failed: %v", err)
				break
			}
			if command.RowsAffected() < maintenanceBatchSize {
				break
			}
		}
		cancel()
	}
}

func (worker *MaintenanceWorker) refreshDashboardOSS(ctx context.Context) {
	if _, err := worker.server.db.Exec(ctx, "select dashboard_oss_snapshot()"); err != nil {
		log.Printf("dashboard sample failed: %v", err)
	}
}

func (worker *MaintenanceWorker) pruneCatalogImportArtifacts(ctx context.Context) {
	for batch := 0; batch < maintenanceMaxBatches && lifecycle.CanClaim(ctx); batch++ {
		recovered, err := worker.server.recoverOrphanedCatalogImportArtifacts(ctx)
		if err != nil {
			log.Printf("recover orphaned catalog import artifacts: %v", err)
			return
		}
		if !recovered {
			return
		}
	}
}

// pruneSkinTextureBlobs calibrates missed request-time cleanup without scanning
// the skin history. idx_skin_texture_blobs_unreferenced keeps each batch on the
// transactionally maintained active_reference_count=0 projection.
var textureCleaned, textureCleanupFailures, banPublishFailures atomic.Uint64

func (worker *MaintenanceWorker) pruneSkinTextureBlobs(ctx context.Context) {
	// Serialize only the scanner, never asset writes. Each hash gets a fresh
	// transaction with the normal lifecycle lock before the blob row lock.
	err := database.WithAdvisoryLock(ctx, worker.server.db, "skin-texture-gc", false, func(conn *pgxpool.Conn) error {
		const size = 32
		for batch := 0; batch < maintenanceMaxBatches && lifecycle.CanClaim(ctx); batch++ {
			rows, err := conn.Query(ctx, `select blob.hash from skin_texture_blobs blob join oss_files file on file.id=blob.oss_file_id and file.status='active'
 where blob.active_reference_count=0 and blob.cleanup_after<=now()
 order by blob.cleanup_after,blob.created_at,blob.hash limit $1`, size)
			if err != nil {
				return err
			}
			hashes, err := pgx.CollectRows(rows, pgx.RowTo[string])
			if err != nil {
				return err
			}
			for _, hash := range hashes {
				if !lifecycle.CanClaim(ctx) {
					return ctx.Err()
				}
				err := pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
					if _, e := tx.Exec(ctx, `set local lock_timeout='250ms';set local statement_timeout='2s'`); e != nil {
						return e
					}
					return worker.server.tombstoneUnreferencedMinecraftTextureBlobTx(ctx, tx, hash, "unreferenced_minecraft_texture_blob")
				})
				if err == nil {
					textureCleaned.Add(1)
					continue
				}
				textureCleanupFailures.Add(1)
				log.Printf("texture cleanup %s: %v", hash, err)
				// Never block the scanner connection on a row being reused.
				_, e := conn.Exec(ctx, `update skin_texture_blobs set cleanup_attempts=cleanup_attempts+1,
 cleanup_after=now()+make_interval(mins=>1<<least(cleanup_attempts,10))
 where hash in (select hash from skin_texture_blobs where hash=$1 and active_reference_count=0 for update skip locked)`, hash)
				if e != nil {
					log.Printf("defer texture cleanup %s: %v", hash, e)
				}
			}
			if len(hashes) < size {
				break
			}
		}
		return nil
	})
	if err != nil {
		log.Printf("skin cleanup: %v", err)
	}
}

func (worker *MaintenanceWorker) pruneBlueprintUploads(ctx context.Context) {
	for batch := 0; batch < maintenanceMaxBatches && lifecycle.CanClaim(ctx); batch++ {
		tx, err := worker.server.db.Begin(ctx)
		if err != nil {
			log.Printf("begin expired blueprint upload cleanup: %v", err)
			return
		}
		rows, err := tx.Query(ctx, `select id from blueprints
			where status='uploading' and upload_expires_at is not null and upload_expires_at<=now()
            and not exists(select from oss_multipart_sessions m where m.object_key=blueprints.original_object_key and (m.status='completing' or m.merge_uncertain))
			order by upload_expires_at,id for update skip locked limit $1`, maintenanceBatchSize)
		if err != nil {
			tx.Rollback(ctx)
			log.Printf("claim expired blueprint upload cleanup: %v", err)
			return
		}
		blueprintIDs := make([]int64, 0, maintenanceBatchSize)
		for rows.Next() {
			var blueprintID int64
			if err = rows.Scan(&blueprintID); err != nil {
				break
			}
			blueprintIDs = append(blueprintIDs, blueprintID)
		}
		rows.Close()
		if err == nil {
			err = rows.Err()
		}
		if err == nil && len(blueprintIDs) > 0 {
			err = deletePendingBlueprintUploadRowsTx(ctx, tx, blueprintIDs)
		}
		if err != nil {
			tx.Rollback(ctx)
			log.Printf("delete expired blueprint uploads: %v", err)
			return
		}
		if err = tx.Commit(ctx); err != nil {
			log.Printf("commit expired blueprint upload cleanup: %v", err)
			return
		}
		if len(blueprintIDs) < maintenanceBatchSize {
			return
		}
	}
}

func (worker *MaintenanceWorker) pruneStickerUploads(ctx context.Context) {
	for batch := 0; batch < maintenanceMaxBatches && lifecycle.CanClaim(ctx); batch++ {
		tx, err := worker.server.db.Begin(ctx)
		if err != nil {
			log.Printf("begin temporary sticker upload cleanup: %v", err)
			return
		}
		rows, err := tx.Query(ctx, `select file.id from oss_files file
			where file.status='active'
			  and (source='sticker-upload' or source like 'sticker-upload:%')
			  and file.created_at<now()-make_interval(secs=>$2)
			  and not exists(select 1 from stickers where image_file_id=file.id)
			order by file.created_at,file.id for update of file skip locked limit $1`,
			maintenanceBatchSize, int(stickerUploadRetention/time.Second))
		if err != nil {
			tx.Rollback(ctx)
			log.Printf("claim temporary sticker upload cleanup: %v", err)
			return
		}
		fileIDs := make([]int64, 0, maintenanceBatchSize)
		for rows.Next() {
			var fileID int64
			if err = rows.Scan(&fileID); err != nil {
				break
			}
			fileIDs = append(fileIDs, fileID)
		}
		rows.Close()
		if err == nil {
			err = rows.Err()
		}
		for _, fileID := range fileIDs {
			if err != nil {
				break
			}
			err = worker.server.tombstoneUnreferencedStickerFileTx(ctx, tx, fileID, "sticker_upload_expired")
		}
		if err != nil {
			tx.Rollback(ctx)
			log.Printf("queue temporary sticker upload cleanup: %v", err)
			return
		}
		if err = tx.Commit(ctx); err != nil {
			log.Printf("commit temporary sticker upload cleanup: %v", err)
			return
		}
		if len(fileIDs) < maintenanceBatchSize {
			return
		}
	}
}

func (worker *MaintenanceWorker) expireBans(ctx context.Context) {
	for batch := 0; batch < maintenanceMaxBatches && lifecycle.CanClaim(ctx); batch++ {
		tag, err := worker.server.db.Exec(ctx, `with candidates as (
 select id from ban_records where status='active' and ends_at is not null and ends_at<=now()
 order by ends_at,id for update skip locked limit $1`+expireBanRowsSQL, maintenanceBatchSize)
		if err != nil {
			log.Printf("expire bans: %v", err)
			return
		}
		if tag.RowsAffected() < maintenanceBatchSize {
			return
		}
	}
}
func (worker *MaintenanceWorker) publishExpiredBanVersions(ctx context.Context) {
	type publication struct{ ID, Version, Generation int64 }
	for batch := 0; batch < maintenanceMaxBatches && lifecycle.CanClaim(ctx); batch++ {
		rows, err := worker.server.db.Query(ctx, `with due as (
 select user_id from expired_ban_publications where available_at<=now() order by available_at,user_id for update skip locked limit $1
 ) update expired_ban_publications p set attempts=attempts+1,available_at=now()+make_interval(secs=>30*(1<<least(attempts,7)))
 from due join users u on u.id=due.user_id where p.user_id=due.user_id returning p.user_id,u.permission_version,p.generation`, maintenanceBatchSize)
		if err != nil {
			log.Printf("load expired ban versions: %v", err)
			return
		}
		work, err := pgx.CollectRows(rows, pgx.RowToStructByPos[publication])
		if err != nil {
			log.Printf("decode expired bans: %v", err)
			return
		}
		if len(work) == 0 {
			return
		}
		results := make(chan publication, len(work))
		var wg sync.WaitGroup
		for slot := range min(8, len(work)) {
			wg.Go(func() {
				for i := slot; i < len(work) && ctx.Err() == nil; i += 8 {
					v := work[i]
					if err := worker.server.refreshSharedVersionPointer(ctx, querycache.UserPermissionVersionKey(v.ID), func() (int64, error) { return v.Version, nil }); err != nil {
						banPublishFailures.Add(1)
						worker.server.securityVersionRefreshFailures.Add(1)
						log.Printf("publish expired ban permission version user=%d: %v", v.ID, err)
						continue
					}
					results <- v
				}
			})
		}
		wg.Wait()
		close(results)
		var ids, generations []int64
		for v := range results {
			ids = append(ids, v.ID)
			generations = append(generations, v.Generation)
		}
		if _, err = worker.server.db.Exec(ctx, `delete from expired_ban_publications p using unnest($1::bigint[],$2::bigint[]) sent(id,generation)
 where p.user_id=sent.id and p.generation=sent.generation`, ids, generations); err != nil {
			log.Printf("finish expired ban publications: %v", err)
			return
		}
		if len(work) < maintenanceBatchSize {
			return
		}
	}
}

// pruneReportEvidence removes only the OSS object while retaining immutable
// evidence metadata on the report. The existing OSS deletion outbox supplies
// durable retries; marking the file deleted immediately also closes the access
// path before physical deletion succeeds.
func (worker *MaintenanceWorker) pruneReportEvidence(ctx context.Context) {
	for batch := 0; batch < maintenanceMaxBatches && lifecycle.CanClaim(ctx); batch++ {
		tx, err := worker.server.db.Begin(ctx)
		if err != nil {
			log.Printf("begin report evidence cleanup: %v", err)
			return
		}
		rows, err := tx.Query(ctx, `select evidence.id,file.id
			from report_evidence evidence
			left join oss_files file on file.object_key=evidence.object_key
			where evidence.status in ('temporary','pending_delete') and evidence.cleanup_after<=now()
			order by evidence.cleanup_after,evidence.id for update of evidence skip locked limit $1`, maintenanceBatchSize)
		if err != nil {
			tx.Rollback(ctx)
			log.Printf("claim report evidence cleanup: %v", err)
			return
		}
		type cleanupItem struct {
			evidenceID int64
			fileID     *int64
		}
		items := make([]cleanupItem, 0, maintenanceBatchSize)
		for rows.Next() {
			var item cleanupItem
			if err = rows.Scan(&item.evidenceID, &item.fileID); err != nil {
				break
			}
			items = append(items, item)
		}
		rows.Close()
		if err == nil {
			err = rows.Err()
		}
		if err != nil {
			tx.Rollback(ctx)
			log.Printf("read report evidence cleanup batch: %v", err)
			return
		}
		for _, item := range items {
			if item.fileID != nil {
				if err = worker.server.tombstoneOSSFileTx(ctx, tx, *item.fileID, "report_evidence_retention_expired"); err != nil {
					break
				}
			}
			if _, err = tx.Exec(ctx, `update report_evidence set status='deleted',deleted_at=now(),delete_attempts=delete_attempts+1,last_error='' where id=$1`, item.evidenceID); err != nil {
				break
			}
		}
		if err != nil {
			tx.Rollback(ctx)
			log.Printf("queue report evidence cleanup: %v", err)
			return
		}
		if err = tx.Commit(ctx); err != nil {
			log.Printf("commit report evidence cleanup: %v", err)
			return
		}
		if len(items) < maintenanceBatchSize {
			return
		}
	}
}
