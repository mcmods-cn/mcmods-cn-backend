package httpapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"
	"golang.org/x/sync/errgroup"
)

const (
	embeddedIconImportMaxBytes      = int64(128 << 20)
	embeddedIconImportBatch         = 32
	iconRendererImportSource        = "iconrenderer"
	letMeSeeSeeImportSource         = "letmeseesee"
	irrImportSource                 = "irr"
	maxEmbeddedIconEncodedBytes     = 8 << 20
	maxEmbeddedIconEdge             = 4096
	maxEmbeddedIconDecodedPixels    = 4_194_304
	maxEmbeddedIconBuildConcurrency = 2
)

var embeddedIconBuildSlots = make(chan struct{}, maxEmbeddedIconBuildConcurrency)

var embeddedIconResourceIDPattern = regexp.MustCompile(`^[a-z0-9_.-]+:[a-z0-9_./-]+$`)
var minecraftFormattingCodePattern = regexp.MustCompile(`(?i)[§搂][0-9a-fk-or]`)

type createEmbeddedIconImportJobRequest struct {
	OSSFileID                   string `json:"ossFileId"`
	TargetVersionPublicID       string `json:"targetVersionPublicId"`
	OverwriteExistingImportData bool   `json:"overwriteExistingImportData"`
	Source                      string `json:"source"`
}

type embeddedIconCatalogEntry struct {
	Name            string                   `json:"name"`
	EnglishName     string                   `json:"englishName"`
	IRREnglishName  string                   `json:"Englishname"`
	RegisterName    string                   `json:"registerName"`
	Mod             string                   `json:"mod"`
	Metadata        int                      `json:"metadata"`
	CreativeTabName string                   `json:"CreativeTabName"`
	Type            string                   `json:"type"`
	OreDictList     string                   `json:"OredictList"`
	MaxStackSize    int                      `json:"maxStackSize"`
	MaxStacksSize   int                      `json:"maxStacksSize"`
	MaxDurability   int                      `json:"maxDurability"`
	SmallIcon       string                   `json:"smallIcon"`
	LargeIcon       string                   `json:"largeIcon"`
	IRRIcon         string                   `json:"Icon"`
	IRRVariants     []embeddedIconIRRVariant `json:"-"`
}

type embeddedIconIRRVariant struct {
	Name        string `json:"name,omitempty"`
	EnglishName string `json:"englishName,omitempty"`
	Metadata    int    `json:"metadata"`
}

type embeddedIconImportBuild struct {
	resource catalogResourceImportRow
	media    []modExportPNGMedia
	data     map[string][]byte
}

func normalizeEmbeddedIconImportSource(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "iconexporter", "icon-exporter":
		return iconExporterImportSource
	case "iconrenderer", "icon-renderer":
		return iconRendererImportSource
	case "letmeseesee", "letmeseesee(yourcode)", "letmeseesee-yourcode", "yourcode":
		return letMeSeeSeeImportSource
	case "irr", "item-render-resource", "itemrenderresource":
		return irrImportSource
	default:
		return ""
	}
}

func embeddedIconImporterVersion(source string) string {
	if source = normalizeEmbeddedIconImportSource(source); source != "" {
		if source == iconExporterImportSource {
			return iconExporterVersion
		}
		return source + "-json/v1"
	}
	return ""
}

func embeddedIconSourceFromImporterVersion(version string) string {
	switch strings.ToLower(strings.TrimSpace(version)) {
	case iconExporterVersion:
		return iconExporterImportSource
	case iconRendererImportSource + "-json/v1":
		return iconRendererImportSource
	case letMeSeeSeeImportSource + "-json/v1":
		return letMeSeeSeeImportSource
	case irrImportSource + "-json/v1":
		return irrImportSource
	default:
		return ""
	}
}

func (s *Server) createEmbeddedIconImportUpload(w http.ResponseWriter, r *http.Request) {
	identity, ok := s.requireModEditor(w, r)
	if !ok {
		return
	}
	s.createOSSDirectUploadWithScope(w, r, ossModCatalogScopePrefix+identity.UniqueID)
}

