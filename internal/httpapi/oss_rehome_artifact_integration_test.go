package httpapi

import (
	"bytes"
	"errors"
	"image"
	"image/png"
	"net/http"
	"path"
	"testing"
)

func TestGalleryRehomeKeepsTheRegisteredFileWhenItIsReadded(t *testing.T) {
	f := newTEST037Fixture(t)
	actorID := f.userIDs[f.editor]
	type fixtureImage struct {
		id    int64
		bytes []byte
	}
	makeImage := func(name string, width int) fixtureImage {
		t.Helper()
		var encoded bytes.Buffer
		if err := png.Encode(&encoded, image.NewRGBA(image.Rect(0, 0, width, 2))); err != nil {
			t.Fatal(err)
		}
		key := ossUserPrefix(f.cfg.Prefix, actorID) + "/" + name
		id, err := f.server.writeGeneratedOSSObject(f.ctx, key, name, "image/png", encoded.Bytes(), actorID, "test037-generated")
		if err != nil {
			t.Fatal(err)
		}
		return fixtureImage{id, encoded.Bytes()}
	}
	add := func(img fixtureImage) {
		t.Helper()
		if _, err := f.db.Exec(f.ctx, `insert into mod_gallery_images(mod_id,oss_file_id,created_by) values ($1,$2,$3)`, f.modID, img.id, actorID); err != nil {
			t.Fatal(err)
		}
	}
	registered := func(img fixtureImage) string {
		t.Helper()
		var key string
		if err := f.db.QueryRow(f.ctx, `select object_key from oss_files where id=$1 and status='active'`, img.id).Scan(&key); err != nil {
			t.Fatal(err)
		}
		f.store.mu.Lock()
		got := f.store.objects[key]
		f.store.mu.Unlock()
		if !bytes.Equal(got.data, img.bytes) {
			t.Fatalf("registered gallery image %d has different bytes", img.id)
		}
		return key
	}
	first, second := makeImage("first.png", 2), makeImage("second.png", 3)
	add(first)
	if err := f.server.rehomeModGalleryOSSObjects(f.ctx, f.modID); err != nil {
		t.Fatal(err)
	}
	initial := registered(first)

	if _, err := f.db.Exec(f.ctx, `delete from mod_gallery_images where mod_id=$1 and oss_file_id=$2`, f.modID, first.id); err != nil {
		t.Fatal(err)
	}
	add(second)
	add(first)
	for range 2 {
		if err := f.server.rehomeModGalleryOSSObjects(f.ctx, f.modID); err != nil {
			t.Fatal(err)
		}
	}
	NewOSSDeletionWorker(f.server.cfg, f.db).drain(f.ctx)
	if key := registered(first); key != initial {
		t.Errorf("re-adding the same registered image changed its destination from %q to %q", initial, key)
	}
	if registered(second) == initial {
		t.Fatal("different registered images share a destination")
	}
}

func TestReviewGalleryPreservesAndRestoresVerifiedReceipt(t *testing.T) {
	f := newTEST037Fixture(t)
	raw := []byte("owned gallery byte binding")
	ticket := f.ticket(t, f.editor, "/api/v1/users/me/oss/uploads/presign", "gallery.txt", "text/plain", "gallery-test", raw)
	f.put(t, ticket, raw)
	first := decodeTEST022Data[map[string]any](t, f.require(t, f.editor, http.MethodPost, "/api/v1/users/me/oss/uploads/complete", ticket.completion(), 201))
	sealed := first["objectKey"].(string)
	var id int64
	var publicID, category string
	if err := f.db.QueryRow(f.ctx, `select id,public_id,category from oss_files where object_key=$1`, sealed).Scan(&id, &publicID, &category); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.Exec(f.ctx, `insert into mod_gallery_images(mod_id,oss_file_id,created_by) values($1,$2,$3)`, f.modID, id, f.userIDs[f.editor]); err != nil {
		t.Fatal(err)
	}
	check := func() {
		t.Helper()
		if err := f.server.rehomeModGalleryOSSObjects(f.ctx, f.modID); err != nil {
			t.Fatal(err)
		}
		var exact bool
		if err := f.db.QueryRow(f.ctx, `select object_key=$2 and category=$3 and `+ossCommittedSourceHashProofSQL+` from oss_files file where id=$1`, id, sealed, category).Scan(&exact); err != nil || !exact {
			t.Fatalf("receipt no longer proves the gallery file: %v %v", exact, err)
		}
		f.require(t, f.editor, http.MethodPost, "/api/v1/users/me/oss/uploads/complete", ticket.completion(), 200)
	}
	check()
	// Simulate the old committed rehome with its source deletion already done.
	movedCategory := ossProjectTextCategory("mod", f.modCode, f.modCode, "gallery")
	moved := path.Join(ossObjectPrefix(f.cfg.Prefix, movedCategory), "by-file", publicID+".txt")
	f.store.mu.Lock()
	f.store.objects[moved] = f.store.objects[sealed]
	delete(f.store.objects, sealed)
	f.store.mu.Unlock()
	if _, err := f.db.Exec(f.ctx, `update oss_files set object_key=$2,category=$3 where id=$1`, id, moved, movedCategory); err != nil {
		t.Fatal(err)
	}
	check()
}

