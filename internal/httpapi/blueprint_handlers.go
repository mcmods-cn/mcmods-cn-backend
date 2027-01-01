package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"mcmods-cn-backend/internal/queue"
)

var blueprintFormats = map[string]bool{"nbt": true, "schem": true, "schematic": true, "litematic": true, "json": true}

var (
	errBlueprintNotFound       = errors.New("blueprint not found")
	errBlueprintNotRetryable   = errors.New("blueprint is not retryable")
	errBlueprintSourceTooLarge = errors.New("blueprint source exceeds processing size limit")
	errBlueprintUserJobLimit   = errors.New("blueprint active job limit reached")
	errBlueprintGlobalJobLimit = errors.New("blueprint global active conversion limit reached")
)

const (
	maxBlueprintActiveJobsPerUser       = 4
	maxBlueprintActiveConversionsGlobal = 16
)

const blueprintActiveJobCountSQL = `select count(*) from (
	select 1 from blueprint_jobs where created_by=$1 and status in ('queued','processing')
	order by id limit $2
) active`

const blueprintGlobalActiveConversionCountSQL = `select count(*) from (
	select 1 from blueprint_jobs where operation='convert' and status in ('queued','processing')
	limit $1
) active`

const blueprintMaterialRevisionSQL = `select distinct on(revision.source_namespace) revision.source_namespace,revision.id::text
	from catalog_import_revisions revision join mods public_source on public_source.id=revision.mod_id
	where revision.source_namespace=any($1::text[]) and revision.is_active and revision.status in ('ready','partial')
	and public_source.review_status='approved' and revision.source_kind<>'iconexporter'
	order by revision.source_namespace,coalesce(revision.activated_at,revision.created_at) desc,revision.id desc`

func logBlueprintReadFailure(publicID, stage string, err error) {
	slog.Error("load blueprint data", "module", "blueprint", "public_id", publicID, "stage", stage, "error", err)
}

func appendBlueprintMaterialNamespace(namespaces []string, seen map[string]struct{}, blockID string) []string {
	namespace := strings.SplitN(blockID, ":", 2)[0]
	if _, exists := seen[namespace]; namespace == "" || exists {
		return namespaces
	}
	seen[namespace] = struct{}{}
	return append(namespaces, namespace)
}

type blueprintContentSnapshot struct {
	ExpectedCoverID      *string                   `json:"expectedCoverFileId,omitempty"`
	PublicID             string                    `json:"publicId"`
	Title                string                    `json:"title"`
	Description          string                    `json:"description"`
	CoverFileID          string                    `json:"coverFileId,omitempty"`
	CoverKey             string                    `json:"coverObjectKey,omitempty"`
	DefaultLocale        string                    `json:"defaultLocale,omitempty"`
	Localizations        []catalogLocalizationEdit `json:"localizations,omitempty"`
	ReplaceLocalizations bool                      `json:"replaceLocalizations,omitempty"`
}

type blueprintRequiredMod struct {
	ProjectCode   string   `json:"projectCode"`
	SiteID        string   `json:"siteId"`
	PrimaryName   string   `json:"primaryName"`
	SecondaryName string   `json:"secondaryName"`
	ModID         string   `json:"modId"`
	IconURL       string   `json:"iconUrl"`
	Namespaces    []string `json:"namespaces"`
}

func isBlueprintExtension(extension string) bool {
	format := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(extension)), ".")
	return format != "json" && blueprintFormats[format]
}

func blueprintFormatFromName(name string) string {
	return strings.TrimPrefix(strings.ToLower(filepath.Ext(strings.TrimSpace(name))), ".")
}

func (s *Server) createPendingBlueprint(ctx context.Context, ownerID int64, originalName string, uploadExpiresAt time.Time) (int64, string, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return 0, "", err
	}
	defer tx.Rollback(ctx)
	id, publicID, err := createPendingBlueprintTx(ctx, tx, ownerID, originalName, uploadExpiresAt, randomCatalogPublicID())
	if err != nil {
		return 0, "", err
	}
	if err = tx.Commit(ctx); err != nil {
		return 0, "", err
	}
	return id, publicID, nil
}

func createPendingBlueprintTx(ctx context.Context, tx pgx.Tx, ownerID int64, originalName string, uploadExpiresAt time.Time, publicID string) (int64, string, error) {
	format := blueprintFormatFromName(originalName)
	if !blueprintFormats[format] || format == "json" {
		return 0, "", fmt.Errorf("unsupported blueprint format %q", format)
	}
	if !uploadExpiresAt.After(time.Now()) {
		return 0, "", errors.New("blueprint upload expiry must be in the future")
	}
	title := strings.TrimSpace(strings.TrimSuffix(filepath.Base(originalName), filepath.Ext(originalName)))
	if title == "" || len([]rune(title)) > 120 {
		title = "Untitled blueprint"
	}
	var id int64
	var err error
	// Uploads are private until normalization creates an approved revision or
	// an actual review request; the schema's not_required default is not publish.
	if err = tx.QueryRow(ctx, `insert into blueprints(owner_id,title,source_format,upload_expires_at,review_status,public_id) values($1,$2,$3,$4,'pending',$5) returning id,public_id`, ownerID, title, format, uploadExpiresAt, publicID).Scan(&id, &publicID); err != nil {
		return 0, "", err
	}
	if _, err = tx.Exec(ctx, `insert into content_localizations(subject_type,subject_id,locale,name,provenance,editable,review_status,updated_by)
		values('blueprint',$1,'en-US',$2,'human',true,'approved',$3)`, id, title, ownerID); err != nil {
		return 0, "", err
	}
	return id, publicID, nil
}

func deletePendingBlueprintUploadRowsTx(ctx context.Context, tx pgx.Tx, blueprintIDs []int64) error {
	if len(blueprintIDs) == 0 {
		return nil
	}
	if _, err := tx.Exec(ctx, `delete from content_localizations where subject_type='blueprint' and subject_id=any($1::bigint[])`, blueprintIDs); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `delete from content_subjects where subject_type='blueprint' and subject_id=any($1::bigint[])`, blueprintIDs); err != nil {
		return err
	}
	command, err := tx.Exec(ctx, `delete from blueprints where id=any($1::bigint[]) and status='uploading'`, blueprintIDs)
	if err != nil {
		return err
	}
	if command.RowsAffected() != int64(len(blueprintIDs)) {
		return errors.New("pending blueprint upload changed during cleanup")
	}
	return nil
}

func (s *Server) discardPendingBlueprintUpload(ctx context.Context, ownerID, blueprintID int64, objectKey string) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var selectedID int64
	query := `select id from blueprints where owner_id=$1 and status='uploading' and id=$2 for update`
	argument := any(blueprintID)
	if blueprintID <= 0 {
		query = `select id from blueprints where owner_id=$1 and status='uploading' and original_object_key=$2 for update`
		argument = objectKey
	}
	if err = tx.QueryRow(ctx, query, ownerID, argument).Scan(&selectedID); errors.Is(err, pgx.ErrNoRows) {
		return tx.Commit(ctx)
	} else if err != nil {
		return err
	}
	if err = deletePendingBlueprintUploadRowsTx(ctx, tx, []int64{selectedID}); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func enqueueBlueprintJobTx(ctx context.Context, tx pgx.Tx, blueprintID, createdBy int64, operation, targetFormat string) (string, error) {
	if operation == "convert" {
		if err := reserveBlueprintGlobalConversionBudgetTx(ctx, tx); err != nil {
			return "", err
		}
	}
	if err := reserveBlueprintUserJobBudgetTx(ctx, tx, createdBy); err != nil {
		return "", err
	}
	var jobID int64
	var jobPublicID string
	if err := tx.QueryRow(ctx, `insert into blueprint_jobs(blueprint_id,operation,target_format,created_by) values($1,$2,$3,$4) returning id,public_id`, blueprintID, operation, targetFormat, createdBy).Scan(&jobID, &jobPublicID); err != nil {
		return "", err
	}
	if _, err := queue.EnqueueTx(ctx, tx, "blueprint_convert", "blueprint.conversion.requested", "blueprint_job", jobPublicID, "", blueprintJobMessage{JobID: jobID}); err != nil {
		return "", err
	}
	return jobPublicID, nil
}

