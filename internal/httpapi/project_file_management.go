package httpapi

import (
	"errors"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
)

func validateFileMetadata(w http.ResponseWriter, r *http.Request, db minecraftVersionConfigQueryRower, project projectFileContext, request *createProjectFileRequest) bool {
	request.Changelog = strings.TrimSpace(request.Changelog)
	request.DisplayName = strings.TrimSpace(request.DisplayName)
	request.VersionName = strings.TrimSpace(request.VersionName)
	request.ReleaseChannel = strings.ToLower(strings.TrimSpace(request.ReleaseChannel))
	if project.ProjectType == "mod" || project.ProjectType == "modpack" {
		request.Loaders = normalizeLoaders(request.Loaders)
	} else {
		request.Loaders = normalizedSimpleProjectOptions(request.Loaders)
		if !validSimpleProjectOptions(project.ProjectType, request.Loaders, nil, nil) {
			writeError(w, http.StatusBadRequest, "invalid loader for this project type")
			return false
		}
	}
	if request.VersionName == "" || len(request.GameVersions) == 0 || projectFileRequiresLoader(project.ProjectType) && len(request.Loaders) == 0 {
		writeError(w, http.StatusBadRequest, "file, version, game version, and applicable loader are required")
		return false
	}
	if request.ReleaseChannel != "release" && request.ReleaseChannel != "beta" && request.ReleaseChannel != "alpha" {
		writeError(w, http.StatusBadRequest, "invalid release channel")
		return false
	}
	if utf8.RuneCountInString(request.DisplayName) > 200 || utf8.RuneCountInString(request.VersionName) > 120 || len(request.Changelog) > 65536 || strings.ContainsRune(request.DisplayName+request.VersionName+request.Changelog, 0) {
		writeError(w, http.StatusBadRequest, "project file metadata is too long")
		return false
	}
	gameVersions, versionErr := authoritativeMinecraftVersionCodes(r.Context(), db, request.GameVersions, 100)
	if versionErr != nil || len(gameVersions) == 0 {
		if versionErr != nil && !errors.Is(versionErr, errInvalidMinecraftVersionCodes) && !errors.Is(versionErr, errUnknownMinecraftVersionCodes) {
			writeError(w, http.StatusInternalServerError, "failed to load Minecraft version settings")
			return false
		}
		writeError(w, http.StatusBadRequest, "unknown or invalid Minecraft version")
		return false
	}
	request.GameVersions = gameVersions
	return true
}

// Project IDs are globally unique public route IDs. Resolve wildcard priority
// and explicit denials with the same policy used by presign, complete and POST.
func (s *Server) manageableFileProjects(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	q := r.URL.Query()
	limit, ok := parsePageLimit(q.Get("limit"), 30, 100)
	after := q.Get("cursor")
	if !ok || (after != "" && !validCatalogPublicID(after)) {
		writeError(w, 400, "invalid project page")
		return
	}
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, 503, "project listing unavailable")
		return
	}
	defer tx.Rollback(r.Context())
	actor, ok := requireCurrentWriteActor(w, r, tx)
	if !ok {
		return
	}
	const prefix = "project.download.upload."
	all := claimsAllow(actor, prefix+"*")
	exceptions := []string{}
	for _, rule := range actor.PermissionRules {
		id, matched := strings.CutPrefix(rule.Code, prefix)
		if matched && validCatalogPublicID(id) && claimsAllow(actor, rule.Code) != all {
			exceptions = append(exceptions, id)
		}
	}
	if !all && len(exceptions) == 0 {
		writeError(w, 403, "project file upload permission is required")
		return
	}
	rows, err := tx.Query(r.Context(), `select route.entity_type,route.public_id,coalesce(m.slug,pack.slug,p.slug),coalesce(m.review_status,pack.review_status,p.review_status)
 from public_routes route
 left join mods m on route.entity_type='mod' and route.internal_id=m.id
 left join modpacks pack on route.entity_type='modpack' and route.internal_id=pack.id
 left join simple_projects p on route.entity_type=p.project_type and route.internal_id=p.id
 where route.public_id>$1 and (route.public_id=any($2::text[]))<>$3::boolean
 and route.entity_type in ('mod','modpack','plugin','map','resource_pack','shader_pack','datapack','addon')
 and coalesce(m.id,pack.id,p.id) is not null order by route.public_id limit $4`, after, exceptions, all, limit+1)
	if err != nil {
		writeError(w, 500, "failed to read manageable projects")
		return
	}
	defer rows.Close()
	items := []map[string]string{}
	next := ""
	for rows.Next() {
		var kind, id, slug, status string
		if err = rows.Scan(&kind, &id, &slug, &status); err != nil || !claimsAllow(actor, prefix+id) {
			writeError(w, 500, "failed to resolve project access")
			return
		}
		if len(items) == limit {
			next = items[limit-1]["projectId"]
			break
		}
		items = append(items, map[string]string{"projectType": kind, "projectId": id, "slug": slug, "reviewStatus": status, "uploadPermission": prefix + id})
	}
	if err = finishRows(rows); err != nil {
		writeError(w, 500, "failed to read projects")
		return
	}
	writeJSON(w, 200, map[string]any{"items": items, "limit": limit, "hasMore": next != "", "nextCursor": next})
}

