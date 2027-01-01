package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

type favoriteModpackExportSummary struct {
	ID                  string     `json:"id"`
	CollectionID        string     `json:"collectionId"`
	PackName            string     `json:"packName"`
	PackVersion         string     `json:"packVersion"`
	MinecraftVersion    string     `json:"minecraftVersion"`
	Loader              string     `json:"loader"`
	LoaderVersion       string     `json:"loaderVersion"`
	AllowCompatibleOnly bool       `json:"allowCompatibleOnly"`
	ReportVersion       int        `json:"reportVersion"`
	Status              string     `json:"status"`
	CollectionItemCount int        `json:"collectionItemCount"`
	ExportedModCount    int        `json:"exportedModCount"`
	AutoDependencyCount int        `json:"autoDependencyCount"`
	SkippedItemCount    int        `json:"skippedItemCount"`
	FailedItemCount     int        `json:"failedItemCount"`
	FinalFileCount      int        `json:"finalFileCount"`
	FileSize            int64      `json:"fileSize"`
	ResultSHA256        string     `json:"resultSha256,omitempty"`
	ErrorCode           string     `json:"errorCode,omitempty"`
	CreatedAt           time.Time  `json:"createdAt"`
	FinishedAt          *time.Time `json:"finishedAt,omitempty"`
	ExpiresAt           *time.Time `json:"expiresAt,omitempty"`
}

func (s *Server) favoriteModpackExports(w http.ResponseWriter, r *http.Request) {
	request, err := parseFavoriteExportPageRequest(r.URL.Query(), currentClaims(r).Subject)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	query, arguments := favoriteExportPageSQL(request)
	rows, err := s.db.Query(r.Context(), query, arguments...)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load export history")
		return
	}
	defer rows.Close()
	type exportPageRow struct {
		internalID int64
		item       favoriteModpackExportSummary
	}
	pageRows := make([]exportPageRow, 0, request.Limit+1)
	for rows.Next() {
		var row exportPageRow
		item := &row.item
		if err = rows.Scan(&row.internalID, &item.ID, &item.CollectionID, &item.PackName, &item.PackVersion, &item.MinecraftVersion, &item.Loader, &item.LoaderVersion,
			&item.AllowCompatibleOnly, &item.ReportVersion, &item.Status, &item.CollectionItemCount, &item.ExportedModCount, &item.AutoDependencyCount, &item.SkippedItemCount,
			&item.FailedItemCount, &item.FinalFileCount, &item.FileSize, &item.ResultSHA256, &item.ErrorCode, &item.CreatedAt, &item.FinishedAt, &item.ExpiresAt); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to decode export history")
			return
		}
		pageRows = append(pageRows, row)
	}
	if err = rows.Err(); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load export history")
		return
	}
	hasMore := len(pageRows) > request.Limit
	if hasMore {
		pageRows = pageRows[:request.Limit]
	}
	items := make([]favoriteModpackExportSummary, len(pageRows))
	for index := range pageRows {
		items[index] = pageRows[index].item
	}
	nextCursor := ""
	if hasMore && len(pageRows) != 0 {
		last := pageRows[len(pageRows)-1]
		nextCursor, err = encodeFavoriteExportPageCursor(request, last.item.CreatedAt, last.internalID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to encode export history cursor")
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"items": items, "limit": request.Limit, "hasMore": hasMore, "nextCursor": nextCursor,
	})
}

const favoriteReportColumns = `item.id,item.source_collection_item_id,item.source_project_route_id,coalesce(route.public_id,''),
        item.source_project_type,item.source_project_name_snapshot,item.result_type,item.reason_code,item.reason_detail,
        item.modrinth_project_id,item.modrinth_version_id,item.selected_version_name,item.selected_file_name,
        item.minecraft_version,item.loader,item.release_type,item.env_client,item.env_server,item.file_size,item.sha1,item.sha512,
        item.download_url,item.dependency_of
        from favorite_modpack_export_items item left join public_routes route on route.id=item.source_project_route_id`

