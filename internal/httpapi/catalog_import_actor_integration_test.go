package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// Use the trusted in-process caller and a real committed source receipt. The
// system actor never signs in, receives a session, or borrows an editor's file.
func TestCatalogImportAutobotIntegration(t *testing.T) {
	f := newTEST037Fixture(t)
	actor, err := f.server.automationActor(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.db.Exec(f.ctx, `insert into mod_identifiers(mod_id,identifier,is_primary) values($1,'example',true)`, f.modID); err != nil {
		t.Fatal(err)
	}
	var version string
	if err = f.db.QueryRow(f.ctx, `insert into mod_content_versions(mod_id,label,minecraft_versions,loaders,status,created_by,updated_by)
		values($1,'Autobot test',array['1.20.1'],array['forge'],'active',$2,$2) returning public_id`, f.modID, actor.Subject).Scan(&version); err != nil {
		t.Fatal(err)
	}
	count := func(t *testing.T, query string, args ...any) int {
		t.Helper()
		var n int
		if err := f.db.QueryRow(f.ctx, query, args...).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	cfg := f.server.ossConfigFromSettings(f.ctx)
	category, ownerPath := ossModExportUploadCategories(f.modCode, actor.Subject)
	create := func(t *testing.T, want int) string {
		t.Helper()
		data := auditFixGRZip(t, nil)
		digest := sha256Hex(data)
		rawKey, attempt := buildOSSObjectKeyForFile(ossRoleRoot(cfg, "raw"), ownerPath, "test.zip"), newExportID()
		key := ossSealedKey(cfg, rawKey, attempt)
		var id int64
		var file string
		if err := f.db.QueryRow(f.ctx, `insert into oss_files(api_endpoint,use_cname,source_hash_verified,stored_sha256,bucket,endpoint,region,
  object_key,category,source,original_name,source_original_name,content_type,size_bytes,source_size_bytes,sha256,uploader_id,status,scan_status)
  values($1,true,true,$2,$3,$4,$5,$6,$7,'mcmods_exporter','test.zip','test.zip','application/zip',$8,$8,$2,$9,'active','clean')
  returning id,public_id`, cfg.Endpoint, digest, cfg.Bucket, cfg.displayEndpoint(), cfg.Region, key, category, len(data), actor.Subject).Scan(&id, &file); err != nil {
			t.Fatal(err)
		}
		seedTestUploadReceipt(t, f.ctx, f.db, id, rawKey, attempt)
		f.store.mu.Lock()
		f.store.objects[key] = test036Object{data: data, hash: digest, contentType: "application/zip"}
		f.store.mu.Unlock()
		body, err := json.Marshal(createModExportJobRequest{OSSFileID: file, TargetVersionPublicID: version})
		if err != nil {
			t.Fatal(err)
		}
		ctx := context.WithValue(f.ctx, claimsContextKey, actor)
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/v1/mods/test013-mod/export-imports", bytes.NewReader(body))
		req.SetPathValue("siteId", "test013-mod")
		rr := httptest.NewRecorder()
		f.server.createModExportJob(rr, req)
		if rr.Code != want {
			t.Fatalf("enqueue status %d, want %d", rr.Code, want)
		}
		if want != http.StatusAccepted {
			if count(t, "select count(*) from catalog_import_packages where archive_file_id=$1", id) != 0 {
				t.Fatal("rejected actor left a package")
			}
			return ""
		}
		return decodeTEST022Data[modExportJobResponse](t, rr.Body.Bytes()).ID
	}
	run := func(t *testing.T, id string) {
		t.Helper()
		if err := f.server.importModExportJob(f.ctx, id); err != nil {
			t.Fatal("import worker failed")
		}
	}
	exec := func(t *testing.T, sql string, args ...any) {
		t.Helper()
		if tag, err := f.db.Exec(f.ctx, sql, args...); err != nil || tag.RowsAffected() != 1 {
			t.Fatalf("actor change %d: %v", tag.RowsAffected(), err)
		}
	}
	job := create(t, 202)
	run(t, job)
	if count(t, `select count(*) from catalog_import_jobs j join catalog_import_revisions r on r.job_id=j.id
 where j.id=$1 and j.created_by=$2 and j.status='ready' and j.current_stage='complete' and j.progress=100 and r.is_active`, job, actor.Subject) != 1 {
		t.Fatal("missing completed and published autobot job")
	}
	for _, change := range []string{"disabled", "deleted", "banned", "other_system", "login_enabled", "wrong_email", "permission_revoked", "scoped_deny"} {
		t.Run(change, func(t *testing.T) {
			queued := create(t, 202)
			var undo func()
			switch change {
			case "banned", "scoped_deny":
				code := "account.banned"
				if change == "scoped_deny" {
					code = "project.edit." + f.modCode
				}
				grantTEST044Permissions(t, f.ctx, f.db, actor.Subject, code)
				if change == "scoped_deny" {
					exec(t, "update user_permissions set allow=false where user_id=$1 and permission_id=(select id from permissions where code=$2)", actor.Subject, code)
				}
				undo = func() {
					exec(t, "delete from user_permissions where user_id=$1 and permission_id=(select id from permissions where code=$2)", actor.Subject, code)
				}
			case "permission_revoked":
				const update = "update user_permissions set allow=$2 where user_id=$1 and permission_id=(select id from permissions where code='project.edit')"
				exec(t, update, actor.Subject, false)
				undo = func() { exec(t, update, actor.Subject, true) }
			case "other_system":
				exec(t, "update users set username='other-automation' where id=$1", actor.Subject)
				undo = func() { exec(t, "update users set username=$2 where id=$1", actor.Subject, actor.Username) }
			case "login_enabled":
				exec(t, "update users set password_hash='invalid-fixture' where id=$1", actor.Subject)
				undo = func() { exec(t, "update users set password_hash='password-login-disabled' where id=$1", actor.Subject) }
			case "wrong_email":
				exec(t, "update users set email='other@example.invalid' where id=$1", actor.Subject)
				undo = func() { exec(t, "update users set email=$2 where id=$1", actor.Subject, actor.Email) }
			default:
				exec(t, "update users set status=$2 where id=$1", actor.Subject, change)
				undo = func() { exec(t, "update users set status='system' where id=$1", actor.Subject) }
			}
			defer undo()
			create(t, 403) // stale claims cannot enqueue
			run(t, queued)
			if count(t, `select count(*) from catalog_import_jobs where id=$1 and status='cancelled' and error_code like 'creator%reupload_required'`, queued) != 1 {
				t.Fatal("queued job survived actor change")
			}
			if count(t, `select count(*) from catalog_import_revisions where job_id=$1`, queued) != 0 {
				t.Fatal("cancelled job created revisions")
			}
		})
	}
}