func (s *Server) completeEmbeddedIconImportUpload(w http.ResponseWriter, r *http.Request) {
	identity, ok := s.requireModEditor(w, r)
	if !ok {
		return
	}
	s.completeOSSDirectUploadWithScope(w, r, ossModCatalogScopePrefix+identity.UniqueID)
}

func (s *Server) createEmbeddedIconImportJob(w http.ResponseWriter, r *http.Request) {
	identity, ok := s.requireModEditor(w, r)
	if !ok {
		return
	}
	var request createEmbeddedIconImportJobRequest
	if err := decodeJSON(r, &request); err != nil {
		writeError(w, http.StatusBadRequest, "invalid catalog import request")
		return
	}
	request.Source = normalizeEmbeddedIconImportSource(request.Source)
	request.TargetVersionPublicID = strings.ToLower(strings.TrimSpace(request.TargetVersionPublicID))
	request.OSSFileID = strings.ToLower(strings.TrimSpace(request.OSSFileID))
	importerVersion := embeddedIconImporterVersion(request.Source)
	if !validCatalogPublicID(request.OSSFileID) || request.TargetVersionPublicID == "" || importerVersion == "" {
		writeError(w, http.StatusBadRequest, "invalid catalog import request")
		return
	}
	var targetVersionID int64
	if err := s.db.QueryRow(r.Context(), `select id from mod_content_versions where mod_id=$1 and public_id=$2 and status='active'`,
		identity.ID, request.TargetVersionPublicID).Scan(&targetVersionID); err != nil {
		writeError(w, http.StatusUnprocessableEntity, "select an active mod data version")
		return
	}

	claims := currentClaims(r)
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to create catalog import job")
		return
	}
	defer tx.Rollback(r.Context())
	var originalName, objectKey, digest, source, category string
	var archiveFileID, size int64
	err = tx.QueryRow(r.Context(), `select id,original_name,object_key,sha256,size_bytes,source,category
		from oss_files file where public_id=$1 and uploader_id=$2
		and ($3<>'iconexporter' or (file.scan_status in ('pending','clean','trusted_generated') and `+ossCommittedSourceHashProofSQL+`))
		and status='active' for update`, request.OSSFileID, claims.Subject, request.Source).
		Scan(&archiveFileID, &originalName, &objectKey, &digest, &size, &source, &category)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusBadRequest, "catalog import file is unavailable")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to read catalog import file")
		return
	}
	expectedCategory := ossModImportCategory(identity.UniqueID, request.Source, "catalog")
	if source != request.Source || category != expectedCategory ||
		strings.ToLower(filepath.Ext(originalName)) != embeddedIconExtension(source) || size <= 0 || size > embeddedIconImportMaxBytes {
		writeError(w, http.StatusBadRequest, "file does not match the selected catalog importer")
		return
	}

	mode, ok := requireCatalogImportMode(w, r, tx, identity.UniqueID)
	if !ok {
		return
	}
	packageID, jobID := newExportID(), newExportID()
	manifest, _ := json.Marshal(map[string]any{"source": request.Source, "format": "unknown", "originalName": originalName})
	packageID, err = insertCatalogImportPackage(r.Context(), tx, catalogImportPackageInput{
		ID: packageID, SHA256: digest, ArchiveFileID: archiveFileID, ArchiveName: originalName,
		SchemaVersion: importerVersion, ExporterVersion: request.Source, Loader: "unknown",
		Manifest: manifest, Profile: "icons", UploadedBy: claims.Subject,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to save catalog import package")
		return
	}

	deduplicated, shouldPublish := false, false
	var existingStatus, existingErrorCode string
	var existingStalled bool
	err = tx.QueryRow(r.Context(), `select id,status,error_code,status in ('validating','importing') and coalesce(heartbeat_at,updated_at)<now()-$6::interval
		from catalog_import_jobs where mod_id=$1 and package_id=$2 and importer_version=$3 and target_version_id=$4 and overwrite_existing=$5 for update`,
		identity.ID, packageID, importerVersion, targetVersionID, request.OverwriteExistingImportData, pgInterval(modExportStaleAfter)).
		Scan(&jobID, &existingStatus, &existingErrorCode, &existingStalled)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		jobID = newExportID()
		_, err = tx.Exec(r.Context(), `insert into catalog_import_jobs
			(id,mod_id,package_id,importer_version,target_version_id,overwrite_existing,created_by,requested_publication_mode)
			values($1,$2,$3,$4,$5,$6,$7,$8)`, jobID, identity.ID, packageID, importerVersion,
			targetVersionID, request.OverwriteExistingImportData, claims.Subject, mode)
		shouldPublish = err == nil
	case err == nil && strings.HasSuffix(existingErrorCode, "_reupload_required"):
		writeError(w, http.StatusConflict, "This import was cancelled by current permissions or target state; upload a new source file.")
		return
	case err == nil && (shouldRetryModExportStatus(existingStatus) || existingStalled):
		_, err = tx.Exec(r.Context(), `update catalog_import_jobs set status='queued',progress=0,current_stage='recovery',
			error_code='',error_detail='{}'::jsonb,started_at=null,finished_at=null,heartbeat_at=null,
			run_token='',updated_at=now() where id=$1`, jobID)
		shouldPublish = err == nil
	case err == nil:
		deduplicated = true
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to save catalog import job")
		return
	}
	if shouldPublish {
		if err = enqueueModExportAttemptTx(r.Context(), tx, jobID, "mod.embedded_icon_import.requested"); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to queue catalog import")
			return
		}
		if err = insertModExportImportActivityTx(r.Context(), tx, claims.Subject, request.TargetVersionPublicID); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to record catalog import activity")
			return
		}
		if err = enqueueRequestActivityTx(r, tx); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to persist import activity")
			return
		}
	} else {
		// Reusing the same job is not a second creation or reward opportunity.
		skipRequestActivity(r)
	}
	if err = tx.Commit(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to commit catalog import job")
		return
	}
	s.writeCommittedCatalogImportJob(w, r, jobID, identity.ID, deduplicated)
}