func scanFavoriteReportItem(row pgx.Row) (int64, favoriteModpackExportItem, error) {
	var id int64
	var item favoriteModpackExportItem
	var dependencies []byte
	err := row.Scan(&id, &item.SourceCollectionItemID, &item.SourceProjectRouteID, &item.SourceProjectID,
		&item.SourceProjectType, &item.SourceProjectName, &item.ResultType, &item.ReasonCode, &item.ReasonDetail,
		&item.ModrinthProjectID, &item.ModrinthVersionID, &item.SelectedVersionName, &item.SelectedFileName,
		&item.MinecraftVersion, &item.Loader, &item.ReleaseType, &item.EnvironmentClient, &item.EnvironmentServer,
		&item.FileSize, &item.SHA1, &item.SHA512, &item.DownloadURL, &dependencies)
	if err != nil {
		return 0, item, err
	}
	if err = json.Unmarshal(dependencies, &item.DependencySources); err != nil {
		return 0, item, err
	}
	for _, source := range item.DependencySources {
		if !validCatalogPublicID(source.ID) {
			return 0, item, errors.New("invalid dependency identity")
		}
	}
	item.labelDependencies()
	return id, item, nil
}

type favoriteReportCursor struct {
	Scope string `json:"scope"`
	After int64  `json:"after"`
}

func (s *Server) favoriteModpackExportDetail(w http.ResponseWriter, r *http.Request) {
	taskID := strings.ToLower(strings.TrimSpace(r.PathValue("taskId")))
	q := r.URL.Query()
	for k, v := range q {
		if (k != "limit" && k != "cursor" && k != "statusOnly") || len(v) != 1 {
			writeError(w, 400, "invalid report parameters")
			return
		}
	}
	statusOnly := q.Get("statusOnly") == "1"
	if q.Has("statusOnly") && (!statusOnly || len(q) > 1) {
		writeError(w, 400, "invalid status query")
		return
	}
	limit, ok := parsePageLimit(q.Get("limit"), 50, 100)
	if !ok {
		writeError(w, 400, "invalid report page size")
		return
	}
	var task favoriteModpackExportSummary
	var internalID int64
	var activeFile bool
	err := s.db.QueryRow(r.Context(), `select task.id,task.public_id,collection_public_id_snapshot,pack_name,pack_version_id,minecraft_version,loader_type,
		loader_version,allow_compatible_only,report_version,`+exportHistoryStatusSQL+`,collection_item_count,exported_mod_count,auto_dependency_count,skipped_item_count,
		failed_item_count,final_file_count,result_file_size,result_sha256,error_code,task.created_at,finished_at,expires_at,
		exists(select 1 from oss_files file where file.id=task.result_file_id and file.status='active')
		from favorite_modpack_export_tasks task
		where task.public_id=$1 and owner_user_id=$2`, taskID, currentClaims(r).Subject).
		Scan(&internalID, &task.ID, &task.CollectionID, &task.PackName, &task.PackVersion, &task.MinecraftVersion, &task.Loader, &task.LoaderVersion,
			&task.AllowCompatibleOnly, &task.ReportVersion, &task.Status,
			&task.CollectionItemCount, &task.ExportedModCount, &task.AutoDependencyCount, &task.SkippedItemCount, &task.FailedItemCount,
			&task.FinalFileCount, &task.FileSize, &task.ResultSHA256, &task.ErrorCode, &task.CreatedAt, &task.FinishedAt, &task.ExpiresAt, &activeFile)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeError(w, http.StatusNotFound, "export task not found")
		} else {
			writeError(w, http.StatusInternalServerError, "failed to load export task")
		}
		return
	}
	downloadAvailable := activeFile && task.Status == "ready"
	w.Header().Set("Cache-Control", "private, no-store")
	if statusOnly {
		writeJSON(w, 200, map[string]any{"status": task.Status, "reportVersion": task.ReportVersion, "downloadAvailable": downloadAvailable, "errorCode": task.ErrorCode})
		return
	}
	scope := fmt.Sprintf("%d/%s/%d/%d", currentClaims(r).Subject, task.ID, task.ReportVersion, limit)
	var cursor favoriteReportCursor
	if raw := q.Get("cursor"); raw != "" && (decodeFavoritePageCursor(raw, &cursor) != nil || cursor.After <= 0 || cursor.Scope != scope) {
		writeError(w, 400, "invalid report cursor")
		return
	}
	rows, err := s.db.Query(r.Context(), `select `+favoriteReportColumns+` where item.task_id=$1 and item.id>$2 order by item.id limit $3`, internalID, cursor.After, limit+1)
	if err != nil {
		writeError(w, 500, "failed to load export report")
		return
	}
	defer rows.Close()
	items := make([]favoriteModpackExportItem, 0, limit)
	next := ""
	for rows.Next() {
		if len(items) == limit {
			next = encodeFavoritePageCursor(cursor)
			break
		}
		id, item, err := scanFavoriteReportItem(rows)
		if err != nil {
			writeError(w, 500, "failed to decode export report")
			return
		}
		item.SourceCollectionItemID = nil
		item.SourceProjectRouteID = nil
		items = append(items, item)
		cursor = favoriteReportCursor{Scope: scope, After: id}
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		writeError(w, 500, "failed to load export report")
		return
	}
	writeJSON(w, 200, map[string]any{"task": task, "items": items, "downloadAvailable": downloadAvailable, "limit": limit, "hasMore": next != "", "nextCursor": next})
}

