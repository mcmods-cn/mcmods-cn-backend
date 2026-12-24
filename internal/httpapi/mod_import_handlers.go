package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"mcmods-cn-backend/internal/queue"
)

const modMetadataImportTaskCode = "mod_metadata_import"

type modMetadataImportRequest struct {
	Provider string `json:"provider"`
	URL      string `json:"url"`
}

type modMetadataImportMessage struct {
	JobID string `json:"jobId"`
}

type modMetadataImportJobResponse struct {
	ResultExpired bool            `json:"resultExpired,omitempty"`
	ID            string          `json:"id"`
	ProjectType   string          `json:"projectType"`
	Provider      string          `json:"provider"`
	SourceURL     string          `json:"sourceUrl"`
	Status        string          `json:"status"`
	Progress      int             `json:"progress"`
	Result        json.RawMessage `json:"result,omitempty"`
	Error         string          `json:"error,omitempty"`
	CreatedAt     time.Time       `json:"createdAt"`
	UpdatedAt     time.Time       `json:"updatedAt"`
}

func (s *Server) createModMetadataImport(w http.ResponseWriter, r *http.Request) {
	s.createProjectMetadataImport(w, r, "mod")
}

func (s *Server) createModpackMetadataImport(w http.ResponseWriter, r *http.Request) {
	s.createProjectMetadataImport(w, r, "modpack")
}

func (s *Server) createSimpleProjectMetadataImport(w http.ResponseWriter, r *http.Request) {
	projectType := normalizeSimpleProjectType(r.PathValue("projectType"))
	if projectType == "" {
		writeError(w, http.StatusNotFound, "project type not found")
		return
	}
	claims := currentClaims(r)
	if !claimsAllow(claims, "project.create."+projectType) && !claimsAllow(claims, "admin.*") {
		writeError(w, http.StatusForbidden, "project creation permission is required")
		return
	}
	s.createProjectMetadataImport(w, r, projectType)
}

func (s *Server) getSimpleProjectMetadataImport(w http.ResponseWriter, r *http.Request) {
	projectType := normalizeSimpleProjectType(r.PathValue("projectType"))
	if projectType == "" {
		writeError(w, http.StatusNotFound, "project type not found")
		return
	}
	s.writeProjectMetadataImportJob(w, r, projectType)
}

func (s *Server) createProjectMetadataImport(w http.ResponseWriter, r *http.Request, projectType string) {
	var request modMetadataImportRequest
	if err := decodeJSON(r, &request); err != nil {
		writeError(w, http.StatusBadRequest, "请求格式不正确")
		return
	}
	provider, sourceURL, _, err := parseProjectImportSource(projectType, request.Provider, request.URL)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	cfg, err := s.modImportConfigFromSettings(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取模组数据源配置失败")
		return
	}
	if err = ensureModImportProviderAvailable(cfg, provider); err != nil {
		writeError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	userID := currentClaims(r).Subject
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, 500, "创建模组导入任务失败")
		return
	}
	defer tx.Rollback(r.Context())
	job, reused, err := reserveMetadataImport(r.Context(), tx, userID, projectType, provider, sourceURL)
	if err != nil {
		writeError(w, 500, "创建模组导入任务失败")
		return
	}
	if reused {
		if tx.Commit(r.Context()) != nil {
			writeError(w, 500, "读取导入任务失败")
			return
		}
		skipRequestActivity(r)
		writeJSON(w, 202, job)
		return
	}
	message := modMetadataImportMessage{JobID: job.ID}
	if _, err = queue.EnqueueTx(r.Context(), tx, modMetadataImportTaskCode, "mod.metadata.import.requested", "mod_metadata_import_job", job.ID, r.Header.Get("X-Request-ID"), message); err != nil {
		writeError(w, http.StatusInternalServerError, "模组导入任务可靠入队失败")
		return
	}
	if err = enqueueRequestActivityTx(r, tx); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to persist import activity")
		return
	}
	if err = tx.Commit(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, "创建模组导入任务失败")
		return
	}
	s.writeAppLog(r.Context(), "user_interaction", "info", "create_mod_metadata_import", provider, userID, r, http.StatusAccepted, 0, map[string]any{"jobId": job.ID})
	writeJSON(w, http.StatusAccepted, job)
}

func (s *Server) getModMetadataImport(w http.ResponseWriter, r *http.Request) {
	s.writeProjectMetadataImportJob(w, r, "mod")
}

func (s *Server) getModpackMetadataImport(w http.ResponseWriter, r *http.Request) {
	s.writeProjectMetadataImportJob(w, r, "modpack")
}

