package httpapi

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestWaveConvertedTerminalRolesIntegration(t *testing.T) {
	f := newTEST037Fixture(t)
	id, old, original, source, stored := auditOSSByteLegacyFile(t, f, true, true)
	entry := OSSByteMaintenanceEntry{ActionID: newExportID(), Operation: "promote", FilePublicID: id, OriginalSourceKey: original, ExpectedDisplayEndpoint: f.cfg.displayEndpoint(), ExpectedSourceSHA: sha256Hex(source), ExpectedStoredSHA: sha256Hex(stored), ExpectedSourceSize: int64(len(source)), ExpectedStoredSize: int64(len(stored))}
	cfg := f.db.Config()
	cfg.MaxConns, cfg.MinConns = 3, 1
	pool, err := pgxpool.NewWithConfig(f.ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if got := auditOSSByteMaintenanceRun(t, f, pool, auditOSSByteMaintenancePlan(t, f, entry), true); got.Status != "PROMOTED" {
		t.Fatal(got)
	}
	tx, err := f.db.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(f.ctx)
	var fileID int64
	if err = tx.QueryRow(f.ctx, `update oss_files set status='deleted' where public_id=$1 returning id`, id).Scan(&fileID); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(f.ctx, `update oss_upload_capabilities set first_issued_at=now()-interval '4 days',last_issued_at=now()-interval '4 days',max_expires_at=now()-interval '1 hour' where object_key=any($1)`, []string{old, original}); err != nil {
		t.Fatal(err)
	}
	if err = queueDeletedOSSByteBindingSourcesTx(f.ctx, tx, fileID); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(f.ctx); err != nil {
		t.Fatal(err)
	}
	worker := NewOSSDeletionWorker(f.server.cfg, f.db)
	worker.drain(f.ctx)
	for _, key := range []string{old, original} {
		var done, legacy bool
		if err = f.db.QueryRow(f.ctx, `select outcome='removed' and deleted_at is not null, legacy_source_binding_id is not null from oss_object_deletion_outbox where object_key=$1`, key).Scan(&done, &legacy); err != nil || !done || legacy != (key == original) {
			t.Fatalf("proof %v legacy %v error %v", done, legacy, err)
		}
		f.store.mu.Lock()
		_, exists := f.store.objects[key]
		f.store.mu.Unlock()
		if exists {
			t.Fatal("wrong hash used for promoted bytes")
		}
	}
}

func TestWaveMissingOwnerHoldIntegration(t *testing.T) {
	f := newTEST037Fixture(t)
	raw := []byte("orphan owner")
	tk := f.ticket(t, f.editor, waveSign, "owner.zip", "application/octet-stream", "owned", raw)
	f.put(t, tk, raw)
	file := decodeTEST022Data[map[string]any](t, f.require(t, f.editor, "POST", waveComplete, tk.completion(), 201))
	f.require(t, f.editor, "DELETE", "/api/v1/users/me/files", map[string]any{"objectKey": tk.ObjectKey}, 200)
	if _, err := f.db.Exec(f.ctx, `update oss_files set uploader_id=null where public_id=$1`, file["id"]); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.Exec(f.ctx, `update oss_object_deletion_outbox set next_attempt_at=now() where object_key=$1`, tk.ObjectKey); err != nil {
		t.Fatal(err)
	}
	NewOSSDeletionWorker(f.server.cfg, f.db).drain(f.ctx)
	var held bool
	if err := f.db.QueryRow(f.ctx, `select attempts=0 and status='pending' and raw_hold_reason='raw_owner_missing' and deleted_at is null from oss_object_deletion_outbox where object_key=$1`, tk.ObjectKey).Scan(&held); err != nil || !held {
		t.Fatal("owner hold", err)
	}
	report, err := InspectOSSRawRetirements(f.ctx, f.db, []string{file["id"].(string)})
	if err != nil || report.Counts["HOLD_OWNER_MISSING"] != 1 {
		t.Fatal(err, report)
	}
}

func TestWaveConcurrentActionIntegration(t *testing.T) {
	f := newTEST037Fixture(t)
	id, key, _, source, stored := auditOSSByteLegacyFile(t, f, false)
	entry := OSSByteMaintenanceEntry{ActionID: newExportID(), Operation: "promote", FilePublicID: id, ExpectedDisplayEndpoint: f.cfg.displayEndpoint(), ExpectedSourceSHA: sha256Hex(source), ExpectedStoredSHA: sha256Hex(stored), ExpectedSourceSize: int64(len(source)), ExpectedStoredSize: int64(len(stored))}
	cfg := f.db.Config()
	cfg.MaxConns, cfg.MinConns = 3, 1
	pool, err := pgxpool.NewWithConfig(f.ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	run := ossMaintenanceRun{s: &Server{db: pool}, plan: auditOSSByteMaintenancePlan(t, f, entry), opts: OSSByteMaintenanceOptions{Apply: true, BackupReference: "test snapshot"}, hasJournal: true}
	file, err := run.loadFile(f.ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	type result struct {
		token string
		err   error
	}
	start := make(chan struct{})
	out := make(chan result, 2)
	for _, target := range []string{key, key + ".other"} {
		go func() {
			<-start
			token, e := run.claimAction(f.ctx, f.cfg, entry, file, target, target, "preparing")
			out <- result{token, e}
		}()
	}
	close(start)
	a, b := <-out, <-out
	if a.err != nil {
		a, b = b, a
	}
	if a.err != nil || !errors.Is(b.err, errOSSMaintenanceConflict) {
		t.Fatalf("claim results %v %v", a.err, b.err)
	}
	var live string
	if err = f.db.QueryRow(f.ctx, `select run_token from oss_upload_maintenance_actions where id=$1::uuid`, entry.ActionID).Scan(&live); err != nil || live == "" || live != a.token {
		t.Fatal("lease replaced", err)
	}
}

func TestWaveCandidateProgressIntegration(t *testing.T) {
	f := newTEST037Fixture(t)
	raw := []byte("isolate conflict")
	tk := f.ticket(t, f.editor, waveSign, "held.zip", "application/octet-stream", "owned", raw)
	var attempts []*ossUploadByteBinding
	for i := range 2 {
		b := &ossUploadByteBinding{cfg: f.cfg, ID: newExportID(), Token: newExportID(), UploadKey: tk.ObjectKey}
		b.SourceKey = path.Join(path.Dir(tk.ObjectKey), ossSealedUploadComponent, b.ID, path.Base(tk.ObjectKey))
		b.StoredKey = b.SourceKey
		req := ossCompleteUploadRequest{Source: "owned", OriginalName: "held.zip", Category: "user", SHA256: sha256Hex(raw)}
		if err := f.server.persistOSSByteBindingPreparation(f.ctx, b, req, f.userIDs[f.editor], int64(len(raw))); err != nil {
			t.Fatal(err)
		}
		if _, err := f.db.Exec(f.ctx, `update oss_upload_byte_bindings set lease_expires_at=now()-make_interval(hours=>$2) where id=$1::uuid`, b.ID, 2-i); err != nil {
			t.Fatal(err)
		}
		attempts = append(attempts, b)
	}
	if _, err := f.db.Exec(f.ctx, `insert into oss_files(bucket,endpoint,region,object_key,category,source,original_name,content_type,size_bytes,sha256,uploader_id,status,scan_status) values($1,$2,$3,$4,'user','owned','held.zip','application/octet-stream',$5,$6,$7,'active','pending')`, f.cfg.Bucket, f.cfg.Endpoint, f.cfg.Region, attempts[0].SourceKey, len(raw), sha256Hex(raw), f.userIDs[f.editor]); err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		more, err := f.server.recoverOSSByteBindingAttempt(f.ctx)
		if !more || (err != nil) != (i == 0) {
			t.Fatalf("recover %d %t %v", i, more, err)
		}
	}
	var isolated bool
	if err := f.db.QueryRow(f.ctx, `select reconcile_hold='live_reference' and lease_expires_at>now() and not exists(select from oss_object_deletion_outbox where object_key=$2) and exists(select from oss_object_deletion_outbox where object_key=$3) from oss_upload_byte_bindings where id=$1::uuid`, attempts[0].ID, attempts[0].SourceKey, attempts[1].SourceKey).Scan(&isolated); err != nil || !isolated {
		t.Fatal("conflict blocked others", err)
	}
}

func TestWaveReferenceBatchAndAdoptionIntegration(t *testing.T) {
	f := newTEST037Fixture(t)
	id, key, _, _, _ := auditOSSByteLegacyFile(t, f, false)
	other, otherKey, _, _, _ := auditOSSByteLegacyFile(t, f, true)
	if _, err := f.db.Exec(f.ctx, `create table public.wave_refs(before_text text, after_json jsonb)`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.Exec(f.ctx, `insert into wave_refs values ('unrelated',jsonb_build_array($1::text))`, otherKey); err != nil {
		t.Fatal(err)
	}
	var a, b int64
	if err := f.db.QueryRow(f.ctx, `select a.id,b.id from oss_files a,oss_files b where a.public_id=$1 and b.public_id=$2`, id, other).Scan(&a, &b); err != nil {
		t.Fatal(err)
	}
	plan := auditOSSByteMaintenancePlan(t, f, OSSByteMaintenanceEntry{ActionID: newExportID(), Operation: "promote", FilePublicID: id})
	plan.MaxFiles = 2
	plan.Entries = append(plan.Entries, OSSByteMaintenanceEntry{ActionID: newExportID(), Operation: "promote", FilePublicID: other})
	run := ossMaintenanceRun{s: f.server, plan: plan, hasJournal: true}
	if err := run.loadReferenceBatch(f.ctx); err != nil {
		t.Fatal(err)
	}
	first, second := run.preflight[ossReferenceTarget{a, key, true}], run.preflight[ossReferenceTarget{b, otherKey, true}]
	if !first.Complete || first.Rows != 0 || !second.Complete || second.Rows != 1 {
		t.Fatal("per-target references", first, second)
	}
	run.plan.MaxReferenceCols = 1
	if err := run.loadReferenceBatch(f.ctx); err != nil || run.preflight[ossReferenceTarget{a, key, true}].Complete {
		t.Fatal("incomplete reference inventory accepted", err)
	}
	if _, err := f.db.Exec(f.ctx, `insert into oss_object_deletion_outbox(bucket,endpoint,region,object_key,reason)
  values($1,$2,$3,$4,'generated-candidate'),($1,$2,$3,$5,'other')`, f.cfg.Bucket, f.cfg.Endpoint, f.cfg.Region, key, otherKey); err != nil {
		t.Fatal(err)
	}
	NewOSSDeletionWorker(f.server.cfg, f.db).drain(f.ctx)
	var correct bool
	if err := f.db.QueryRow(f.ctx, `select count(*)=2 and bool_and(deleted_at is null and case when object_key=$1 then status='completed' and outcome='adopted' else status='pending' and outcome='live_reference' and attempts=0 end) from oss_object_deletion_outbox where object_key=any($2)`, key, []string{key, otherKey}).Scan(&correct); err != nil || !correct {
		t.Fatal("skip was counted as physical deletion", err)
	}
}

func TestWaveFrozenWritesReleasedBeforeDeleteIntegration(t *testing.T) {
	f, tk, _, plan := auditOSSByteRawFixture(t)
	f.cfg = f.server.ossConfigFromSettings(f.ctx)
	if _, err := f.db.Exec(f.ctx, `update oss_upload_capabilities set first_issued_at=now()-interval '4 days',last_issued_at=now()-interval '4 days',max_expires_at=now()-interval '2 hours' where object_key=$1`, tk.ObjectKey); err != nil {
		t.Fatal(err)
	}
	run := ossMaintenanceRun{s: f.server, plan: plan, opts: OSSByteMaintenanceOptions{Apply: true, BackupReference: "snapshot"}, hasJournal: true}
	e := plan.Entries[0]
	file, proof, err := run.loadRawProof(f.ctx, e, f.cfg)
	if err != nil {
		t.Fatal(err)
	}
	token, err := run.claimAction(f.ctx, f.cfg, e, file, proof.Key, proof.SourceKey, "processing")
	if err != nil {
		t.Fatal(err)
	}
	checked := make(chan error, 1)
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "DELETE" {
			ctx, cancel := context.WithTimeout(f.ctx, 2*time.Second)
			defer cancel()
			check := func() error {
				tx, err := f.db.Begin(ctx)
				if err != nil {
					return err
				}
				defer tx.Rollback(ctx)
				if _, err = tx.Exec(ctx, `lock table oss_files in row exclusive mode nowait`); err != nil {
					return err
				}
				var key string
				return tx.QueryRow(ctx, `select object_key from oss_raw_retirements where action_id=$1::uuid and object_key=$2 and removed_at is null`, e.ActionID, tk.ObjectKey).Scan(&key)
			}
			select {
			case checked <- check():
			default:
			}
		}
		f.provider.Config.Handler.ServeHTTP(w, r)
	}))
	defer provider.Close()
	if err = run.executeRawCleanup(f.ctx, e, token, file, proof, f.cfg, newOSSClient(f.cfg, provider.URL, true)); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-checked:
		if err != nil {
			t.Fatalf("writes still frozen or retirement not durable: %v", err)
		}
	default:
		t.Fatal("expected actual provider DELETE")
	}
	var proven bool
	if err = f.db.QueryRow(f.ctx, `select removed_at is not null from oss_raw_retirements where action_id=$1::uuid`, e.ActionID).Scan(&proven); err != nil || !proven {
		t.Fatal("absence not recorded", err)
	}
}