func (s *Server) downloadFavoriteModpackExport(w http.ResponseWriter, r *http.Request) {
	w.Header().Add("Vary", "Accept")
	w.Header().Set("Cache-Control", "private, no-store")
	taskID := strings.ToLower(strings.TrimSpace(r.PathValue("taskId")))
	var objectKey, name, minecraftVersion, loader, status string
	var expires *time.Time
	err := s.db.QueryRow(r.Context(), `select coalesce(file.object_key,''),task.pack_name,task.minecraft_version,task.loader_type,`+exportHistoryStatusSQL+`,task.expires_at
		from favorite_modpack_export_tasks task left join oss_files file on file.id=task.result_file_id and file.status='active'
		where task.public_id=$1 and task.owner_user_id=$2`, taskID, currentClaims(r).Subject).Scan(&objectKey, &name, &minecraftVersion, &loader, &status, &expires)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeAPIError(w, http.StatusGone, "MODPACK_EXPORT_DOWNLOAD_EXPIRED", "the temporary download is unavailable", 0, nil)
		} else {
			writeError(w, http.StatusInternalServerError, "failed to load export download")
		}
		return
	}
	switch status {
	case "pending", "processing":
		writeAPIError(w, 409, "MODPACK_EXPORT_NOT_READY", "export is still processing", 0, nil)
		return
	case "failed":
		writeAPIError(w, 409, "MODPACK_EXPORT_FAILED", "export failed, inspect the report", 0, nil)
		return
	case "cancelled":
		writeAPIError(w, 409, "MODPACK_EXPORT_CANCELLED", "export was cancelled", 0, nil)
		return
	}
	if status != "ready" || objectKey == "" || expires == nil {
		writeAPIError(w, http.StatusGone, "MODPACK_EXPORT_DOWNLOAD_EXPIRED", "the temporary download is unavailable", 0, nil)
		return
	}
	filename := safeMRPackDownloadName(name, minecraftVersion, loader)
	// A browser fetch cannot follow the storage redirect under the site's
	// connect-src policy. Keep the signed redirect for navigation and older clients.
	if r.Header.Get("Accept") == mrpackContentType {
		s.serveFavoriteModpackArchive(w, r, taskID, objectKey, filename)
		return
	}
	s.redirectOSSObjectAccess(w, r, objectKey, ossObjectAccessOptions{Expires: 10 * time.Minute, NotAfter: *expires, ContentDisposition: downloadContentDisposition(filename)})
}