func TestReviewDeletedGalleryRequiresVerifiableHistoricalBytesAndIntents(t *testing.T) {
	f := newTEST037Fixture(t)
	worker := NewOSSDeletionWorker(f.server.cfg, f.db)
	type history struct {
		mode, original, sealed, moved, category string
		id                                      int64
	}
	var cases []history
	var expiring []string
	for _, mode := range []string{"gallery-first", "raw-first", "missing-intent", "changed-copy", "missing-copies"} {
		raw := []byte("P1 historical gallery " + mode)
		ticket := auditOSSByteOneMinuteTicket(t, f, mode+".txt", "text/plain", raw)
		f.put(t, ticket, raw)
		file := decodeTEST022Data[map[string]any](t, f.require(t, f.editor, http.MethodPost, "/api/v1/users/me/oss/uploads/complete", ticket.completion(), 201))
		p := history{mode: mode, original: ticket.ObjectKey, sealed: file["objectKey"].(string)}
		var publicID string
		if err := f.db.QueryRow(f.ctx, `select id,public_id,category from oss_files where object_key=$1`, p.sealed).Scan(&p.id, &publicID, &p.category); err != nil {
			t.Fatal(err)
		}
		category := ossProjectTextCategory("mod", f.modCode, f.modCode, "gallery")
		p.moved = path.Join(ossObjectPrefix(f.cfg.Prefix, category), "by-file", publicID+".txt")
		f.store.mu.Lock()
		artifact := f.store.objects[p.sealed]
		delete(f.store.objects, p.sealed)
		if mode == "changed-copy" {
			artifact.data = bytes.Repeat([]byte{'x'}, len(raw))
		}
		if mode != "missing-copies" {
			f.store.objects[p.moved] = artifact
		}
		f.store.mu.Unlock()
		tx, err := f.db.Begin(f.ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(f.ctx)
		if _, err = tx.Exec(f.ctx, `update oss_files set object_key=$2,category=$3 where id=$1`, p.id, p.moved, category); err != nil {
			t.Fatal(err)
		}
		if mode != "missing-intent" {
			if err = enqueueOSSObjectDeletionTx(f.ctx, tx, ossDeletionTarget{Bucket: f.cfg.Bucket, Endpoint: f.cfg.Endpoint, Region: f.cfg.Region, UseCName: true, ObjectKey: p.sealed, Reason: "mod-gallery-rehome"}); err != nil {
				t.Fatal(err)
			}
		}
		if err = f.server.tombstoneOSSFileTx(f.ctx, tx, p.id, "owner-delete"); err != nil {
			t.Fatal(err)
		}
		if err = tx.Commit(f.ctx); err != nil {
			t.Fatal(err)
		}
		cases = append(cases, p)
		expiring = append(expiring, p.original)
	}
	claim := func(key string) ossDeletionJob {
		t.Helper()
		job := ossDeletionJob{LockToken: "owned-" + randomCatalogPublicID(), ObjectKey: key}
		if err := f.db.QueryRow(f.ctx, `update oss_object_deletion_outbox set status='processing',attempts=attempts+1,
			locked_by=$2,locked_at=clock_timestamp() where object_key=$1 and status='pending'
			returning id,oss_file_id,raw_upload_binding_id::text,bucket,endpoint,region,use_cname,reason,attempts,max_attempts`,
			key, job.LockToken).Scan(&job.ID, &job.FileID, &job.RawUploadBindingID, &job.Bucket, &job.Endpoint, &job.Region, &job.UseCName, &job.Reason, &job.Attempts, &job.MaxAttempts); err != nil {
			t.Fatal(err)
		}
		return job
	}
	for _, p := range cases {
		if p.mode == "gallery-first" {
			job := claim(p.moved)
			if err := worker.deleteObject(f.ctx, job); err != nil {
				t.Fatal(err)
			}
			if err := worker.complete(f.ctx, job); err != nil {
				t.Fatal(err)
			}
		}
		// Deliberately exercise the early-claim guard while the real provider
		// grant is live. Every original stays present and no attempts are spent.
		job := claim(p.original)
		if err := worker.deleteObject(f.ctx, job); !errors.Is(err, errOSSRawDeletionDeferred) {
			t.Fatalf("%s early result %v", p.mode, err)
		}
		wantKey, wantHold := p.moved, "raw_terminal_proof_unknown"
		if p.mode == "gallery-first" || p.mode == "raw-first" {
			wantKey, wantHold = p.sealed, "raw_capability_live"
		}
		var held, unchanged bool
		if err := f.db.QueryRow(f.ctx, `select status='pending' and attempts=0 and raw_hold_reason=$2 from oss_object_deletion_outbox where id=$1`, job.ID, wantHold).Scan(&held); err != nil || !held {
			t.Fatalf("%s expected %s, got %v %v", p.mode, wantHold, held, err)
		}
		if err := f.db.QueryRow(f.ctx, `select object_key=$2 and status='deleted' and (object_key<>$3 or category=$4) from oss_files where id=$1`, p.id, wantKey, p.sealed, p.category).Scan(&unchanged); err != nil || !unchanged {
			t.Fatalf("%s tombstone %v %v", p.mode, unchanged, err)
		}
	}
	auditOSSByteAwaitRealCapabilityExpiry(t, f, expiring...)
	for _, p := range cases {
		valid := p.mode == "gallery-first" || p.mode == "raw-first"
		job := claim(p.original)
		err := worker.deleteObject(f.ctx, job)
		if valid {
			if err != nil {
				t.Fatalf("%s expired: %v", p.mode, err)
			}
			if err = worker.complete(f.ctx, job); err != nil {
				t.Fatal(err)
			}
		} else if !errors.Is(err, errOSSRawDeletionDeferred) {
			t.Fatalf("%s unproved result: %v", p.mode, err)
		}
		f.store.mu.Lock()
		_, exists := f.store.objects[p.original]
		f.store.mu.Unlock()
		if exists == valid {
			t.Fatalf("%s original present=%v, valid historical proof=%v", p.mode, exists, valid)
		}
	}
}