func reserveBlueprintGlobalConversionBudgetTx(ctx context.Context, tx pgx.Tx) error {
	// All public conversion producers use this transaction helper. The global
	// lock remains held through the subsequent user admission, task insert,
	// Outbox insert, and caller commit, so different accounts cannot race the
	// site-wide count across application instances.
	if _, err := tx.Exec(ctx, `select pg_advisory_xact_lock(
		hashtextextended('blueprint-conversion-global',0))`); err != nil {
		return err
	}
	var active int
	if err := tx.QueryRow(ctx, blueprintGlobalActiveConversionCountSQL, maxBlueprintActiveConversionsGlobal).Scan(&active); err != nil {
		return err
	}
	if active >= maxBlueprintActiveConversionsGlobal {
		return errBlueprintGlobalJobLimit
	}
	return nil
}

func reserveBlueprintUserJobBudgetTx(ctx context.Context, tx pgx.Tx, createdBy int64) error {
	if createdBy <= 0 {
		return errors.New("blueprint job creator is required")
	}
	if _, err := tx.Exec(ctx, `select pg_advisory_xact_lock(hashtextextended($1,0))`, fmt.Sprintf("blueprint-job-user:%d", createdBy)); err != nil {
		return err
	}
	var active int
	if err := tx.QueryRow(ctx, blueprintActiveJobCountSQL, createdBy, maxBlueprintActiveJobsPerUser).Scan(&active); err != nil {
		return err
	}
	if active >= maxBlueprintActiveJobsPerUser {
		return errBlueprintUserJobLimit
	}
	return nil
}

func queueBlueprintRetryTx(ctx context.Context, tx pgx.Tx, blueprintID, actorID int64) (string, error) {
	tag, err := tx.Exec(ctx, `update blueprints set status='queued',last_error='',updated_at=now()
		where id=$1 and status='failed' and not exists (
			select 1 from blueprint_jobs where blueprint_id=$1 and operation='normalize' and target_format='' and status in ('queued','processing'))`, blueprintID)
	if err != nil {
		return "", err
	}
	if tag.RowsAffected() != 1 {
		return "", errBlueprintNotRetryable
	}
	jobID, err := enqueueBlueprintJobTx(ctx, tx, blueprintID, actorID, "normalize", "")
	if isBlueprintActiveJobConflict(err) {
		return "", errBlueprintNotRetryable
	}
	return jobID, err
}

func (s *Server) userOwnsBlueprintObject(ctx context.Context, ownerID int64, objectKey string, cfg ossConfigPayload) (bool, error) {
	var exists bool
	root := path.Join(ossRoot(cfg.Prefix), ossProjectDirectory, normalizeOSSProjectKind("blueprint")) + "/"
	err := s.db.QueryRow(ctx, `select exists(select 1 from blueprints where owner_id=$1 and status<>'deleted'
 and ((status='uploading' and original_object_key=$2) or starts_with($4,$3||public_id||'/')))`, ownerID, objectKey, root, ossBusinessKey(cfg, objectKey)).Scan(&exists)
	return exists, err
}

func blueprintReceipt(id, status, kind string) map[string]any {
	action := map[string]string{"new": "edit", "owned": "resume", "public": "view"}[kind]
	return map[string]any{"id": id, "status": status, "disposition": kind, "canEdit": kind != "public", "nextAction": action}
}

func (s *Server) blueprintForExistingFileTx(ctx context.Context, tx pgx.Tx, fileID, ownerID int64) (map[string]any, error) {
	if fileID <= 0 {
		return nil, nil
	}
	var publicID, status string
	err := tx.QueryRow(ctx, `select public_id,status from blueprints where owner_id=$1 and original_file_id=$2 and status<>'deleted' order by created_at limit 1 for update`, ownerID, fileID).Scan(&publicID, &status)
	if err == nil {
		return blueprintReceipt(publicID, status, "owned"), nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	var objectKey, originalName, contentType, sha string
	var size int64
	err = tx.QueryRow(ctx, `select object_key,source_original_name,content_type,source_size_bytes,sha256 from oss_files where id=$1 and uploader_id=$2 and status='active' for update`, fileID, ownerID).Scan(&objectKey, &originalName, &contentType, &size, &sha)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !isBlueprintExtension(filepath.Ext(originalName)) {
		return nil, nil
	}
	id, _, err := createPendingBlueprintTx(ctx, tx, ownerID, originalName, time.Now().Add(time.Hour), randomCatalogPublicID())
	if err != nil {
		return nil, err
	}
	if _, err = tx.Exec(ctx, `update blueprints set original_object_key=$2 where id=$1`, id, objectKey); err != nil {
		return nil, err
	}
	return s.completeBlueprintUploadTx(ctx, tx, fileID, ownerID, objectKey, originalName, contentType, size, sha)
}

func (s *Server) reusableBlueprintByHash(ctx context.Context, sha string, size, requesterID int64, loc ...ossConfigPayload) (map[string]any, error) {
	if sha == "" || size <= 0 {
		return nil, nil
	}
	var cfg ossConfigPayload
	if len(loc) > 0 {
		cfg = loc[0]
	}
	return reusableBlueprintLocked(ctx, s.db, sha, size, requesterID, cfg)
}
func reusableBlueprintLocked(ctx context.Context, q ossConfigQueryRower, sha string, size, requesterID int64, cfg ossConfigPayload) (map[string]any, error) {
	var publicID, status string
	var owned bool
	err := q.QueryRow(ctx, `select blueprint.public_id,blueprint.status,blueprint.owner_id=$3
        from blueprints blueprint
		join oss_files file on file.id=blueprint.original_file_id and file.status='active'
		where file.sha256=$1 and file.source_hash_verified and coalesce(nullif(file.source_size_bytes,0),file.size_bytes)=$2
		  and ($4::text='' or (file.bucket=$4 and file.region=$5 and `+userFileStorageEndpoint+`=$6)) and `+ossCommittedSourceHashProofSQL+`
		  and blueprint.status<>'deleted'
		  and (blueprint.owner_id=$3 or (file.scan_status in ('clean','trusted_generated') and blueprint.status in ('ready','partial') and blueprint.review_status in ('not_required','approved')))
		order by (blueprint.owner_id=$3) desc,blueprint.created_at asc limit 1 for share of blueprint,file`, sha, size, requesterID, cfg.Bucket, cfg.Region, cfg.Endpoint).Scan(&publicID, &status, &owned)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("find reusable blueprint by hash: %w", err)
	}
	if owned {
		return blueprintReceipt(publicID, status, "owned"), nil
	}
	return blueprintReceipt(publicID, status, "public"), nil
}

func (s *Server) completeBlueprintUpload(ctx context.Context, fileID, ownerID int64, objectKey, originalName, contentType string, size int64, sha string) (map[string]any, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	result, err := s.completeBlueprintUploadTx(ctx, tx, fileID, ownerID, objectKey, originalName, contentType, size, sha)
	if err != nil {
		return nil, err
	}
	return result, tx.Commit(ctx)
}

func int64Value(value any) int64 {
	switch typed := value.(type) {
	case int64:
		return typed
	case int:
		return int64(typed)
	case float64:
		return int64(typed)
	case json.Number:
		result, _ := typed.Int64()
		return result
	default:
		return 0
	}
}