const mrpackContentType = "application/x-modrinth-modpack+zip"

func (s *Server) serveFavoriteModpackArchive(w http.ResponseWriter, r *http.Request, taskID, key, filename string) {
	cfg, err := s.ossConfigFromSettingsStrictWithQueryer(r.Context(), s.db)
	if err != nil || !cfg.Enabled {
		writeAPIError(w, http.StatusServiceUnavailable, "OSS_STORAGE_UNAVAILABLE", "storage unavailable", 15, nil)
		return
	}
	var size int64
	var digest string
	// The worker publishes a small index ZIP. Bind the exact active receipt
	// before reading it, then check it again after storage I/O without holding locks.
	authorized := func() bool {
		var currentSize int64
		var currentDigest string
		err := s.db.QueryRow(r.Context(), `select task.result_file_size,task.result_sha256
			from favorite_modpack_export_tasks task join oss_files file on file.id=task.result_file_id
			where task.public_id=$1 and task.owner_user_id=$2 and task.status='ready' and task.expires_at>now()
			and file.object_key=$3 and file.bucket=$4 and file.api_endpoint=$5 and file.region=$6 and file.use_cname=$7
			and file.status='active' and file.source='favorite_modpack_export' and file.scan_status='trusted_generated'
			and file.uploader_id=task.owner_user_id and file.size_bytes=task.result_file_size
			and file.stored_sha256=task.result_sha256 and file.sha256=task.result_sha256`,
			taskID, currentClaims(r).Subject, key, cfg.Bucket, cfg.Endpoint, cfg.Region, cfg.UseCName).Scan(&currentSize, &currentDigest)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			writeError(w, http.StatusInternalServerError, "failed to verify export download")
			return false
		}
		if err != nil || currentSize <= 0 || currentSize > maxExportResponseBytes || len(currentDigest) != 64 ||
			(size != 0 && (size != currentSize || digest != currentDigest)) {
			writeAPIError(w, http.StatusGone, "MODPACK_EXPORT_DOWNLOAD_EXPIRED", "the temporary download is unavailable", 0, nil)
			return false
		}
		size, digest = currentSize, currentDigest
		return true
	}
	if !authorized() || !takeExportSlot(w, r, exportObjectSlots) {
		return
	}
	defer func() { <-exportObjectSlots }()
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	body, err := openExportObject(ctx, cfg, key, s.cfg.ExportReadProtocol)
	if err != nil {
		writeError(w, http.StatusBadGateway, "failed to read export archive")
		return
	}
	s.serveVerifiedExport(w, r, body, mrpackContentType, size, digest, func() bool {
		current, err := s.ossConfigFromSettingsStrictWithQueryer(r.Context(), s.db)
		if err != nil || !current.Enabled || current.revision != cfg.revision {
			writeAPIError(w, http.StatusServiceUnavailable, "OSS_STORAGE_UNAVAILABLE", "storage unavailable", 15, nil)
			return false
		}
		if !authorized() {
			return false
		}
		w.Header().Set("Content-Disposition", downloadContentDisposition(filename))
		return true
	})
}

func safeMRPackDownloadName(name, minecraftVersion, loader string) string {
	base := strings.TrimSpace(name)
	base = strings.NewReplacer("/", "-", "\\", "-", ":", "-", "\x00", "").Replace(base)
	if base == "" {
		base = "mcmods-collection"
	}
	runes := []rune(base)
	if len(runes) > 80 {
		base = string(runes[:80])
	}
	return base + "-" + minecraftVersion + "-" + loader + ".mrpack"
}
