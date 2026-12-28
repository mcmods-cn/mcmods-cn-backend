package httpapi

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"mcmods-cn-backend/internal/config"
)

func TestFavoriteExportExhaustedLeaseRecoveryIntegration(t *testing.T) {
	if os.Getenv("MCMODS_RUN_DB_INTEGRATION") != "1" {
		t.Skip("set MCMODS_RUN_DB_INTEGRATION=1 to verify export lease recovery against PostgreSQL")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cfg := config.Load()
	pool, userID := newPostgresUserFixture(t, ctx, "favorite-export-lease-owner")
	var collectionID int64
	const name = "Exhausted export lease"
	if err := pool.QueryRow(ctx, `insert into favorite_collections(user_id,name) values($1,$2) returning id`, userID, name).Scan(&collectionID); err != nil {
		t.Fatalf("create integration collection: %v", err)
	}
	var taskID string
	if err := pool.QueryRow(ctx, `insert into favorite_modpack_export_tasks(owner_user_id,collection_id,collection_public_id_snapshot,pack_name,pack_version_id,
		minecraft_version,loader_type,loader_version,status,attempt_count,lease_token,lease_expires_at)
		values($1,$2,(select public_id from favorite_collections where id=$2),$3,'1.0.0','1.21.1','fabric','0.16.14','processing',$4,'expired-test',now()-interval '1 minute')
		returning public_id`, userID, collectionID, name, favoriteExportMaxAttempts(cfg.FavoriteExport.MaxBuildAttempts)).Scan(&taskID); err != nil {
		t.Fatalf("create expired export task: %v", err)
	}
	worker := NewFavoriteModpackExportWorker(cfg, pool, nil)
	var resultFile int64
	if err := pool.QueryRow(ctx, `insert into oss_files(bucket,endpoint,region,object_key,source,status,scan_status)
		values('fixture','oss.example','region','tmp/late.mrpack','favorite_modpack_export','active','trusted_generated') returning id`).Scan(&resultFile); err != nil {
		t.Fatal(err)
	}
	if published, err := worker.finalizeFavoriteExportArtifact(ctx, taskID, "expired-test", resultFile, 100, "fixture", time.Now().Add(time.Hour)); published || err == nil {
		t.Fatalf("expired attempt published artifact %t, error %v", published, err)
	}
	cause := errors.New("fixture build failure")
	for _, attempt := range []int{1, favoriteExportMaxAttempts(cfg.FavoriteExport.MaxBuildAttempts)} {
		if _, err := pool.Exec(ctx, "update favorite_modpack_export_tasks set attempt_count=$2 where public_id=$1", taskID, attempt); err != nil {
			t.Fatal(err)
		}
		if err := worker.fail(ctx, taskID, "expired-test", "BUILD_FAILED", cause); !errors.Is(err, cause) {
			t.Fatalf("attempt %d cause = %v", attempt, err)
		}
		var stillOwned bool
		if err := pool.QueryRow(ctx, `select status='processing' and lease_token='expired-test' and result_file_id is null and not exists(
			select 1 from nats_outbox where payload#>>'{data,taskId}'=$1) from favorite_modpack_export_tasks where public_id=$1`, taskID).Scan(&stillOwned); err != nil || !stillOwned {
			t.Fatalf("expired attempt %d altered task/notification = %t, %v", attempt, !stillOwned, err)
		}
	}
	if err := worker.renewFavoriteExportLease(ctx, taskID, "expired-test", time.Minute); !errors.Is(err, errFavoriteExportLeaseLost) {
		t.Fatalf("expired heartbeat = %v", err)
	}
	if err := worker.failExhaustedLeases(ctx); err != nil {
		t.Fatalf("fail exhausted export lease: %v", err)
	}
	var status, code, detail string
	if err := pool.QueryRow(ctx, `select status,error_code,error_detail from favorite_modpack_export_tasks where public_id=$1`, taskID).Scan(&status, &code, &detail); err != nil {
		t.Fatalf("read recovered task: %v", err)
	}
	if status != "failed" || code != "WORKER_LEASE_EXHAUSTED" || detail != "export processing failed" {
		t.Fatalf("unexpected recovered task state: status=%q code=%q detail=%q", status, code, detail)
	}
	if _, err := pool.Exec(ctx, `update favorite_modpack_export_tasks set status='processing',lease_token='new-attempt',
		lease_expires_at=clock_timestamp()+interval '20 seconds' where public_id=$1`, taskID); err != nil {
		t.Fatal(err)
	}
	renewed := make(chan error, 1)
	_, stop := startDatabaseJobHeartbeat(ctx, 10*time.Millisecond, func(work context.Context) error {
		err := worker.renewFavoriteExportLease(work, taskID, "new-attempt", time.Minute)
		select {
		case renewed <- err:
		default:
		}
		return err
	})
	select {
	case err := <-renewed:
		stop()
		if err != nil {
			t.Fatalf("active heartbeat: %v", err)
		}
	case <-ctx.Done():
		stop()
		t.Fatal(ctx.Err())
	}
	var active bool
	if err := pool.QueryRow(ctx, `select lease_token='new-attempt' and lease_expires_at>clock_timestamp()+interval '25 seconds'
		from favorite_modpack_export_tasks where public_id=$1`, taskID).Scan(&active); err != nil || !active {
		t.Fatalf("active lease renewed = %t, error %v", active, err)
	}
	if err := worker.renewFavoriteExportLease(ctx, taskID, "expired-test", time.Hour); !errors.Is(err, errFavoriteExportLeaseLost) {
		t.Fatalf("old token renewed a new attempt: %v", err)
	}

}

func TestFavoriteExportLeaseDuringNotificationIntegration(t *testing.T) {
	if os.Getenv("MCMODS_RUN_DB_INTEGRATION") != "1" {
		t.Skip("requires an isolated PostgreSQL database")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	pool, userID := newPostgresUserFixture(t, ctx, "favorite-notification-lease")
	cfg := config.Load()
	worker := NewFavoriteModpackExportWorker(cfg, pool, nil)
	var collectionID string
	if err := pool.QueryRow(ctx, `insert into favorite_collections(user_id,name) values($1,'Notifications') returning public_id`, userID).Scan(&collectionID); err != nil {
		t.Fatal(err)
	}
	for _, terminal := range []string{"ready", "failed"} {
		t.Run(terminal, func(t *testing.T) {
			var taskID string
			var fileID int64
			if err := pool.QueryRow(ctx, `insert into oss_files(bucket,endpoint,region,object_key,source,status,scan_status)
				values('fixture','oss.example','region',$1,'favorite_modpack_export','active','trusted_generated') returning id`, terminal+".mrpack").Scan(&fileID); err != nil {
				t.Fatal(err)
			}
			blocker, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer blocker.Rollback(ctx)
			if _, err = blocker.Exec(ctx, "lock table nats_outbox in share mode"); err != nil {
				t.Fatal(err)
			}
			if err = pool.QueryRow(ctx, `insert into favorite_modpack_export_tasks(owner_user_id,collection_public_id_snapshot,pack_name,pack_version_id,
				minecraft_version,loader_type,loader_version,status,attempt_count,lease_token,lease_expires_at)
				values($1,$3,'pack','1','1.20.1','fabric','0.16','processing',$2,'holder',clock_timestamp()+interval '3 seconds') returning public_id`,
				userID, favoriteExportMaxAttempts(cfg.FavoriteExport.MaxBuildAttempts), collectionID).Scan(&taskID); err != nil {
				t.Fatal(err)
			}
			result := make(chan error, 1)
			go func() {
				if terminal == "ready" {
					_, err := worker.finalizeFavoriteExportArtifact(ctx, taskID, "holder", fileID, 10, "fixture", time.Now().Add(time.Hour))
					result <- err
				} else {
					result <- worker.fail(ctx, taskID, "holder", "BUILD_FAILED", errors.New("fixture build failure"))
				}
			}()
			var waitedWhileLive bool
			ticker := time.NewTicker(10 * time.Millisecond)
			defer ticker.Stop()
			for {
				var waiting, expired bool
				if err := pool.QueryRow(ctx, `select exists(select 1 from pg_stat_activity where datname=current_database() and $1=any(pg_blocking_pids(pid))),
					lease_expires_at<=clock_timestamp() from favorite_modpack_export_tasks where public_id=$2`, int64(blocker.Conn().PgConn().PID()), taskID).Scan(&waiting, &expired); err != nil {
					t.Fatal(err)
				}
				waitedWhileLive = waitedWhileLive || waiting && !expired
				if expired {
					break
				}
				select {
				case <-ticker.C:
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
			}
			if err := blocker.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			if !waitedWhileLive {
				t.Fatal("worker never reached the notification lock during its lease")
			}
			if err := <-result; !errors.Is(err, errFavoriteExportLeaseLost) {
				t.Fatalf("terminal write after notification lock = %v", err)
			}
			var unchanged bool
			if err := pool.QueryRow(ctx, `select status='processing' and result_file_id is null and not exists(
				select 1 from nats_outbox where payload#>>'{data,taskId}'=$1) from favorite_modpack_export_tasks where public_id=$1`, taskID).Scan(&unchanged); err != nil || !unchanged {
				t.Fatalf("expired worker changed task, artifact or notification: unchanged=%t error=%v", unchanged, err)
			}
		})
	}
}

func TestFavoriteExportOrphanRecoverySerializesWithPublication(t *testing.T) {
	if os.Getenv("MCMODS_RUN_DB_INTEGRATION") != "1" {
		t.Skip("requires an isolated PostgreSQL database")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	pool, ownerID := newPostgresUserFixture(t, ctx, "favorite-file-publication")
	worker := NewFavoriteModpackExportWorker(config.Load(), pool, nil)
	var fileID int64
	if err := pool.QueryRow(ctx, `insert into oss_files(sha256,stored_sha256,size_bytes,uploader_id,bucket,endpoint,region,object_key,source,status,scan_status,created_at)
		values(repeat('a',64),repeat('a',64),10,$1,'test','https://oss.example.test','test-region','old.mrpack','favorite_modpack_export','active','trusted_generated',now()-interval '2 days') returning id`, ownerID).Scan(&fileID); err != nil {
		t.Fatal(err)
	}
	var taskID string
	if err := pool.QueryRow(ctx, `insert into favorite_modpack_export_tasks(owner_user_id,collection_public_id_snapshot,pack_name,
		pack_version_id,minecraft_version,loader_type,loader_version,status,lease_token,lease_expires_at)
		values($1,'testcol01','Favorite fixture','1','1.20.1','fabric','0.16','processing','holder',now()+interval '10 minutes') returning public_id`, ownerID).Scan(&taskID); err != nil {
		t.Fatal(err)
	}
	blocker, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer blocker.Rollback(ctx)
	if _, err = blocker.Exec(ctx, "lock table nats_outbox in share mode"); err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() {
		_, err := worker.finalizeFavoriteExportArtifact(ctx, taskID, "holder", fileID, 10, strings.Repeat("a", 64), time.Now().Add(time.Hour))
		result <- err
	}()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		var waiting bool
		if err = pool.QueryRow(ctx, `select exists(select 1 from pg_stat_activity where datname=current_database()
			and $1=any(pg_blocking_pids(pid)))`, int64(blocker.Conn().PgConn().PID())).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			break
		}
		select {
		case err = <-result:
			t.Fatalf("completion returned before reaching the notification: %v", err)
		case <-ticker.C:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	if err = worker.recoverOrphanedArtifacts(ctx); err != nil {
		t.Fatal(err)
	}
	if err = blocker.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err = <-result; err != nil {
		t.Fatal(err)
	}
	var readyWithActiveArtifact bool
	if err = pool.QueryRow(ctx, `select task.status='ready' and file.status='active'
		from favorite_modpack_export_tasks task join oss_files file on file.id=task.result_file_id
		where task.public_id=$1`, taskID).Scan(&readyWithActiveArtifact); err != nil || !readyWithActiveArtifact {
		t.Errorf("published task with active generated artifact = %v, %v", readyWithActiveArtifact, err)
	}
	// A ready report must keep its artifact until expiry.
	if _, err = pool.Exec(ctx, "delete from oss_files where id=$1", fileID); err == nil {
		t.Fatal("ready report lost its artifact")
	}
	if _, err = pool.Exec(ctx, `update favorite_modpack_export_tasks set expires_at=now()-interval '1 second' where public_id=$1`, taskID); err != nil {
		t.Fatal(err)
	}
	if err = worker.expireCompleted(ctx); err != nil {
		t.Fatal(err)
	}
	var expiredAndNotified bool
	if err = pool.QueryRow(ctx, `select status='expired' and exists(select from oss_files where id=result_file_id and status='deleted') and exists(
		select 1 from nats_outbox where payload->>'templateKey'='modpack_export_expired' and payload#>>'{data,taskId}'=$1
	) from favorite_modpack_export_tasks where public_id=$1`, taskID).Scan(&expiredAndNotified); err != nil || !expiredAndNotified {
		t.Fatalf("history expired and notified after file removal = %v, %v", expiredAndNotified, err)
	}
}

func TestWave06ExportRecoveryDeadlinesIntegration(t *testing.T) {
	if os.Getenv("MCMODS_RUN_DB_INTEGRATION") != "1" {
		t.Skip("requires owned PostgreSQL")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	db, owner := newPostgresUserFixture(t, ctx, "wave06-expiry")
	cfg := config.Load()
	cfg.FavoriteExport.MaxBuildAttempts = 2
	worker := NewFavoriteModpackExportWorker(cfg, db, nil)
	var collection int64
	if err := db.QueryRow(ctx, `insert into favorite_collections(user_id,name) values($1,'Expiration') returning id`, owner).Scan(&collection); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, `insert into favorite_modpack_export_tasks(owner_user_id,collection_id,collection_public_id_snapshot,pack_name,pack_version_id,
 minecraft_version,loader_type,loader_version,status,attempt_count,lease_expires_at)
 select $1,id,public_id,'Recovery','1','1.21.1','fabric','1','pending',attempts,now()+delta
 from favorite_collections cross join (values(2,interval '-1 minute'),(3,interval '1 hour'),(1,interval '-1 minute')) v(attempts,delta) where id=$2`, owner, collection); err != nil {
		t.Fatal(err)
	}
	var second int64
	if err := db.QueryRow(ctx, `insert into users(username,email,password_hash,status)values('wave06_other','wave06_other@example.invalid','x','active') returning id`).Scan(&second); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, `insert into favorite_modpack_export_previews(owner_user_id,collection_public_id_snapshot,minecraft_version,loader_type,loader_version,preview_snapshot,content_hash,created_at,expires_at)
 select uid,'abc123def','1.21.1','fabric','1','{}',repeat('a',64),now()-interval '1 day',now()+delta
 from (values($1::bigint,interval '-2 hours'),($2::bigint,interval '-1 hour'),($2::bigint,interval '1 hour')) v(uid,delta)`, owner, second); err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	var locked int64
	if err = tx.QueryRow(ctx, `select id from favorite_modpack_export_previews where owner_user_id=$1 for update`, owner).Scan(&locked); err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		if err = worker.expirePreviews(ctx); err != nil {
			t.Fatal(err)
		}
		if err = worker.failExhaustedLeases(ctx); err != nil {
			t.Fatal(err)
		}
		var failed, pending, notices, expired, live int
		if err = db.QueryRow(ctx, `select
 (select count(*) from favorite_modpack_export_tasks where status='failed' and attempt_count=2),
 (select count(*) from favorite_modpack_export_tasks where status='pending'),
 (select count(*) from nats_outbox where payload->>'templateKey'='modpack_export_failed'),
 (select count(*) from favorite_modpack_export_previews where expires_at<=now()),
 (select count(*) from favorite_modpack_export_previews where expires_at>now())`).Scan(&failed, &pending, &notices, &expired, &live); err != nil || failed != 1 || pending != 2 || notices != 1 || expired != 1-i || live != 1 {
			t.Fatalf("pass=%d failed/pending/events/expired/live=%d/%d/%d/%d/%d err=%v", i, failed, pending, notices, expired, live, err)
		}
		if i == 0 {
			if err = markFavoriteModpackExportPreviewConsumed(ctx, tx, locked); !errors.Is(err, errFavoriteModpackExportPreviewExpired) {
				t.Fatalf("expired consumption %v", err)
			}
			if err = tx.Rollback(ctx); err != nil {
				t.Fatal(err)
			}
		}
	}
}