func (s *Server) blueprints(w http.ResponseWriter, r *http.Request) {
	claims := currentClaims(r)
	admin := claimsAllow(claims, "admin.*")
	request, err := parseBlueprintPageRequest(r.URL.Query(), claims.Subject, admin)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	args := []any{claims.Subject, admin}
	where := []string{"b.status <> 'deleted'", "(b.review_status in ('not_required','approved') or b.owner_id=$1 or $2)"}
	if request.Query != "" {
		args = append(args, "%"+request.Query+"%")
		queryArg := len(args)
		where = append(where, fmt.Sprintf(`(b.title ilike $%[1]d or b.description_markdown ilike $%[1]d or b.public_id ilike $%[1]d
			or exists (
				select 1 from blueprint_mods blueprint_mod join mods mod on mod.id=blueprint_mod.mod_id and mod.review_status='approved'
				where blueprint_mod.blueprint_id=b.id and (
					blueprint_mod.source_namespace ilike $%[1]d or mod.slug ilike $%[1]d or mod.project_code ilike $%[1]d or mod.primary_name ilike $%[1]d
					or mod.secondary_name ilike $%[1]d or mod.abbreviation ilike $%[1]d
					or exists (select 1 from mod_identifiers identifier where identifier.mod_id=mod.id and identifier.identifier ilike $%[1]d)
				)
			))`, queryArg))
	}
	orderSQL := catalogOrderSQL(request.Sort, request.Direction, false, 0,
		"b.created_at", "b.updated_at", "b.id", "b.title")
	cursorPredicate, cursorArguments := blueprintCursorPredicateSQL(request.Cursor, len(args)+1)
	args = append(args, cursorArguments...)
	args = append(args, request.Limit+1, request.Offset)
	rows, err := s.db.Query(r.Context(), `select b.id,b.public_id,b.title,b.description_markdown,b.source_format,b.status,b.size_x,b.size_y,b.size_z,
		b.block_count,b.palette_count,b.created_at,b.updated_at,u.public_id,u.username,u.avatar_url,lower(b.title),
		coalesce(popularity.heat_score,0)::text,coalesce(popularity.download_count,0)::text,
		coalesce(popularity.favorite_count,0)::text,coalesce(popularity.bayesian_rating,0)::text,
		coalesce(popularity.rating_count,0),coalesce(popularity.view_count,0)::text,
		coalesce(popularity.comment_count,0)::text,coalesce((select public_id from oss_files where id=b.cover_file_id),'')
 from blueprints b join users u on u.id=b.owner_id
		left join public_routes popularity_route on popularity_route.entity_type='blueprint' and popularity_route.internal_id=b.id
		left join content_popularity_stats popularity on popularity.object_route_id=popularity_route.id
		where `+strings.Join(where, " and ")+` `+cursorPredicate+`
		order by `+orderSQL+` limit $`+strconv.Itoa(len(args)-1)+` offset $`+strconv.Itoa(len(args)), args...)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取蓝图库失败")
		return
	}
	defer rows.Close()
	listRows := make([]blueprintPageRow, 0, request.Limit+1)
	blueprintIDs := make([]int64, 0)
	for rows.Next() {
		var item blueprintPageRow
		if err = rows.Scan(&item.InternalID, &item.PublicID, &item.Title, &item.Description, &item.Format, &item.Status,
			&item.SizeX, &item.SizeY, &item.SizeZ, &item.BlockCount, &item.PaletteCount, &item.CreatedAt, &item.UpdatedAt,
			&item.UploaderPublicID, &item.Username, &item.Avatar, &item.SortName, &item.Heat, &item.Downloads,
			&item.Favorites, &item.Rating, &item.RatingCount, &item.Views, &item.Comments, &item.CoverVersion); err != nil {
			writeError(w, http.StatusInternalServerError, "解析蓝图库失败")
			return
		}
		listRows = append(listRows, item)
	}
	if err = rows.Err(); err != nil {
		writeError(w, http.StatusInternalServerError, "读取蓝图库失败")
		return
	}
	rows.Close()
	hasMore := len(listRows) > request.Limit
	nextCursor := ""
	if hasMore {
		listRows = listRows[:request.Limit]
		nextCursor = blueprintSQLPageCursor(request, listRows[len(listRows)-1])
	}
	for _, item := range listRows {
		blueprintIDs = append(blueprintIDs, item.InternalID)
	}
	requiredMods, err := s.blueprintRequiredModsByID(r.Context(), blueprintIDs)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取蓝图所需模组失败")
		return
	}
	items := make([]map[string]any, 0, len(listRows))
	ossCfg := s.ossConfigFromSettings(r.Context())
	avatarURLs := make([]string, len(listRows))
	for index, item := range listRows {
		avatarURLs[index] = item.Avatar
	}
	avatarURLs, err = s.resolveStoredOSSImageURLsWithConfig(r.Context(), ossCfg, avatarURLs)
	if err != nil {
		writeError(w, http.StatusBadGateway, "failed to generate blueprint uploader avatar URL")
		return
	}
	for index, item := range listRows {
		item.Avatar = avatarURLs[index]
		items = append(items, map[string]any{"id": item.PublicID, "title": item.Title, "description": item.Description, "sourceFormat": item.Format, "status": item.Status,
			"size": []int{item.SizeX, item.SizeY, item.SizeZ}, "blockCount": item.BlockCount, "paletteCount": item.PaletteCount, "createdAt": item.CreatedAt, "updatedAt": item.UpdatedAt,
			"coverUrl": blueprintCoverPath(item.PublicID, item.CoverVersion), "requiredMods": requiredMods[item.InternalID],
			"uploader": map[string]any{"id": item.UploaderPublicID, "username": item.Username, "avatarUrl": item.Avatar}})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"items": items, "limit": request.Limit, "offset": request.Offset,
		"hasMore": hasMore, "nextCursor": nextCursor,
	})
}

