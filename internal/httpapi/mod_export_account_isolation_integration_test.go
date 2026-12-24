package httpapi

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"mcmods-cn-backend/internal/config"
	"mcmods-cn-backend/internal/database"
)

func TestModExportUploadRecoverySourcesCarryAuthenticatedOwner(t *testing.T) {
	base := ossModImportCategory("example-project", "mcmods-exporter", "packages")
	firstCategory, first := ossModExportUploadCategories("example-project", 41)
	secondCategory, second := ossModExportUploadCategories("example-project", 42)
	if firstCategory != base || secondCategory != base || first == second || !strings.HasSuffix(first, "/owners/41") || !strings.HasSuffix(second, "/owners/42") {
		t.Fatalf("owner-scoped object categories are not isolated: first=%q second=%q", first, second)
	}

	ossSource, err := os.ReadFile("oss_handlers.go")
	if err != nil {
		t.Fatal(err)
	}
	handlerSource, err := os.ReadFile("mod_export_handlers.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(goFunctionBody(t, string(ossSource), "completeOSSDirectUploadWithScope"), "normalizeUploadCompletion(") {
		t.Fatal("completion bypassed authenticated normalization")
	}
	for _, entry := range []struct{ name, source string }{
		{"createOSSDirectUploadWithScope", string(ossSource)},
		{"normalizeUploadCompletion", string(ossSource)},
		{"resumeModExportUpload", string(handlerSource)},
	} {
		if !strings.Contains(goFunctionBody(t, entry.source, entry.name), "ossModExportUploadCategories") {
			t.Fatalf("%s does not use the common exporter upload category", entry.name)
		}
	}
	if !strings.Contains(string(handlerSource), "job.created_by=$3") ||
		!strings.Contains(string(handlerSource), "modExportJobByIDForCreator") {
		t.Fatal("job recovery does not enforce the authenticated creator")
	}
}

func TestModExportRecoveryIsIsolatedAcrossTwoAccountsIntegration(t *testing.T) {
	if os.Getenv("MCMODS_RUN_DB_INTEGRATION") != "1" {
		t.Skip("set MCMODS_RUN_DB_INTEGRATION=1 to verify dual-account Mod export recovery")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	poolConfig, err := pgxpool.ParseConfig(config.Load().DB.ConnString())
	if err != nil {
		t.Fatal(err)
	}
	poolConfig.MaxConns = 1
	poolConfig.MinConns = 1
	pool, err := pgxpool.NewWithConfig(ctx, poolConfig)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err = database.InstallEphemeralSchema(ctx, pool); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if dropErr := database.DropEphemeralSchema(context.Background(), pool); dropErr != nil {
			t.Errorf("drop ephemeral schema: %v", dropErr)
		}
	}()

	nonce := strconv.FormatInt(time.Now().UnixNano(), 36)
	var firstUserID, secondUserID int64
	for index, target := range []*int64{&firstUserID, &secondUserID} {
		if err = pool.QueryRow(ctx, `insert into users(username,email,password_hash,email_verified)
			values($1,$2,'test-only',true) returning id`,
			fmt.Sprintf("export_recovery_%d_%s", index, nonce),
			fmt.Sprintf("%d-%s@export-recovery.invalid", index, nonce)).Scan(target); err != nil {
			t.Fatal(err)
		}
	}
	var modID, versionID int64
	if err = pool.QueryRow(ctx, `insert into mods(project_code,slug,primary_name,review_status,submitted_by)
		values($1,$2,'Export recovery isolation','approved',$3) returning id`,
		randomCatalogPublicID(), "export-recovery-"+nonce, firstUserID).Scan(&modID); err != nil {
		t.Fatal(err)
	}
	var versionPublicID string
	if err = pool.QueryRow(ctx, `insert into mod_content_versions(mod_id,label,status,created_by,updated_by)
		values($1,'Recovery','active',$2,$2) returning id,public_id`, modID, firstUserID).
		Scan(&versionID, &versionPublicID); err != nil {
		t.Fatal(err)
	}

	server := &Server{db: pool}
	newJob := func(ownerID int64, sequence int) string {
		t.Helper()
		packageID, jobID := newExportID(), newExportID()
		digest := fmt.Sprintf("%064x", sequence)
		var fileID int64
		if insertErr := pool.QueryRow(ctx, `insert into oss_files(object_key,original_name,sha256,uploader_id,source,category)
			values($1,'recovery.zip',$2,$3,'mcmods_exporter',$4) returning id`,
			ossOwnerObjectCategory("tests/export-recovery", ownerID)+"/recovery.zip", digest, ownerID, "tests/export-recovery").Scan(&fileID); insertErr != nil {
			t.Fatal(insertErr)
		}
		if _, insertErr := pool.Exec(ctx, `insert into catalog_import_packages(
			id,sha256,archive_file_id,archive_name,schema_version,exporter_version,minecraft_version,loader,manifest,profile,uploaded_by)
			values($1,$2,$3,'recovery.zip','mcmods-export/v1','test','1.21.1','unknown','{}','all',$4)`, packageID, digest, fileID, ownerID); insertErr != nil {
			t.Fatal(insertErr)
		}
		if _, insertErr := pool.Exec(ctx, `insert into catalog_import_jobs(
			id,mod_id,package_id,target_version_id,importer_version,status,current_stage,created_by)
			values($1,$2,$3,$4,$5,'queued','recovery',$6)`,
			jobID, modID, packageID, versionID, modExportImporterVersion, ownerID); insertErr != nil {
			t.Fatal(insertErr)
		}
		return jobID
	}

	firstJobID := newJob(firstUserID, 1)
	if _, err = server.modExportJobByIDForCreator(ctx, firstJobID, modID, firstUserID); err != nil {
		t.Fatalf("owner could not recover their job: %v", err)
	}
	if _, err = server.modExportJobByIDForCreator(ctx, firstJobID, modID, secondUserID); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("second account recovered the first account's job: %v", err)
	}
	if activeID, activeErr := server.activeModExportJobID(ctx, modID, versionPublicID, firstUserID); activeErr != nil || activeID != firstJobID {
		t.Fatalf("first account active recovery = %q, %v; want %q", activeID, activeErr, firstJobID)
	}
	if activeID, activeErr := server.activeModExportJobID(ctx, modID, versionPublicID, secondUserID); !errors.Is(activeErr, pgx.ErrNoRows) || activeID != "" {
		t.Fatalf("second account discovered the first account's active job: %q, %v", activeID, activeErr)
	}

	secondJobID := newJob(secondUserID, 2)
	if activeID, activeErr := server.activeModExportJobID(ctx, modID, versionPublicID, secondUserID); activeErr != nil || activeID != secondJobID {
		t.Fatalf("second account did not recover its own job: %q, %v; want %q", activeID, activeErr, secondJobID)
	}
}