func (s *Server) writeProjectMetadataImportJob(w http.ResponseWriter, r *http.Request, projectType string) {
	id := strings.TrimSpace(r.PathValue("jobId"))
	if id == "latest" {
		provider, source := "", ""
		if query := r.URL.Query(); query.Get("url") != "" {
			var err error
			provider, source, _, err = parseProjectImportSource(projectType, query.Get("provider"), query.Get("url"))
			if err != nil {
				writeError(w, 400, err.Error())
				return
			}
		}
		err := s.db.QueryRow(r.Context(), `select public_id from mod_metadata_import_jobs where user_id=$1 and project_type=$2 and ($3='' or (provider=$3 and source_url=$4)) order by created_at desc,id desc limit 1`, currentClaims(r).Subject, projectType, provider, source).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			writeError(w, 404, "模组导入任务不存在")
			return
		}
		if err != nil {
			writeError(w, 503, "读取模组导入任务失败")
			return
		}
	}
	job, err := s.modMetadataImportJob(r.Context(), id, currentClaims(r).Subject, projectType)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "模组导入任务不存在")
		return
	}
	if errors.Is(err, errProviderSourceNotPublic) {
		writeError(w, http.StatusForbidden, "导入来源当前未确认公开，请公开来源或重新导入")
		return
	}
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "读取模组导入任务失败")
		return
	}
	writeJSON(w, http.StatusOK, job)
}

func (s *Server) modMetadataImportJob(ctx context.Context, jobID string, userID int64, projectType string) (modMetadataImportJobResponse, error) {
	var job modMetadataImportJobResponse
	var result []byte
	err := s.db.QueryRow(ctx,
		`select public_id,project_type,provider,source_url,status,progress,coalesce(result,'null'::jsonb),error,created_at,updated_at
		 from mod_metadata_import_jobs where public_id=$1 and user_id=$2 and project_type=$3`,
		jobID, userID, projectType,
	).Scan(&job.ID, &job.ProjectType, &job.Provider, &job.SourceURL, &job.Status, &job.Progress, &result, &job.Error, &job.CreatedAt, &job.UpdatedAt)
	if err != nil {
		return modMetadataImportJobResponse{}, err
	}
	job.ResultExpired = job.Status == "completed" && string(result) == "null"
	if string(result) != "null" {
		// Recheck the live source before exposing a stored result. Shared provider
		// credentials are never authority for this site's importing user.
		if job.Provider == "github" || job.Provider == "modrinth" {
			cfg, err := s.modImportConfigFromSettings(ctx)
			if err != nil {
				return modMetadataImportJobResponse{}, err
			}
			if err = verifyPublicImportSource(ctx, cfg, job.ProjectType, job.Provider, job.SourceURL); err != nil {
				if errors.Is(err, errProviderSourceNotPublic) {
					return modMetadataImportJobResponse{}, errProviderSourceNotPublic
				}
				return modMetadataImportJobResponse{}, errors.New("import source verification is unavailable")
			}
		}
		if simpleProjectTypes[job.ProjectType] {
			result, err = normalizeSimpleProjectImportResultCollections(result)
			if err != nil {
				return modMetadataImportJobResponse{}, err
			}
		}
		job.Result = result
	}
	return job, nil
}

func ensureModImportProviderAvailable(cfg modImportConfig, provider string) error {
	switch provider {
	case "modrinth":
		if !cfg.Modrinth.Enabled {
			return errors.New("modrinth 自动导入已在后台关闭")
		}
	case "curseforge":
		if !cfg.CurseForge.Enabled {
			return errors.New("CurseForge 自动导入已在后台关闭")
		}
		if cfg.CurseForge.APIKey == "" {
			return errors.New("CurseForge API Key 尚未配置")
		}
	case "github":
		if !cfg.GitHub.Enabled {
			return errors.New("GitHub 自动导入已在后台关闭")
		}
	default:
		return errors.New("不支持的模组导入来源")
	}
	return nil
}

func parseProjectImportSource(projectType, provider, rawURL string) (string, string, string, error) {
	if _, supported := projectImportSourceSpecs[projectType]; !supported {
		return "", "", "", errors.New("不支持的项目类型")
	}
	provider = strings.ToLower(strings.TrimSpace(provider))
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || parsed.Scheme != "https" || parsed.User != nil || parsed.Hostname() == "" || (parsed.Port() != "" && parsed.Port() != "443") {
		return "", "", "", errors.New("请输入有效的 HTTPS 项目链接")
	}
	host := strings.ToLower(parsed.Hostname())
	segments := splitURLPath(parsed.Path)
	switch provider {
	case "modrinth":
		spec := projectImportSourceSpecs[projectType]
		if len(spec.ModrinthSections) == 0 {
			return "", "", "", fmt.Errorf("%s does not support Modrinth imports", projectImportDisplayName(projectType))
		}
		expectedSection := spec.ModrinthSections[0]
		if len(segments) > 0 && containsImportSection(spec.ModrinthSections, segments[0]) {
			expectedSection = segments[0]
		}
		if (host != "modrinth.com" && host != "www.modrinth.com") || len(segments) < 2 || segments[0] != expectedSection || !isSafeImportReferenceSegment(segments[1]) {
			return "", "", "", fmt.Errorf("请输入有效的 Modrinth %s项目链接", projectImportDisplayName(projectType))
		}
		return provider, "https://modrinth.com/" + expectedSection + "/" + segments[1], segments[1], nil
	case "curseforge":
		spec := projectImportSourceSpecs[projectType]
		expectedSection := spec.CurseForgeSections[0]
		if len(segments) > 1 && containsImportSection(spec.CurseForgeSections, segments[1]) {
			expectedSection = segments[1]
		}
		if (host != "curseforge.com" && host != "www.curseforge.com") || len(segments) < 3 || segments[0] != "minecraft" || segments[1] != expectedSection || !isSafeImportReferenceSegment(segments[2]) {
			return "", "", "", fmt.Errorf("请输入有效的 CurseForge Minecraft %s项目链接", projectImportDisplayName(projectType))
		}
		return provider, "https://www.curseforge.com/minecraft/" + expectedSection + "/" + segments[2], segments[2], nil
	case "github":
		if projectType != "mod" {
			return "", "", "", errors.New("GitHub 自动导入仅支持模组")
		}
		if (host != "github.com" && host != "www.github.com") || len(segments) < 2 {
			return "", "", "", errors.New("请输入 GitHub 仓库链接")
		}
		repository := strings.TrimSuffix(segments[1], ".git")
		if !isSafeImportReferenceSegment(segments[0]) || !isSafeImportReferenceSegment(repository) {
			return "", "", "", errors.New("请输入 GitHub 仓库链接")
		}
		ref := segments[0] + "/" + repository
		return provider, "https://github.com/" + ref, ref, nil
	default:
		return "", "", "", errors.New("不支持的模组导入来源")
	}
}