func (s *Server) blueprintRequiredModsByID(ctx context.Context, blueprintIDs []int64) (map[int64][]blueprintRequiredMod, error) {
	result := make(map[int64][]blueprintRequiredMod, len(blueprintIDs))
	for _, blueprintID := range blueprintIDs {
		result[blueprintID] = []blueprintRequiredMod{}
	}
	if len(blueprintIDs) == 0 {
		return result, nil
	}
	ossCfg := s.ossConfigFromSettings(ctx)
	rows, err := s.db.Query(ctx, `select blueprint_mod.blueprint_id,mod.project_code,mod.slug,mod.primary_name,mod.secondary_name,
		primary_identifier.identifier,mod.icon_url,array_agg(distinct blueprint_mod.source_namespace order by blueprint_mod.source_namespace)
		from blueprint_mods blueprint_mod join mods mod on mod.id=blueprint_mod.mod_id and mod.review_status='approved'
		join lateral (select identifier.identifier from mod_identifiers identifier where identifier.mod_id=mod.id
			order by identifier.is_primary desc,identifier.display_order,identifier.id limit 1) primary_identifier on true
		where blueprint_mod.blueprint_id=any($1::bigint[])
		group by blueprint_mod.blueprint_id,mod.id,mod.project_code,mod.slug,mod.primary_name,mod.secondary_name,primary_identifier.identifier,mod.icon_url
		order by blueprint_mod.blueprint_id,lower(mod.primary_name),mod.slug`, blueprintIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var blueprintID int64
		var mod blueprintRequiredMod
		if err = rows.Scan(&blueprintID, &mod.ProjectCode, &mod.SiteID, &mod.PrimaryName, &mod.SecondaryName,
			&mod.ModID, &mod.IconURL, &mod.Namespaces); err != nil {
			return nil, err
		}
		result[blueprintID] = append(result[blueprintID], mod)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	iconURLs := make([]string, 0)
	for _, blueprintID := range blueprintIDs {
		for _, mod := range result[blueprintID] {
			iconURLs = append(iconURLs, mod.IconURL)
		}
	}
	iconURLs, err = s.resolveStoredOSSImageURLsWithConfig(ctx, ossCfg, iconURLs)
	if err != nil {
		return nil, err
	}
	urlIndex := 0
	for _, blueprintID := range blueprintIDs {
		mods := result[blueprintID]
		for index := range mods {
			mods[index].IconURL = iconURLs[urlIndex]
			urlIndex++
		}
		result[blueprintID] = mods
	}
	return result, nil
}

func (s *Server) blueprintDetail(w http.ResponseWriter, r *http.Request) {
	publicID := strings.ToLower(strings.TrimSpace(r.PathValue("publicId")))
	claims := currentClaims(r)
	admin := claimsAllow(claims, "admin.*")
	var blueprintID, ownerID int64
	var publishedRevision string
	var materialCount int
	var coverPublicID, title, description, format, status, reviewStatus, normalizedKey, coverKey, coverSource, lastError, uploaderPublicID, username, avatar string
	var sizeX, sizeY, sizeZ, paletteCount, entityCount, dataVersion int
	var blockCount int64
	var createdAt, updatedAt time.Time
	err := s.db.QueryRow(r.Context(), `select b.id,b.owner_id,b.title,b.description_markdown,b.source_format,b.status,b.review_status,
		case when exists(select from oss_files file where file.id=b.normalized_file_id and file.object_key=b.normalized_object_key
  and file.source='blueprint_normalized' and `+trustedBlueprintFileSQL+`)
  and exists(select from oss_files original where `+liveBlueprintOriginalSQL+`)
  then b.normalized_object_key else '' end,b.cover_object_key,coalesce(cover.source,''),coalesce(cover.public_id,''),b.size_x,b.size_y,b.size_z,b.block_count,b.palette_count,b.entity_count,b.data_version,case when b.owner_id=$2 or $3 then b.last_error else '' end,b.created_at,b.updated_at,
		u.public_id,u.username,u.avatar_url,coalesce((select public_id from content_revisions where id=b.published_revision_id),''),
 (select count(*) from blueprint_materials where blueprint_id=b.id) from blueprints b join users u on u.id=b.owner_id
		left join oss_files cover on cover.id=b.cover_file_id where b.public_id=$1 and b.status<>'deleted'
		and (b.review_status in ('not_required','approved') or b.owner_id=$2 or $3)`, publicID, claims.Subject, admin).
		Scan(&blueprintID, &ownerID, &title, &description, &format, &status, &reviewStatus, &normalizedKey, &coverKey, &coverSource, &coverPublicID, &sizeX, &sizeY, &sizeZ, &blockCount, &paletteCount, &entityCount, &dataVersion, &lastError, &createdAt, &updatedAt, &uploaderPublicID, &username, &avatar, &publishedRevision, &materialCount)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "蓝图不存在")
		return
	}
	if err != nil {
		logBlueprintReadFailure(publicID, "detail", err)
		writeError(w, http.StatusInternalServerError, "读取蓝图失败")
		return
	}
	avatar, err = s.resolveStoredOSSObjectAccessURL(r.Context(), avatar)
	if err != nil {
		writeError(w, http.StatusBadGateway, "failed to generate blueprint uploader avatar URL")
		return
	}
	variants, err := s.blueprintVariants(r.Context(), blueprintID)
	if err != nil {
		logBlueprintReadFailure(publicID, "variants", err)
		writeError(w, http.StatusInternalServerError, "读取蓝图格式失败")
		return
	}
	limit, valid := parsePageLimit(r.URL.Query().Get("materialLimit"), 50, 100)
	offset, ok := parseBoundedOffset(r.URL.Query().Get("materialOffset"), 8192)
	if !ok || !valid {
		writeError(w, 400, "invalid material pagination")
		return
	}
	materials, err := s.blueprintMaterialPage(r.Context(), blueprintID, normalizeExportContentLocale(r.URL.Query().Get("locale")), limit, offset)
	if err != nil {
		logBlueprintReadFailure(publicID, "materials", err)
		writeError(w, http.StatusInternalServerError, "读取蓝图方块统计失败")
		return
	}
	assetRevisions, err := s.blueprintAssetRevisions(r.Context(), blueprintID)
	if err != nil {
		logBlueprintReadFailure(publicID, "asset_revisions", err)
		writeError(w, http.StatusInternalServerError, "读取蓝图资源版本失败")
		return
	}
	requiredModsByID, err := s.blueprintRequiredModsByID(r.Context(), []int64{blueprintID})
	if err != nil {
		logBlueprintReadFailure(publicID, "required_mods", err)
		writeError(w, http.StatusInternalServerError, "读取蓝图所需模组失败")
		return
	}
	writeLimitedPage(w, map[string]any{
		"publishedRevisionId": publishedRevision, "materialCount": materialCount, "materialOffset": offset, "materialLimit": limit, "materialsHasMore": offset+len(materials) < materialCount,
		"id": publicID, "title": title, "description": description, "sourceFormat": format, "status": status, "reviewStatus": reviewStatus, "lastError": lastError,
		"size": []int{sizeX, sizeY, sizeZ}, "blockCount": blockCount, "paletteCount": paletteCount, "entityCount": entityCount, "dataVersion": dataVersion,
		"createdAt": createdAt, "updatedAt": updatedAt, "canEdit": claims.Subject == ownerID || admin,
		"uploader": map[string]any{"id": uploaderPublicID, "username": username, "avatarUrl": avatar},
		"variants": variants, "materials": materials, "requiredMods": requiredModsByID[blueprintID], "assetRevisions": assetRevisions, "renderAvailable": normalizedKey != "",
		"coverUrl": blueprintCoverPath(publicID, coverPublicID), "coverFileId": coverPublicID, "coverGenerated": isGeneratedBlueprintCover(coverSource, coverKey),
	}, maxCatalogResponseBytes)
}

func isGeneratedBlueprintCover(source, key string) bool {
	if source == "blueprint_generated_cover" {
		return true
	}
	return strings.Contains(key, "/cover/generated-") && (source == "" || source == "upload")
}

func (s *Server) blueprintAssetRevisions(ctx context.Context, blueprintID int64) ([]map[string]any, error) {
	rows, err := s.db.Query(ctx, `with namespaces as (
		select distinct split_part(block_id,':',1) namespace from blueprint_materials where blueprint_id=$1
	)
 select distinct on (r.source_namespace) r.id::text,m.slug,r.source_namespace
 from namespaces n join catalog_import_revisions r on r.source_namespace=n.namespace
 join mods m on m.id=r.mod_id and m.review_status='approved'
 join mod_content_versions version on version.id=r.target_version_id and version.mod_id=m.id and version.status='active'
 where r.is_active and r.status in ('ready','partial') and r.source_kind<>'iconexporter'
 order by r.source_namespace,coalesce(r.activated_at,r.created_at) desc,r.id desc`, blueprintID)
	if err != nil {
		return nil, fmt.Errorf("query blueprint asset revisions: %w", err)
	}
	defer rows.Close()
	result := make([]map[string]any, 0)
	for rows.Next() {
		var revisionID, siteID string
		var namespace string
		if err = rows.Scan(&revisionID, &siteID, &namespace); err != nil {
			return nil, fmt.Errorf("scan blueprint asset revision: %w", err)
		}
		result = append(result, map[string]any{"id": revisionID, "siteId": siteID, "namespace": namespace, "manifestVersion": revisionID, "paths": []string{}})
	}
	if err = rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate blueprint asset revisions: %w", err)
	}
	return result, nil
}