func (s *Server) importModExportJob(ctx context.Context, jobID string) error {
	var importerVersion string
	if err := s.db.QueryRow(ctx, `select importer_version from catalog_import_jobs where id=$1`, jobID).Scan(&importerVersion); err != nil {
		return err
	}
	if embeddedIconSourceFromImporterVersion(importerVersion) != "" {
		return s.importEmbeddedIconCatalogJob(ctx, jobID, importerVersion)
	}
	return s.importMCModsExportJob(ctx, jobID)
}

func (s *Server) importEmbeddedIconCatalogJob(ctx context.Context, jobID, importerVersion string) (resultErr error) {
	source := embeddedIconSourceFromImporterVersion(importerVersion)
	if source == "" {
		return errors.New("unsupported embedded icon catalog importer")
	}
	return s.executeCatalogImport(ctx, jobID, func(ctx context.Context, jobID, runToken string) error {
		return s.runEmbeddedCatalog(ctx, jobID, runToken, source, importerVersion)
	})
}
func (s *Server) runEmbeddedCatalog(ctx context.Context, jobID, runToken, source, importerVersion string) error {
	var packageID string
	var modID, archiveSize int64
	var err error
	var createdBy, sourceFileID, targetVersionID int64
	var targetVersionPublicID, expectedHash, objectKey, uniqueID string
	var overwrite bool
	var minecraftVersions, loaders []string
	err = s.db.QueryRow(ctx, `select job.package_id,job.mod_id,coalesce(job.created_by,0),job.target_version_id,version.public_id,
		job.overwrite_existing,package.sha256,coalesce(file.id,0),coalesce(file.object_key,''),mod.project_code,
		version.minecraft_versions,version.loaders,file.size_bytes
		from catalog_import_jobs job join catalog_import_packages package on package.id=job.package_id
		join mods mod on mod.id=job.mod_id join mod_content_versions version on version.id=job.target_version_id and version.mod_id=job.mod_id
		join oss_files file on file.id=package.archive_file_id where job.id=$1 and job.run_token=$2 and job.status in ('validating','importing')
 and file.status='active' and file.scan_status in ('pending','clean','trusted_generated') and file.source=$3 and file.uploader_id=job.created_by and file.sha256=package.sha256 and file.size_bytes<=$4`, jobID, runToken, source, embeddedIconImportMaxBytes).
		Scan(&packageID, &modID, &createdBy, &targetVersionID, &targetVersionPublicID, &overwrite, &expectedHash, &sourceFileID,
			&objectKey, &uniqueID, &minecraftVersions, &loaders, &archiveSize)
	if err != nil {
		return err
	}
	if objectKey == "" {
		return catalogImportInputMessage("catalog import source file is unavailable")
	}
	client, cfg, err := s.ossClient(ctx)
	if err != nil {
		return err
	}
	if err = checkCatalogLocation(ctx, s.db, cfg, sourceFileID, createdBy, objectKey); err != nil {
		return err
	}
	archive, err := s.openCatalogSource(ctx, jobID, client, cfg.Bucket, objectKey, packageID, sourceFileID, expectedHash, archiveSize, embeddedIconImportMaxBytes)
	if err != nil {
		return err
	}
	defer archive.close()
	var index *embeddedCatalogIndex
	if source == iconExporterImportSource {
		index, err = s.indexIconExporter(ctx, archive, modID, targetVersionID)
	} else {
		index, err = indexEmbeddedCatalog(ctx, archive.file, source)
	}
	if err != nil {
		return err
	}
	namespaces := embeddedIconCatalogNamespaces(index.entries)
	if len(namespaces) == 0 {
		return catalogImportInputMessage("catalog contains no importable resources")
	}
	paused, err := s.pauseCatalogImportForMODIDConfirmation(ctx, jobID, runToken, modID, expectedHash, embeddedImportNamespaceCounts(index.entries))
	if err != nil {
		return err
	}
	if paused {
		archive.hold(jobID)
		return nil
	}
	manifestJSON, _ := json.Marshal(map[string]any{
		"source": source, "format": index.format, "entryCount": len(index.entries), "namespaces": namespaces,
		"iconSizes": []int{32, 128, 256},
	})
	minecraftVersion, loader := strings.Join(minecraftVersions, ", "), strings.Join(loaders, ", ")
	if loader == "" {
		loader = "unknown"
	}
	metadata := catalogImportMetadata{
		SchemaVersion: importerVersion, ExporterVersion: source,
		MinecraftVersion: minecraftVersion, Loader: loader,
		Manifest: manifestJSON, Namespaces: namespaces, Profile: "icons",
	}
	revisions := make(map[string]string, len(namespaces))
	if err = s.startCatalogImportStaging(ctx, jobID, runToken, metadata, func(tx pgx.Tx) error {
		return allocateImportRevisions(ctx, tx, modID, targetVersionID, packageID, jobID, runToken, source, metadata, nil, revisions)
	}); err != nil {
		return err
	}
	if err = s.updateModExportJob(ctx, jobID, runToken, "importing", 25, "icons"); err != nil {
		return err
	}
	resolver, err := loadCatalogResourceIdentityResolver(ctx, s.db)
	if err != nil {
		return err
	}
	uploadedObjects := make(map[string]uploadIdentity)
	artifactFileIDs := make(map[string]int64)
	pngAssetCount := 0
	for start := 0; start < len(index.entries); {
		entries, err := index.batch(archive.file, start)
		if err != nil {
			return err
		}
		end := start + len(entries)
		builds, buildErr := buildEmbeddedIconImports(ctx, cfg, uniqueID, source, resolver, revisions, entries)
		if buildErr != nil {
			return buildErr
		}
		media := make([]modExportPNGMedia, 0, len(builds)*3)
		resources := make([]catalogResourceImportRow, 0, len(builds))
		pngByPath := make(map[[2]string][]byte, len(builds)*3)
		for _, build := range builds {
			resources = append(resources, build.resource)
			media = append(media, build.media...)
			for assetPath, data := range build.data {
				pngByPath[[2]string{build.resource.RevisionID, assetPath}] = data
			}
		}
		uploadContext, cancelUploads := context.WithCancel(ctx)
		pool := newModExportPNGUploadPool(uploadContext, client, cfg.Bucket)
		pool.uploadGuard = s.catalogImportUploadGuard(jobID, runToken)
		pendingUploads := make([]modExportUploadAsset, 0, len(media))
		for _, item := range media {
			if err = scheduleExportUpload(uploadedObjects, &pendingUploads, modExportUploadAsset{
				ObjectKey: item.ObjectKey, Original: item.Original, Digest: item.Digest,
				ContentType: "image/png", Width: item.Width, Height: item.Height, ByteLength: item.ByteLength, Data: pngByPath[[2]string{item.RevisionID, item.AssetPath}],
			}); err != nil {
				cancelUploads()
				return err
			}
		}
		registered, registerErr := s.registerCatalogImportArtifacts(
			ctx, jobID, runToken, cfg, createdBy, source, pendingUploads,
		)
		if registerErr != nil {
			cancelUploads()
			return registerErr
		}
		for objectKey, fileID := range registered {
			artifactFileIDs[objectKey] = fileID
		}
		for _, upload := range pendingUploads {
			if pool.ctx.Err() != nil {
				break
			}
			if upload.Reused {
				continue
			}
			pool.submitAsset(upload.ObjectKey, upload.Original, upload.Digest, upload.ContentType, upload.Data)
		}
		if uploadErr := pool.wait(); uploadErr != nil {
			cancelUploads()
			return uploadErr
		}
		cancelUploads()
		if err = bindCatalogImportArtifactFileIDs(media, nil, artifactFileIDs); err != nil {
			return err
		}
		if err = s.runCatalogImportStagingTransaction(ctx, jobID, runToken, func(tx pgx.Tx) error {
			if persistErr := persistExportPNGMedia(ctx, tx, media); persistErr != nil {
				return persistErr
			}
			if source == iconExporterImportSource {
				return stageIconExporterSnapshots(ctx, tx, resources)
			}
			return persistCatalogResources(ctx, tx, resources)
		}); err != nil {
			return err
		}
		start = end
		pngAssetCount += len(media)
		progress := 25 + int(float64(end)/float64(len(index.entries))*60)
		if err = s.updateModExportJob(ctx, jobID, runToken, "importing", progress, "database"); err != nil {
			return err
		}
	}

	detail, _ := json.Marshal(map[string]any{"entryCount": len(index.entries), "pngAssetCount": pngAssetCount, "source": source})
	return s.finishCatalogImport(ctx, jobID, runToken, packageID, sourceFileID, targetVersionID, createdBy, overwrite, sortedExportRevisionIDs(revisions), "ready", detail, fmt.Sprintf("entries=%d png_assets=%d", len(index.entries), pngAssetCount))
}