func (s *Server) managedProjectFiles(w http.ResponseWriter, r *http.Request, project projectFileContext) {
	page, err := parseProjectFilePageRequest(r.URL.Query(), project)
	if err != nil {
		writeError(w, 400, err.Error())
		return
	}
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, 503, "file listing unavailable")
		return
	}
	defer tx.Rollback(r.Context())
	if !project.requireCurrentUploader(w, r, tx) {
		return
	}
	files, err := internalFilePage(r.Context(), tx, project, page, true)
	if err != nil {
		writeError(w, 500, "failed to read managed files")
		return
	}
	w.Header().Set("Cache-Control", "private, no-store")
	writeBoundedCatalogJSON(w, map[string]any{"items": files.Items, "source": "internal", "canUpload": true, "hasMore": files.HasMore, "nextCursor": files.NextCursor, "limit": page.Limit})
}

type fileMetadataPatch struct {
	DisplayName    *string   `json:"displayName"`
	VersionName    *string   `json:"versionName"`
	ReleaseChannel *string   `json:"releaseChannel"`
	GameVersions   *[]string `json:"gameVersions"`
	Loaders        *[]string `json:"loaders"`
	Changelog      *string   `json:"changelog"`
}

func (s *Server) updateProjectFileMetadata(w http.ResponseWriter, r *http.Request) {
	project, ok := s.authorizeProjectFileUpload(w, r)
	if !ok {
		return
	}
	var patch fileMetadataPatch
	if decodeJSON(r, &patch) != nil || patch == (fileMetadataPatch{}) {
		writeError(w, 400, "missing or invalid metadata")
		return
	}
	ctx := r.Context()
	tx, err := s.db.Begin(ctx)
	if err != nil {
		writeError(w, 503, "file editing unavailable")
		return
	}
	defer tx.Rollback(ctx)
	id := r.PathValue("fileId")
	var m createProjectFileRequest
	var status, filename string
	var mirror bool
	err = tx.QueryRow(ctx, `select display_name,version_name,release_channel,game_versions,loaders,changelog_markdown,status,file_name,mirror_id is not null
 from project_files where public_id=$1 and project_type=$2 and project_internal_id=$3 for update`, id, project.ProjectType, project.ProjectInternalID).Scan(&m.DisplayName, &m.VersionName, &m.ReleaseChannel, &m.GameVersions, &m.Loaders, &m.Changelog, &status, &filename, &mirror)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, 404, "project file not found")
		return
	}
	if err != nil {
		writeError(w, 500, "failed to read project file")
		return
	}
	if !project.requireCurrentUploader(w, r, tx) {
		return
	}
	if mirror || status == "deleted" {
		writeError(w, 409, "archived and mirrored files cannot be edited")
		return
	}
	if patch.DisplayName != nil {
		m.DisplayName = *patch.DisplayName
	}
	if patch.VersionName != nil {
		m.VersionName = *patch.VersionName
	}
	if patch.ReleaseChannel != nil {
		m.ReleaseChannel = *patch.ReleaseChannel
	}
	if patch.GameVersions != nil {
		m.GameVersions = *patch.GameVersions
	}
	if patch.Loaders != nil {
		m.Loaders = *patch.Loaders
	}
	if patch.Changelog != nil {
		m.Changelog = *patch.Changelog
	}
	if !validateFileMetadata(w, r, tx, project, &m) {
		return
	}
	if m.DisplayName == "" {
		m.DisplayName = filename
	}
	_, err = tx.Exec(ctx, `update project_files set display_name=$2,version_name=$3,release_channel=$4,
 game_versions=$5,loaders=$6,changelog_markdown=$7,updated_at=clock_timestamp() where public_id=$1`, id, m.DisplayName, m.VersionName, m.ReleaseChannel, m.GameVersions, m.Loaders, m.Changelog)
	if err == nil {
		_, err = tx.Exec(ctx, `insert into audit_events(aggregate_type,aggregate_key,actor_id,action,ip,user_agent,metadata)
 values('project_file',$1,$2,'update_metadata',$3,$4,jsonb_build_object('projectType',$5::text,'projectId',$6::text))`,
			id, currentClaims(r).Subject, s.requestClientLocation(r).IP, r.UserAgent(), project.ProjectType, project.ProjectID)
	}
	if err != nil || enqueueRequestActivityTx(r, tx) != nil || tx.Commit(ctx) != nil {
		writeError(w, 500, "failed to save project file metadata")
		return
	}
	writeJSON(w, 200, map[string]any{"id": id, "status": status, "displayName": m.DisplayName, "versionName": m.VersionName, "releaseChannel": m.ReleaseChannel, "gameVersions": m.GameVersions, "loaders": m.Loaders, "changelog": m.Changelog})
}