func (s *Server) blueprintVariants(ctx context.Context, blueprintID int64) ([]map[string]any, error) {
	rows, err := s.db.Query(ctx, `select v.public_id,v.format,v.original,v.recommended,v.status,v.original_name,v.content_type,v.size_bytes,v.sha256,v.created_at
from blueprint_variants v join blueprints b on b.id=v.blueprint_id
where v.blueprint_id=$1 and (v.status<>'ready' or (
 exists(select from oss_files original where `+liveBlueprintOriginalSQL+`)
 and exists(select from oss_files file where file.id=v.file_id and file.object_key=v.object_key
 and file.stored_sha256=v.sha256 and file.size_bytes=v.size_bytes and `+trustedBlueprintFileSQL+`)))
order by v.original desc,v.recommended desc,v.created_at`, blueprintID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]map[string]any, 0)
	for rows.Next() {
		var size int64
		var id, format, status, name, contentType, sha string
		var original, recommended bool
		var createdAt time.Time
		if err = rows.Scan(&id, &format, &original, &recommended, &status, &name, &contentType, &size, &sha, &createdAt); err != nil {
			return nil, err
		}
		billing := "system"
		if original {
			billing = "owner"
		}
		result = append(result, map[string]any{"id": id, "format": format, "chargedTo": billing, "original": original, "recommended": recommended, "status": status, "originalName": name, "contentType": contentType, "sizeBytes": size, "sha256": sha, "createdAt": createdAt})
	}
	return result, rows.Err()
}