func irrCatalogVariant(entry embeddedIconCatalogEntry) embeddedIconIRRVariant {
	return embeddedIconIRRVariant{
		Name: cleanMinecraftDisplayName(entry.Name), EnglishName: cleanMinecraftDisplayName(entry.EnglishName),
		Metadata: entry.Metadata,
	}
}

func normalizeIRRCatalogEntry(entry *embeddedIconCatalogEntry) {
	entry.Name = cleanMinecraftDisplayName(entry.Name)
	entry.EnglishName = cleanMinecraftDisplayName(defaultString(entry.EnglishName, entry.IRREnglishName))
	entry.CreativeTabName = cleanMinecraftDisplayName(entry.CreativeTabName)
	entry.SmallIcon = defaultString(strings.TrimSpace(entry.SmallIcon), strings.TrimSpace(entry.IRRIcon))
	entry.LargeIcon = defaultString(strings.TrimSpace(entry.LargeIcon), strings.TrimSpace(entry.IRRIcon))
	if strings.TrimSpace(entry.Type) == "" && strings.TrimSpace(entry.Mod) != "" {
		entry.Type = "entity"
	}
}

func normalizeIconRendererCatalogEntry(entry *embeddedIconCatalogEntry) {
	if entry.MaxStackSize == 0 {
		entry.MaxStackSize = entry.MaxStacksSize
	}
	if entry.Type == "entity" {
		entry.SmallIcon = defaultString(strings.TrimSpace(entry.SmallIcon), strings.TrimSpace(entry.IRRIcon))
		entry.LargeIcon = defaultString(strings.TrimSpace(entry.LargeIcon), strings.TrimSpace(entry.IRRIcon))
	}
}