func TestModExportRecoveryUsesUploadSourceAcrossManifestProfiles(t *testing.T) {
	f := newAuditFixGRFixture(t)
	path := "/api/v1/mods/audit-gr-" + f.modCode + "/export-imports/active?targetVersionId=" + f.versionPublic
	activeJob := func() *modExportJobResponse {
		t.Helper()
		raw := f.require(t, f.editor, "GET", path, nil, 200)
		return decodeTEST022Data[struct{ Job *modExportJobResponse }](t, raw).Job
	}
	icon := auditImportEmbeddedJob(t, f)
	page := decodeTEST022Data[struct{ Jobs []modExportJobResponse }](t, f.require(t, f.editor, "GET", path, nil, 200))
	if len(page.Jobs) != 1 || page.Jobs[0].Source != "iconrenderer" || page.Jobs[0].ID != icon.ID {
		t.Fatal("missing icon job in recovery list")
	}
	if got := activeJob(); got != nil {
		t.Fatal("icon renderer job appeared as a ZIP import")
	}
	job := f.job(t, f.upload(t, auditFixGRZip(t, nil)))
	token, err := f.server.claimModExportJob(f.ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}

	// Staging replaces the upload-time profile with the one read from manifest.json.
	err = f.server.startCatalogImportStaging(f.ctx, job.ID, token, catalogImportMetadata{
		SchemaVersion: modExportSchemaVersion, MinecraftVersion: "1.20.1", ExporterVersion: "test", Loader: "forge",
		Manifest: []byte(`{"configuration":{"profile":"data"}}`), Namespaces: []string{"example"}, Profile: "data",
	}, func(pgx.Tx) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	if got := activeJob(); got == nil || got.ID != job.ID {
		t.Fatal("reopening the catalog page lost the active data-profile ZIP import")
	}
	type jobsPage struct {
		Jobs       []modExportJobResponse
		NextCursor string
		HasMore    bool
	}
	first := decodeTEST022Data[jobsPage](t, f.require(t, f.editor, "GET", path+"&limit=1", nil, 200))
	if len(first.Jobs) != 1 || first.Jobs[0].ID != job.ID || !first.HasMore || first.NextCursor == "" {
		t.Fatalf("recovery first page: %+v", first)
	}
	f.require(t, f.editor, "GET", path+"&source=irr&cursor="+first.NextCursor, nil, 400)
	f.require(t, f.editor, "POST", "/api/v1/mods/audit-gr-"+f.modCode+"/export-imports/"+job.ID+"/cancel", nil, 200)
	next := decodeTEST022Data[jobsPage](t, f.require(t, f.editor, "GET", path+"&limit=1&cursor="+first.NextCursor, nil, 200))
	if len(next.Jobs) != 1 || next.Jobs[0].ID != icon.ID || next.HasMore {
		t.Fatalf("lost recovery page after cancellation: %+v", next)
	}
	filtered := decodeTEST022Data[jobsPage](t, f.require(t, f.editor, "GET", path+"&source=icon-renderer", nil, 200))
	if len(filtered.Jobs) != 1 || filtered.Jobs[0].ID != icon.ID {
		t.Fatal("source filter did not use the canonical importer")
	}
}