func (s *Server) blueprintMaterialRows(ctx context.Context, blueprintID int64, locale string) ([]map[string]any, error) {
	return s.blueprintMaterialPage(ctx, blueprintID, locale, 50, 0)
}
func (s *Server) blueprintMaterialPage(ctx context.Context, blueprintID int64, locale string, limit, offset int) ([]map[string]any, error) {
	rows, err := s.db.Query(ctx, `select block_state,block_id,properties,block_count from blueprint_materials where blueprint_id=$1 order by block_count desc,block_state limit $2 offset $3`, blueprintID, limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type materialRow struct {
		state, blockID string
		properties     map[string]string
		count          int64
	}
	materialRows := make([]materialRow, 0)
	for rows.Next() {
		var state, blockID string
		var properties []byte
		var count int64
		if err = rows.Scan(&state, &blockID, &properties, &count); err != nil {
			return nil, err
		}
		var propertyMap map[string]string
		if err = json.Unmarshal(properties, &propertyMap); err != nil {
			return nil, fmt.Errorf("decode blueprint material properties %s: %w", blockID, err)
		}
		if propertyMap == nil {
			propertyMap = map[string]string{}
		}
		materialRows = append(materialRows, materialRow{state: state, blockID: blockID, properties: propertyMap, count: count})
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	namespaceSet := make(map[string]struct{}, len(materialRows))
	namespaces := make([]string, 0, len(materialRows))
	for _, row := range materialRows {
		namespaces = appendBlueprintMaterialNamespace(namespaces, namespaceSet, row.blockID)
	}
	revisions := make(map[string]string, len(namespaces))
	if len(namespaces) > 0 {
		revisionRows, revisionErr := s.db.Query(ctx, blueprintMaterialRevisionSQL, namespaces)
		if revisionErr != nil {
			return nil, fmt.Errorf("query blueprint material revisions: %w", revisionErr)
		}
		defer revisionRows.Close()
		for revisionRows.Next() {
			var namespace, revisionID string
			if err = revisionRows.Scan(&namespace, &revisionID); err != nil {
				return nil, fmt.Errorf("scan blueprint material revision: %w", err)
			}
			revisions[namespace] = revisionID
		}
		if err = revisionRows.Err(); err != nil {
			return nil, fmt.Errorf("iterate blueprint material revisions: %w", err)
		}
		revisionRows.Close()
	}
	keys := make([]exportResourceKey, 0, len(materialRows))
	for _, row := range materialRows {
		namespace := strings.SplitN(row.blockID, ":", 2)[0]
		if revisionID := revisions[namespace]; revisionID != "" {
			keys = append(keys, exportResourceKey{RevisionID: revisionID, ResourceID: row.blockID, Kind: "block"})
		}
	}
	resolved, err := s.resolveExportResourceNames(ctx, keys, []string{locale, "zh_cn", "en_us"})
	if err != nil {
		return nil, fmt.Errorf("resolve blueprint material resources: %w", err)
	}
	result := make([]map[string]any, 0, len(materialRows))
	for _, row := range materialRows {
		namespace := strings.SplitN(row.blockID, ":", 2)[0]
		revisionID := revisions[namespace]
		source := resolved[exportResourceKey{RevisionID: revisionID, ResourceID: row.blockID, Kind: "block"}]
		name := source.Names[locale]
		if name == "" {
			name = source.Names["zh_cn"]
		}
		if name == "" {
			name = source.Names["en_us"]
		}
		if name == "" {
			name = row.blockID
		}
		result = append(result, map[string]any{"state": row.state, "blockId": row.blockID, "properties": row.properties, "count": row.count,
			"name": name, "names": map[string]string{locale: source.Names[locale]}, "iconPath": source.IconPath, "previewPath": source.PreviewPath,
			"sourceRevisionId": source.RevisionID, "sourceModSiteId": source.ModSiteID,
			"sourceVersionPublicId": source.VersionPublicID, "detailUrl": canonicalResourceDetailURL(source),
			"publicId": source.PublicID})
	}
	return result, nil
}

func blueprintCoverPath(publicID, version string) string {
	url := "/api/v1/blueprints/" + publicID + "/cover"
	if version != "" {
		url += "?v=" + version
	}
	return url
}

func (s *Server) blueprintCover(w http.ResponseWriter, r *http.Request) {
	s.blueprintPreview(w, r, true)
}
func (s *Server) blueprintRenderData(w http.ResponseWriter, r *http.Request) {
	s.blueprintPreview(w, r, false)
}

func (s *Server) blueprintPreview(w http.ResponseWriter, r *http.Request, cover bool) {
	publicID := strings.ToLower(strings.TrimSpace(r.PathValue("publicId")))
	claims := currentClaims(r)
	w.Header().Set("Cache-Control", "private, no-store")
	var asset verifiedPreview
	var reviewStatus string
	sql := `select file.object_key,file.content_type,file.size_bytes,file.stored_sha256,file.bucket,` + userFileStorageEndpoint + `,file.region,b.review_status from blueprints b ` + liveBlueprintSourceSQL
	if cover {
		sql += ` join oss_files file on file.id=b.cover_file_id and file.object_key=b.cover_object_key
 where b.status<>'deleted' and ` + trustedRasterFileSQL
	} else {
		sql += ` join oss_files file on file.id=b.normalized_file_id and file.object_key=b.normalized_object_key
 where b.status in ('ready','partial') and file.source='blueprint_normalized' and file.content_type='application/json' `
	}
	sql += ` and ` + trustedBlueprintFileSQL + ` and b.public_id=$1 and (b.review_status in ('not_required','approved') or b.owner_id=$2 or $3)`
	err := s.db.QueryRow(r.Context(), sql, publicID, claims.Subject, claimsAllow(claims, "admin.*")).Scan(&asset.key, &asset.kind, &asset.size, &asset.hash, &asset.bucket, &asset.endpoint, &asset.region, &reviewStatus)
	if errors.Is(err, pgx.ErrNoRows) {
		if cover {
			w.WriteHeader(204)
		} else {
			writeError(w, 404, "蓝图渲染数据尚未就绪")
		}
		return
	}
	if err != nil {
		if cover {
			logBlueprintReadFailure(publicID, "cover", err)
		} else {
			logBlueprintReadFailure(publicID, "render_data", err)
		}
		writeError(w, 500, "读取蓝图预览失败")
		return
	}
	setBlueprintPreviewCacheControl(w, reviewStatus, "public, no-cache, must-revalidate")
	s.streamVerifiedPreview(w, r, asset)
}

func setBlueprintPreviewCacheControl(w http.ResponseWriter, reviewStatus, publicValue string) {
	switch strings.ToLower(strings.TrimSpace(reviewStatus)) {
	case "approved", "not_required":
		w.Header().Set("Cache-Control", publicValue)
	default:
		w.Header().Set("Cache-Control", "private, no-store")
		w.Header().Add("Vary", "Authorization")
		w.Header().Add("Vary", "Cookie")
	}
}

type blueprintUpdateRequest struct {
	BaseRevisionID  *string                   `json:"baseRevisionId"`
	CoverFileID     string                    `json:"coverFileId,omitempty"`
	ExpectedCoverID *string                   `json:"expectedCoverFileId,omitempty"`
	Title           string                    `json:"title"`
	Description     string                    `json:"description"`
	Reason          string                    `json:"reason,omitempty"`
	DefaultLocale   string                    `json:"defaultLocale"`
	Localizations   []catalogLocalizationEdit `json:"localizations"`
}

func (s *Server) updateBlueprint(w http.ResponseWriter, r *http.Request) {
	publicID := strings.ToLower(strings.TrimSpace(r.PathValue("publicId")))
	var request blueprintUpdateRequest
	if err := decodeJSON(r, &request); err != nil {
		writeError(w, http.StatusBadRequest, "请求格式不正确")
		return
	}
	replaceLocalizations := request.Localizations != nil
	if replaceLocalizations {
		var localizationErr error
		request.DefaultLocale, request.Localizations, localizationErr = normalizeCatalogLocalizations(request.DefaultLocale, request.Localizations)
		if localizationErr != nil || requireCatalogCreateDefaultLocalization(request.DefaultLocale, request.Localizations) != nil {
			writeError(w, http.StatusBadRequest, "the default language must have a localized blueprint name")
			return
		}
		for _, localization := range request.Localizations {
			if localization.Locale == request.DefaultLocale {
				request.Title = localization.Name
				request.Description = localization.ContentMarkdown
				break
			}
		}
	}
	request.Title = strings.TrimSpace(request.Title)
	if request.Title == "" || len([]rune(request.Title)) > 120 {
		writeError(w, http.StatusBadRequest, "蓝图名称不能为空且不能超过 120 个字符")
		return
	}
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "保存蓝图失败")
		return
	}
	defer tx.Rollback(r.Context())
	if _, err = tx.Exec(r.Context(), `select pg_advisory_xact_lock(hashtext($1))`, "blueprint:"+publicID); err != nil {
		writeError(w, http.StatusInternalServerError, "Lock blueprint revision failed")
		return
	}
	var blueprintID, ownerID int64
	var coverFileID, coverKey, forcedReason string
	var baseRevisionID *int64
	var uploading bool
	if err = tx.QueryRow(r.Context(), `select id,owner_id,coalesce((select public_id from oss_files where id=blueprints.cover_file_id),''),cover_object_key,published_revision_id,forced_review_reason,status='uploading' from blueprints where public_id=$1 and status<>'deleted' for update`, publicID).
		Scan(&blueprintID, &ownerID, &coverFileID, &coverKey, &baseRevisionID, &forcedReason, &uploading); errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusForbidden, "没有权限编辑该蓝图")
		return
	} else if err != nil {
		writeError(w, http.StatusInternalServerError, "读取蓝图版本失败")
		return
	}
	actor, ok := requireCurrentWriteActor(w, r, tx)
	if !ok {
		return
	}
	if actor.Subject != ownerID && !claimsAllow(actor, "admin.*") {
		writeError(w, http.StatusForbidden, "没有权限编辑该蓝图")
		return
	}
	if uploading {
		writeAPIError(w, 409, "BLUEPRINT_UPLOAD_INCOMPLETE", "complete the upload before editing metadata", 0, nil)
		return
	}
	var published string
	if baseRevisionID != nil {
		if err = tx.QueryRow(r.Context(), `select public_id from content_revisions where id=$1`, *baseRevisionID).Scan(&published); err != nil {
			reviewReadError(w, err, "blueprint revision")
			return
		}
	}
	if request.BaseRevisionID == nil || *request.BaseRevisionID != published {
		writeAPIError(w, 409, "BLUEPRINT_METADATA_CHANGED", "reload blueprint metadata before saving", 0, map[string]string{"publishedRevisionId": published})
		return
	}
	if request.CoverFileID == "" {
		request.ExpectedCoverID = nil
	}
	if request.CoverFileID != "" {
		if request.ExpectedCoverID == nil || *request.ExpectedCoverID != coverFileID {
			writeError(w, 409, "blueprint cover changed")
			return
		}
		candidate, coverErr := resolveTrustedRasterOSSFilePublicID(r.Context(), tx, request.CoverFileID, ossRasterBindingScope{UploaderID: ownerID})
		var purpose string
		if coverErr != nil || actor.Subject != ownerID || tx.QueryRow(r.Context(), `select source from oss_files where id=$1 for share`, candidate.ID).Scan(&purpose) != nil || purpose != "blueprint_cover:"+publicID {
			writeError(w, 422, "invalid blueprint cover")
			return
		}
		coverFileID, coverKey = candidate.PublicID, candidate.ObjectKey
	}
	snapshotValue := blueprintContentSnapshot{PublicID: publicID, ExpectedCoverID: request.ExpectedCoverID, Title: request.Title, Description: request.Description, CoverFileID: coverFileID, CoverKey: coverKey,
		DefaultLocale: request.DefaultLocale, Localizations: request.Localizations, ReplaceLocalizations: replaceLocalizations}
	snapshot, _ := json.Marshal(snapshotValue)
	var latestRevisionSource string
	latestRevisionErr := tx.QueryRow(r.Context(), `select source from content_revisions where aggregate_type='blueprint' and aggregate_key=$1 order by revision_no desc limit 1`, publicID).Scan(&latestRevisionSource)
	if latestRevisionErr != nil && !errors.Is(latestRevisionErr, pgx.ErrNoRows) {
		writeError(w, http.StatusInternalServerError, "Read blueprint revision failed")
		return
	}
	initialSubmission := baseRevisionID == nil || errors.Is(latestRevisionErr, pgx.ErrNoRows) || latestRevisionSource == "blueprint_upload"
	reviewConfig := loadReviewConfig(r.Context(), tx)
	reviewRequired := reviewConfig.BlueprintEdit
	reason := strings.TrimSpace(request.Reason)
	if reason == "" {
		reason = "Blueprint information update"
	}
	operation := "edit"
	if initialSubmission {
		reviewRequired = reviewConfig.BlueprintCreate
		if strings.TrimSpace(request.Reason) == "" {
			reason = "New blueprint"
		}
		operation = "create"
		if err = withdrawPendingContentRequestsTx(r.Context(), tx, "blueprint", publicID, actor.Subject, r); err != nil {
			writeError(w, http.StatusInternalServerError, "Replace blueprint draft failed")
			return
		}
	}
	reviewRequired = reviewRequired && !claimsAllow(actor, "admin.*")
	if antiAbuseModerationRequired(r) || (initialSubmission && forcedReason != "") {
		if initialSubmission && forcedReason == "" {
			if _, err = tx.Exec(r.Context(), `update blueprints set forced_review_reason='anti_abuse:metadata' where id=$1`, blueprintID); err != nil {
				writeError(w, 503, "failed to persist review decision")
				return
			}
		}
		reviewRequired = true
	}
	status := "approved"
	if reviewRequired {
		status = "pending"
	}
	created, err := createContentRevisionTx(r.Context(), tx, createContentRevisionParams{
		EntityType: "blueprint", EntityID: blueprintID, AggregateType: "blueprint", AggregateKey: publicID, BaseRevision: baseRevisionID, Snapshot: snapshot,
		Reason: reason, ActorID: actor.Subject, Status: status, Source: "blueprint_metadata",
		Metadata: map[string]any{"blueprintId": publicID, "title": request.Title, "operation": operation}, Request: r,
	})
	if err != nil {
		if errors.Is(err, errReviewInProgress) {
			writeError(w, http.StatusConflict, errReviewInProgress.Error())
			return
		}
		writeError(w, http.StatusInternalServerError, "创建蓝图修订失败")
		return
	}
	if reviewRequired {
		if _, err = tx.Exec(r.Context(), `update blueprints set review_status=case when published_revision_id is null then 'pending' else review_status end,updated_at=now() where id=$1`, blueprintID); err != nil {
			writeError(w, http.StatusInternalServerError, "提交蓝图审核失败")
			return
		}
	} else if err = applyBlueprintContentSnapshotTx(r.Context(), tx, blueprintID, created.RevisionID, actor.Subject, snapshotValue); err != nil {
		writeError(w, http.StatusInternalServerError, "保存蓝图失败")
		return
	}
	if err = enqueueRequestActivityTx(r, tx); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to persist project activity")
		return
	}
	if err = tx.Commit(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, "保存蓝图失败")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"updated": !reviewRequired, "reviewRequired": reviewRequired, "revisionId": created.RevisionPublicID})
}