func cleanMinecraftDisplayName(value string) string {
	return strings.TrimSpace(minecraftFormattingCodePattern.ReplaceAllString(strings.TrimSpace(value), ""))
}

func isLikelyMinecraftTranslationKey(value string) bool {
	value = strings.ToLower(strings.TrimSpace(value))
	return strings.Contains(value, ".") &&
		(strings.HasPrefix(value, "entity.") || strings.HasPrefix(value, "item.") || strings.HasPrefix(value, "block.")) &&
		strings.HasSuffix(value, ".name")
}

func embeddedIconCatalogNamespaces(entries []embeddedIconCatalogEntry) []string {
	seen := make(map[string]struct{})
	for _, entry := range entries {
		namespace, _ := resourceParts(entry.RegisterName)
		if namespace != "" {
			seen[namespace] = struct{}{}
		}
	}
	result := make([]string, 0, len(seen))
	for namespace := range seen {
		result = append(result, namespace)
	}
	sort.Strings(result)
	return result
}

func buildEmbeddedIconImports(ctx context.Context, cfg ossConfigPayload, uniqueID, source string,
	resolver catalogResourceIdentityResolver, revisions map[string]string, entries []embeddedIconCatalogEntry,
) ([]embeddedIconImportBuild, error) {
	result := make([]embeddedIconImportBuild, len(entries))
	group, groupContext := errgroup.WithContext(ctx)
	group.SetLimit(maxEmbeddedIconBuildConcurrency)
	for index := range entries {
		index := index
		group.Go(func() error {
			select {
			case <-groupContext.Done():
				return groupContext.Err()
			default:
			}
			build, err := buildEmbeddedIconImport(groupContext, cfg, uniqueID, source, resolver, revisions, entries[index])
			if err != nil {
				return fmt.Errorf("%s: %w", entries[index].RegisterName, err)
			}
			result[index] = build
			return nil
		})
	}
	if err := group.Wait(); err != nil {
		return nil, err
	}
	return result, nil
}

