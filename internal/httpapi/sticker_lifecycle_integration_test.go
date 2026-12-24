package httpapi

import (
	"context"
	"testing"
	"time"
)

func TestStickerImageTombstoneRequiresNoRemainingOwner(t *testing.T) {
	db := openOSSDeletionStateTestDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	tx, err := db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err = tx.Exec(ctx, `insert into oss_files(id,public_id,uploader_id,source,bucket,endpoint,region,object_key,status)
 values(10,'f00000010',7001,'sticker_derived','bucket','https://oss-cn-test.aliyuncs.com','cn-test','stickers/derived/test.png','active');
 insert into sticker_packs(id,code) values(50,'owned_sticker_pack');
 insert into stickers(id,pack_id,code,image_file_id,mime_type,width,height,file_size,checksum)
 values(20,50,'owned_image',10,'image/png',1,1,1,'synthetic-owned')`); err != nil {
		t.Fatal(err)
	}
	server := &Server{db: db}
	if err = server.tombstoneUnreferencedStickerFileTx(ctx, tx, 10, "still_owned"); err != nil {
		t.Fatal(err)
	}
	assertStickerFileLifecycleState(t, ctx, tx, "active", 0)

	if _, err = tx.Exec(ctx, `delete from stickers where id=20`); err != nil {
		t.Fatal(err)
	}
	if err = server.tombstoneUnreferencedStickerFileTx(ctx, tx, 10, "sticker_replaced"); err != nil {
		t.Fatal(err)
	}
	assertStickerFileLifecycleState(t, ctx, tx, "deleted", 1)
	beforeReplay := accessFixtureBusinessRows(t, ctx, tx, "oss_files", "stickers", "log_shares", "oss_object_deletion_outbox", "oss_upload_byte_bindings")
	if err = server.tombstoneUnreferencedStickerFileTx(ctx, tx, 10, "sticker_replaced_retry"); err != nil {
		t.Fatal(err)
	}
	assertStickerFileLifecycleState(t, ctx, tx, "deleted", 1)
	if after := accessFixtureBusinessRows(t, ctx, tx, "oss_files", "stickers", "log_shares", "oss_object_deletion_outbox", "oss_upload_byte_bindings"); after != beforeReplay {
		t.Fatal("replayed sticker tombstone changed business or deletion rows")
	}
}

func assertStickerFileLifecycleState(t *testing.T, ctx context.Context, queryer stickerReferenceQueryer, wantStatus string, wantOutbox int) {
	t.Helper()
	var status string
	var outbox int
	if err := queryer.QueryRow(ctx, `select status from oss_files where id=10`).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if err := queryer.QueryRow(ctx, `select count(*) from oss_object_deletion_outbox`).Scan(&outbox); err != nil {
		t.Fatal(err)
	}
	if status != wantStatus || outbox != wantOutbox {
		t.Fatalf("status/outbox = %s/%d, want %s/%d", status, outbox, wantStatus, wantOutbox)
	}
}