func applyBlueprintContentSnapshotTx(ctx context.Context, tx pgx.Tx, blueprintID, revisionID, actorID int64, snapshot blueprintContentSnapshot) error {
	var coverFileID *int64
	if snapshot.ExpectedCoverID != nil {
		var valid bool
		if err := tx.QueryRow(ctx, `select coalesce((select public_id from oss_files where id=b.cover_file_id),'')=$2 and b.public_id=$3 and exists(select from oss_files f where f.public_id=$4 and f.source='blueprint_cover:'||b.public_id and f.uploader_id=b.owner_id and f.object_key=$5 and f.status='active' and f.scan_status in ('clean','trusted_generated')) from blueprints b where b.id=$1 and b.status<>'deleted' for update`, blueprintID, *snapshot.ExpectedCoverID, snapshot.PublicID, snapshot.CoverFileID, snapshot.CoverKey).Scan(&valid); err != nil {
			return err
		}
		if !valid {
			return errReusableBlueprintCoverChanged
		}
	}
	if snapshot.CoverFileID != "" {
		var existingID int64
		var existingKey string
		err := tx.QueryRow(ctx, `select file.id,file.object_key
			from blueprints blueprint join oss_files file on file.id=blueprint.cover_file_id
			where blueprint.id=$1 and file.public_id=$2 and file.status='active'
			  and file.scan_status in ('clean','trusted_generated')
			  and lower(trim(split_part(file.content_type,';',1)))=any($3::text[])
			for update of file`, blueprintID, snapshot.CoverFileID, safeRasterContentTypes).Scan(&existingID, &existingKey)
		if err == nil {
			coverFileID = &existingID
			snapshot.CoverKey = existingKey
		} else {
			if !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			file, resolveErr := resolveTrustedRasterOSSFilePublicID(ctx, tx, snapshot.CoverFileID, ossRasterBindingScope{UploaderID: actorID})
			if resolveErr != nil {
				return resolveErr
			}
			coverFileID = &file.ID
			snapshot.CoverKey = file.ObjectKey
		}
	}
	command, err := tx.Exec(ctx, `update blueprints set title=$2,description_markdown=$3,cover_file_id=$4,cover_object_key=$5,
		published_revision_id=$6,review_status='approved',updated_at=now() where id=$1`, blueprintID, snapshot.Title,
		snapshot.Description, coverFileID, snapshot.CoverKey, revisionID)
	if err != nil || command.RowsAffected() != 1 {
		if err != nil {
			return err
		}
		return errors.New("blueprint was not updated")
	}
	if !snapshot.ReplaceLocalizations {
		return nil
	}
	return replaceOwnedAssetLocalizationsTx(ctx, tx, "blueprint", blueprintID, revisionID, actorID, snapshot.DefaultLocale, snapshot.Localizations)
}

func (s *Server) convertBlueprint(w http.ResponseWriter, r *http.Request) {
	publicID := strings.ToLower(strings.TrimSpace(r.PathValue("publicId")))
	var request struct {
		Format string `json:"format"`
	}
	if err := decodeJSON(r, &request); err != nil {
		writeError(w, http.StatusBadRequest, "请求格式不正确")
		return
	}
	format := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(request.Format)), ".")
	if format != "nbt" && format != "schem" && format != "litematic" {
		writeError(w, http.StatusBadRequest, "目前支持转换为 nbt、schem 或 litematic")
		return
	}
	ctx := r.Context()
	tx, err := s.db.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "创建转换任务失败")
		return
	}
	defer tx.Rollback(ctx)
	var blueprintID, ownerID int64
	var reviewStatus string
	var sourceFormat string
	err = tx.QueryRow(ctx, `select id,owner_id,review_status,source_format from blueprints
		where public_id=$1 and status in ('ready','partial') for no key update`, publicID).Scan(&blueprintID, &ownerID, &reviewStatus, &sourceFormat)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusConflict, "蓝图尚未准备完成")
		return
	}
	if err != nil {
		logBlueprintReadFailure(publicID, "conversion", err)
		writeError(w, http.StatusInternalServerError, "读取蓝图格式失败")
		return
	}
	actor, ok := requireCurrentWriteActor(w, r, tx)
	if !ok {
		return
	}
	if reviewStatus != "approved" && reviewStatus != "not_required" && ownerID != actor.Subject && !claimsAllow(actor, "admin.*") {
		writeError(w, http.StatusConflict, "蓝图尚未准备完成")
		return
	}
	if sourceFormat == "schematic" {
		writeAPIError(w, 422, "BLUEPRINT_LEGACY_UNMAPPED", "legacy block states have no verified modern mapping", 0, nil)
		return
	}
	cfg, configErr := s.ossConfigFromSettingsStrictWithQueryer(ctx, tx)
	if configErr != nil || !cfg.Enabled {
		writeError(w, 503, "storage unavailable")
		return
	}
	if _, e := resolveBlueprintInput(ctx, tx, blueprintID, cfg, false, true); e != nil {
		if errors.Is(e, errBlueprintJobWithdrawn) {
			writeAPIError(w, 409, "BLUEPRINT_FILE_UNAVAILABLE", "blueprint source unavailable", 0, nil)
		} else {
			writeError(w, 503, "storage unavailable")
		}
		return
	}
	// A conversion worker publishes its variant under the same blueprint lock.
	// Read it in a new statement after the lock wait so the committed variant is visible.
	var existingID string
	err = tx.QueryRow(ctx, `select v.public_id from blueprint_variants v join oss_files file on file.id=v.file_id and file.object_key=v.object_key
 where v.blueprint_id=$1 and v.format=$2 and v.status='ready' and `+trustedBlueprintFileSQL+`
 and file.bucket=$3 and file.region=$4 and `+userFileStorageEndpoint+`=$5 and file.stored_sha256=v.sha256 and file.size_bytes=v.size_bytes
 order by v.original desc,v.created_at,v.public_id limit 1 for share of file`, blueprintID, format, cfg.Bucket, cfg.Region, cfg.Endpoint).Scan(&existingID)
	if err == nil {
		writeJSON(w, http.StatusOK, map[string]any{"status": "ready", "variantId": existingID, "alreadyExists": true})
		return
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		logBlueprintReadFailure(publicID, "conversion", err)
		writeError(w, http.StatusInternalServerError, "读取蓝图格式失败")
		return
	}
	jobID, err := enqueueBlueprintJobTx(ctx, tx, blueprintID, actor.Subject, "convert", format)
	if errors.Is(err, errBlueprintUserJobLimit) {
		writeAPIError(w, http.StatusTooManyRequests, "BLUEPRINT_JOB_CONCURRENCY_LIMIT", "too many blueprint jobs are already active", 60, nil)
		return
	}
	if errors.Is(err, errBlueprintGlobalJobLimit) {
		writeAPIError(w, http.StatusTooManyRequests, "BLUEPRINT_GLOBAL_CONCURRENCY_LIMIT", "the public blueprint conversion queue is at capacity", 60, nil)
		return
	}
	if isBlueprintActiveJobConflict(err) {
		writeAPIError(w, http.StatusConflict, "BLUEPRINT_CONVERSION_ALREADY_QUEUED", "the requested blueprint conversion is already active", 30, nil)
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "创建转换任务失败")
		return
	}
	if err = enqueueRequestActivityTx(r, tx); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to persist blueprint activity")
		return
	}
	if err = tx.Commit(ctx); err != nil {
		writeError(w, http.StatusInternalServerError, "创建转换任务失败")
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"jobId": jobID, "status": "queued"})
}