func buildEmbeddedIconImport(ctx context.Context, cfg ossConfigPayload, uniqueID, source string, resolver catalogResourceIdentityResolver,
	revisions map[string]string, entry embeddedIconCatalogEntry,
) (embeddedIconImportBuild, error) {
	kindCode, registry := "minecraft.item", "items"
	if entry.Type == "block" {
		kindCode, registry = "minecraft.block", "blocks"
	} else if entry.Type == "entity" {
		kindCode, registry = "minecraft.entity_type", "entities"
	}
	resolved := resolver.resolve(kindCode, entry.RegisterName)
	rawNamespace, _ := resourceParts(entry.RegisterName)
	revisionID := revisions[rawNamespace]
	if revisionID == "" {
		return embeddedIconImportBuild{}, errors.New("resource namespace has no import revision")
	}
	assetPaths := map[int]string{}
	media := make([]modExportPNGMedia, 0, 3)
	iconBytes := make(map[int][]byte, 3)
	if strings.TrimSpace(entry.SmallIcon) != "" || strings.TrimSpace(entry.LargeIcon) != "" {
		release, err := acquireEmbeddedIconBuildSlot(ctx)
		if err != nil {
			return embeddedIconImportBuild{}, err
		}
		defer release()
		small, smallErr := decodeEmbeddedIconPNG(entry.SmallIcon)
		large, largeErr := small, smallErr
		if entry.LargeIcon != entry.SmallIcon {
			large, largeErr = decodeEmbeddedIconPNG(entry.LargeIcon)
		}
		if smallErr != nil && largeErr != nil {
			return embeddedIconImportBuild{}, catalogImportFileHint(fmt.Errorf("decode icons: small=%v, large=%v", smallErr, largeErr), "the icon for the catalog resource", entry.RegisterName)
		}
		for _, size := range []int{32, 128, 256} {
			sourceImage, input := large, entry.LargeIcon
			if size == 32 && smallErr == nil {
				sourceImage, input = small, entry.SmallIcon
			} else if largeErr != nil {
				sourceImage, input = small, entry.SmallIcon
			}
			rendered, err := cachedCatalogPNG(cfg, uniqueID, source, input, sourceImage, size)
			if err != nil {
				return embeddedIconImportBuild{}, err
			}
			iconBytes[size] = rendered
			assetPath := path.Join("icons", registry, fmt.Sprint(size), resolved.Namespace, resolved.ResourcePath+".png")
			assetPaths[size] = assetPath
			config, _, err := image.DecodeConfig(bytes.NewReader(rendered))
			if err != nil {
				return embeddedIconImportBuild{}, err
			}
			digest := sha256Hex(rendered)
			iconCategory := ossProjectCategory("mod", uniqueID, "icons", registry, fmt.Sprint(size), revisionID)
			media = append(media, modExportPNGMedia{
				RevisionID: revisionID, AssetPath: assetPath, HasAlpha: pngHasAlpha(rendered),
				ObjectKey: path.Join(ossObjectPrefix(ossRoleRoot(cfg, ossPrivate), iconCategory), digest+".png"),
				Digest:    digest, ByteLength: int64(len(rendered)), Width: config.Width, Height: config.Height,
				Original: path.Base(assetPath),
			})
		}
	}
	names := map[string]string{}
	if value := cleanMinecraftDisplayName(entry.Name); value != "" && !isLikelyMinecraftTranslationKey(value) {
		names["zh-CN"] = value
	}
	if value := cleanMinecraftDisplayName(entry.EnglishName); value != "" && !isLikelyMinecraftTranslationKey(value) {
		names["en-US"] = value
	}
	translationKey := ""
	if isLikelyMinecraftTranslationKey(entry.Name) {
		translationKey = cleanMinecraftDisplayName(entry.Name)
	} else if isLikelyMinecraftTranslationKey(entry.EnglishName) {
		translationKey = cleanMinecraftDisplayName(entry.EnglishName)
	}
	iconVariants := map[string]string{}
	for _, size := range []int{32, 128, 256} {
		if assetPaths[size] != "" {
			iconVariants[fmt.Sprint(size)] = assetPaths[size]
		}
	}
	namesJSON, _ := json.Marshal(names)
	dataJSON, _ := json.Marshal(map[string]any{
		"id": entry.RegisterName, "registry": registry, "source": source,
		"sourceModId":     strings.TrimSpace(entry.Mod),
		"translationKey":  translationKey,
		"sourceVariants":  entry.IRRVariants,
		"creativeTabName": strings.TrimSpace(entry.CreativeTabName),
		"oreDictionary":   parseEmbeddedIconOreDictionary(entry.OreDictList),
		"maxStackSize":    entry.MaxStackSize, "maxDurability": entry.MaxDurability,
		"iconVariants": iconVariants,
	})
	resource := catalogResourceImportRow{
		EntityID: resolved.ID, PublicID: resolved.PublicID, KindCode: kindCode,
		CanonicalID: resolved.CanonicalID, RawID: resolved.RawID, Namespace: resolved.Namespace, ResourcePath: resolved.ResourcePath,
		RevisionID: revisionID, SnapshotID: catalogSnapshotID("resource", revisionID, resolved.ID, ""),
		Registry: registry, TranslationKey: translationKey, Names: string(namesJSON), Data: string(dataJSON),
		IconPath: assetPaths[32], PreviewPath: assetPaths[256],
	}
	dataByPath := make(map[string][]byte, len(iconBytes))
	for size, data := range iconBytes {
		dataByPath[assetPaths[size]] = data
	}
	return embeddedIconImportBuild{resource: resource, media: media, data: dataByPath}, nil
}