type projectImportSourceSpec struct {
	ModrinthSections   []string
	CurseForgeSections []string
}

var projectImportSourceSpecs = map[string]projectImportSourceSpec{
	"mod":           {ModrinthSections: []string{"mod"}, CurseForgeSections: []string{"mc-mods"}},
	"modpack":       {ModrinthSections: []string{"modpack"}, CurseForgeSections: []string{"modpacks"}},
	"plugin":        {ModrinthSections: []string{"plugin"}, CurseForgeSections: []string{"bukkit-plugins"}},
	"map":           {CurseForgeSections: []string{"worlds"}},
	"resource_pack": {ModrinthSections: []string{"resourcepack"}, CurseForgeSections: []string{"texture-packs"}},
	"shader_pack":   {ModrinthSections: []string{"shader"}, CurseForgeSections: []string{"shaders"}},
	"datapack":      {ModrinthSections: []string{"datapack"}, CurseForgeSections: []string{"data-packs"}},
	"addon": {
		ModrinthSections:   []string{"mod", "plugin", "datapack", "resourcepack", "shader"},
		CurseForgeSections: []string{"mc-addons", "mc-mods", "bukkit-plugins", "data-packs", "texture-packs", "shaders", "worlds"},
	},
}

func containsImportSection(sections []string, value string) bool {
	for _, section := range sections {
		if section == value {
			return true
		}
	}
	return false
}

func projectImportDisplayName(projectType string) string {
	if name := map[string]string{
		"mod": "mod", "modpack": "modpack", "plugin": "plugin", "map": "map",
		"resource_pack": "resource pack", "shader_pack": "shader pack", "datapack": "data pack", "addon": "add-on",
	}[projectType]; name != "" {
		return name
	}
	return "project"
}

func splitURLPath(value string) []string {
	parts := strings.Split(strings.Trim(value, "/"), "/")
	result := make([]string, 0, len(parts))
	for _, part := range parts {
		if part = strings.TrimSpace(part); part != "" && part != "." && part != ".." {
			result = append(result, part)
		}
	}
	return result
}

func isSafeImportReferenceSegment(value string) bool {
	if value == "" || len(value) > 128 || value == "." || value == ".." {
		return false
	}
	for _, character := range value {
		if (character < 'a' || character > 'z') && (character < 'A' || character > 'Z') &&
			(character < '0' || character > '9') && character != '-' && character != '_' && character != '.' {
			return false
		}
	}
	return true
}

func reserveMetadataImport(ctx context.Context, tx pgx.Tx, userID int64, kind, provider, source string) (modMetadataImportJobResponse, bool, error) {
	var job modMetadataImportJobResponse
	lock := fmt.Sprintf("metadata:%d:%s:%s:%s", userID, kind, provider, source)
	if _, err := tx.Exec(ctx, `select pg_advisory_xact_lock(hashtextextended($1,0))`, lock); err != nil {
		return job, false, err
	}
	const fields = `public_id,project_type,provider,source_url,status,progress,created_at,updated_at`
	scan := func(row pgx.Row) error {
		return row.Scan(&job.ID, &job.ProjectType, &job.Provider, &job.SourceURL, &job.Status, &job.Progress, &job.CreatedAt, &job.UpdatedAt)
	}
	err := scan(tx.QueryRow(ctx, `select `+fields+` from mod_metadata_import_jobs where user_id=$1 and project_type=$2 and provider=$3 and md5(source_url)=md5($4) and source_url=$4 and status in ('queued','running') for update`, userID, kind, provider, source))
	if !errors.Is(err, pgx.ErrNoRows) {
		return job, true, err
	}
	err = scan(tx.QueryRow(ctx, `insert into mod_metadata_import_jobs(user_id,project_type,provider,source_url,status,progress)
 values($1,$2,$3,$4,'queued',0) returning `+fields, userID, kind, provider, source))
	return job, false, err
}