func isBlueprintActiveJobConflict(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == "idx_blueprint_jobs_active_operation"
}

func (s *Server) retryBlueprint(w http.ResponseWriter, r *http.Request) {
	publicID := strings.ToLower(strings.TrimSpace(r.PathValue("publicId")))
	ctx := r.Context()
	tx, err := s.db.Begin(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "创建重试任务失败")
		return
	}
	defer tx.Rollback(ctx)
	var blueprintID, ownerID int64
	err = tx.QueryRow(ctx, `select id,owner_id from blueprints where public_id=$1 and status<>'deleted' for update`, publicID).Scan(&blueprintID, &ownerID)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusForbidden, "没有权限重试该蓝图")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取蓝图状态失败")
		return
	}
	actor, ok := requireCurrentWriteActor(w, r, tx)
	if !ok {
		return
	}
	if actor.Subject != ownerID && !claimsAllow(actor, "admin.*") {
		writeError(w, http.StatusForbidden, "没有权限重试该蓝图")
		return
	}
	jobID, err := queueBlueprintRetryTx(ctx, tx, blueprintID, actor.Subject)
	if errors.Is(err, errBlueprintNotRetryable) {
		writeError(w, http.StatusConflict, "蓝图不处于可重试状态或已有处理任务")
		return
	}
	if errors.Is(err, errBlueprintUserJobLimit) {
		writeAPIError(w, http.StatusTooManyRequests, "BLUEPRINT_JOB_CONCURRENCY_LIMIT", "too many blueprint jobs are already active", 60, nil)
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "创建重试任务失败")
		return
	}
	if err = enqueueRequestActivityTx(r, tx); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to persist blueprint activity")
		return
	}
	if err = tx.Commit(ctx); err != nil {
		writeError(w, http.StatusInternalServerError, "创建重试任务失败")
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"jobId": jobID, "status": "queued"})
}

func (s *Server) downloadBlueprintVariant(w http.ResponseWriter, r *http.Request) {
	publicID := strings.ToLower(strings.TrimSpace(r.PathValue("publicId")))
	variantID := strings.ToLower(strings.TrimSpace(r.PathValue("variantId")))
	if !validCatalogPublicID(variantID) {
		writeError(w, http.StatusBadRequest, "格式文件 ID 不正确")
		return
	}
	claims := currentClaims(r)
	const parents = ` from blueprint_variants v join blueprints b on b.id=v.blueprint_id `
	const visible = ` where b.public_id=$1 and b.status in ('ready','partial') and v.public_id=$2 and v.status='ready'
		and (b.review_status in ('not_required','approved') or b.owner_id=$3 or $4) `
	args := []any{publicID, variantID, claims.Subject, claimsAllow(claims, "admin.*")}
	cfg, err := s.ossConfigFromSettingsStrictWithQueryer(r.Context(), s.db)
	if err != nil || !cfg.Enabled {
		// Keep hidden and deleted variants indistinguishable from missing ones
		// even during an outage. The normal path checks this in the file query.
		var allowed bool
		if e := s.db.QueryRow(r.Context(), `select exists(select 1`+parents+visible+`)`, args...).Scan(&allowed); e == nil && !allowed {
			writeError(w, http.StatusNotFound, "蓝图格式文件不存在")
			return
		}
		writeError(w, http.StatusServiceUnavailable, "storage unavailable")
		return
	}
	const query = `select file.object_key,b.owner_id,v.original_name,file.id` + parents + liveBlueprintSourceSQL +
		` join oss_files file on file.id=v.file_id and file.object_key=v.object_key` + visible +
		` and ` + trustedBlueprintFileSQL + ` and file.bucket=$5 and file.region=$6 and ` + userFileStorageEndpoint + `=$7 and file.stored_sha256=v.sha256 and file.size_bytes=v.size_bytes`
	args = append(args, cfg.Bucket, cfg.Region, cfg.Endpoint)
	var key, name string
	var owner, id int64
	err = s.db.QueryRow(r.Context(), query, args...).Scan(&key, &owner, &name, &id)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, 404, "蓝图格式文件不存在")
		return
	}
	if err != nil {
		writeError(w, 503, "读取蓝图格式文件失败")
		return
	}
	payload, err := s.prepareOSSFileDownloadWithConfig(r.Context(), cfg, ossPresignRequest{ObjectKey: key}, name)
	if err != nil {
		writeError(w, 502, "failed to sign blueprint download")
		return
	}
	ticketKey, ok := requiredRequestKey(w, r, "")
	if !ok {
		return
	}
	receipt := requestReceipt{claims.Subject, "blueprint.download", ticketKey}
	ctx := withOSSDownloadTransactionHook(r.Context(), func(ctx context.Context, tx pgx.Tx) error {
		if e := s.lockOSSSettingsRevision(ctx, tx, cfg); e != nil {
			return e
		}
		var newKey, newName string
		var newOwner, newID int64
		if e := tx.QueryRow(ctx, query+" for share of b,v,file,original", args...).Scan(&newKey, &newOwner, &newName, &newID); e != nil {
			return e
		}
		if newKey != key || newID != id || newOwner != owner || newName != name {
			return pgx.ErrNoRows
		}
		prior, e := receipt.claim(ctx, tx, []any{publicID, variantID, id, owner})
		if e != nil {
			return e
		}
		if prior != nil {
			return errTicketReplayed
		}
		if e = receipt.complete(ctx, tx, true); e != nil {
			return e
		}
		return s.recordOwnedContentDownloadTx(ctx, tx, "blueprint", publicID, owner, claims.Subject)
	})
	if err = s.commitOSSDownloadTicket(r.WithContext(ctx), key); err != nil {
		if errors.Is(err, errIntentConflict) {
			writeReceiptFailure(w, err)
		} else if errors.Is(err, pgx.ErrNoRows) {
			writeError(w, 409, "blueprint file changed")
		} else {
			writeError(w, 500, "failed to persist OSS download")
		}
		return
	}
	writeJSON(w, 200, payload)
}

func categoryForResourceKind(kind string) string {
	switch kind {
	case "minecraft.item", "minecraft.block":
		return "items"
	case "minecraft.fluid", "mekanism.gas", "mekanism.infusion", "mekanism.pigment", "mekanism.slurry":
		return "ingredients"
	case "minecraft.entity_type":
		return "entities"
	case "minecraft.mob_effect":
		return "effects"
	case "minecraft.enchantment":
		return "enchantments"
	case "minecraft.key_mapping":
		return "keybinds"
	case "minecraft.advancement":
		return "advancements"
	case "minecraft.loot_table":
		return "loot_tables"
	case "minecraft.structure":
		return "structures"
	default:
		return "documents"
	}
}