func acquireEmbeddedIconBuildSlot(ctx context.Context) (func(), error) {
	select {
	case embeddedIconBuildSlots <- struct{}{}:
		return func() { <-embeddedIconBuildSlots }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func decodeEmbeddedIconPNG(encoded string) (image.Image, error) {
	encoded = strings.TrimSpace(encoded)
	if separator := strings.Index(encoded, ","); strings.HasPrefix(strings.ToLower(encoded), "data:image/png") && separator >= 0 {
		encoded = encoded[separator+1:]
	}
	if encoded == "" {
		return nil, errors.New("icon is empty")
	}
	if len(encoded) > base64.StdEncoding.EncodedLen(maxEmbeddedIconEncodedBytes) {
		return nil, errors.New("icon exceeds size limit")
	}
	data, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, err
	}
	if len(data) > maxEmbeddedIconEncodedBytes {
		return nil, errors.New("icon exceeds size limit")
	}
	return decodeEmbeddedIconBytes(data)
}

func decodeEmbeddedIconBytes(data []byte) (image.Image, error) {
	config, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || format != "png" {
		return nil, errors.New("icon is not a valid PNG")
	}
	pixels := int64(config.Width) * int64(config.Height)
	if config.Width <= 0 || config.Height <= 0 || config.Width > maxEmbeddedIconEdge || config.Height > maxEmbeddedIconEdge || pixels > maxEmbeddedIconDecodedPixels {
		return nil, errors.New("icon dimensions are invalid")
	}
	if err = validateStaticPNG(data); err != nil {
		return nil, err
	}
	release, e := reserveRaster(context.Background(), config.Width, config.Height, 0)
	if e != nil {
		return nil, e
	}
	defer release()
	decoded, format, err := image.Decode(bytes.NewReader(data))
	if err != nil || format != "png" {
		return nil, errors.New("icon is not a valid PNG")
	}
	bounds := decoded.Bounds()
	if bounds.Dx() != config.Width || bounds.Dy() != config.Height {
		return nil, errors.New("icon dimensions are invalid")
	}
	return decoded, nil
}

func renderEmbeddedIconPNG(source image.Image, target int) ([]byte, error) {
	if source == nil || target <= 0 {
		return nil, errors.New("invalid icon resize request")
	}
	bounds := source.Bounds()
	width, height := bounds.Dx(), bounds.Dy()
	scale := min(float64(target)/float64(width), float64(target)/float64(height))
	renderWidth, renderHeight := max(1, int(float64(width)*scale)), max(1, int(float64(height)*scale))
	offsetX, offsetY := (target-renderWidth)/2, (target-renderHeight)/2
	output := image.NewNRGBA(image.Rect(0, 0, target, target))
	for y := 0; y < renderHeight; y++ {
		sourceY := bounds.Min.Y + min(height-1, y*height/renderHeight)
		for x := 0; x < renderWidth; x++ {
			sourceX := bounds.Min.X + min(width-1, x*width/renderWidth)
			output.SetNRGBA(offsetX+x, offsetY+y, color.NRGBAModel.Convert(source.At(sourceX, sourceY)).(color.NRGBA))
		}
	}
	var buffer bytes.Buffer
	encoder := png.Encoder{CompressionLevel: png.BestSpeed}
	if err := encoder.Encode(&buffer, output); err != nil {
		return nil, err
	}
	return buffer.Bytes(), nil
}

func parseEmbeddedIconOreDictionary(value string) []string {
	if len(value) > 32768 || strings.Count(value, ",") >= 256 {
		return nil
	}
	value = strings.TrimSpace(value)
	if value == "" || value == "[]" {
		return []string{}
	}
	var parsed []string
	if json.Unmarshal([]byte(value), &parsed) == nil {
		return normalizeEmbeddedIconStrings(parsed)
	}
	value = strings.TrimSuffix(strings.TrimPrefix(value, "["), "]")
	return normalizeEmbeddedIconStrings(strings.Split(value, ","))
}

func normalizeEmbeddedIconStrings(values []string) []string {
	result := make([]string, 0, len(values))
	seen := make(map[string]struct{}, len(values))
	for _, value := range values {
		value = strings.Trim(strings.TrimSpace(value), `"'`)
		if value == "" {
			continue
		}
		if _, exists := seen[value]; exists {
			continue
		}
		seen[value] = struct{}{}
		result = append(result, value)
	}
	sort.Strings(result)
	return result
}
