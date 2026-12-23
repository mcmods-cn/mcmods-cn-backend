package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

type modLinkPayload struct {
	Type string `json:"type"`
	URL  string `json:"url"`
	Note string `json:"note"`
}

type modAuthorPayload struct {
	CreatorID        string                   `json:"creatorId,omitempty"`
	Kind             string                   `json:"kind,omitempty"`
	Name             string                   `json:"name,omitempty"`
	AvatarURL        string                   `json:"avatarUrl,omitempty"`
	AvatarFileID     *string                  `json:"-"`
	AvatarInternalID *int64                   `json:"-"`
	RoleID           *string                  `json:"roleId,omitempty"`
	Role             string                   `json:"role,omitempty"`
	Members          []modAuthorMemberPayload `json:"members,omitempty"`
}

type modAuthorMemberPayload struct {
	CreatorID string  `json:"creatorId"`
	Kind      string  `json:"kind"`
	Name      string  `json:"name"`
	AvatarURL string  `json:"avatarUrl"`
	RoleID    *string `json:"roleId,omitempty"`
	Role      string  `json:"role"`
	Title     string  `json:"title,omitempty"`
}

type modRelationshipPayload struct {
	Type                 string `json:"type"`
	RelatedModPublicID   string `json:"relatedModId,omitempty"`
	RelatedModSiteID     string `json:"relatedModSiteId,omitempty"`
	RelatedModName       string `json:"relatedModName"`
	RelatedModIdentifier string `json:"relatedModIdentifier,omitempty"`
}

type modRelationshipGroupPayload struct {
	Label             string                   `json:"label"`
	Loader            string                   `json:"loader"`
	MinecraftVersions []string                 `json:"minecraftVersions"`
	ModVersion        string                   `json:"modVersion"`
	Direction         string                   `json:"direction,omitempty"`
	Relationships     []modRelationshipPayload `json:"relationships"`
}

type modLoaderCompatibilityPayload struct {
	Loader   string   `json:"loader"`
	Versions []string `json:"versions"`
}

type modIdentifierPayload struct {
	ID                  int64    `json:"-"`
	Identifier          string   `json:"identifier"`
	Primary             bool     `json:"primary"`
	MinecraftVersionMin string   `json:"minecraftVersionMin,omitempty"`
	MinecraftVersionMax string   `json:"minecraftVersionMax,omitempty"`
	MinecraftVersions   []string `json:"minecraftVersions"`
}

type modGalleryImagePayload struct {
	PublicID    string `json:"publicId,omitempty"`
	FileID      string `json:"fileId"`
	Name        string `json:"name,omitempty"`
	ContentType string `json:"contentType,omitempty"`
	SizeBytes   int64  `json:"sizeBytes,omitempty"`
	URL         string `json:"url,omitempty"`
}

type createModRequest struct {
	SiteID              string                          `json:"siteId"`
	PrimaryName         string                          `json:"primaryName"`
	SecondaryName       string                          `json:"secondaryName"`
	Abbreviation        string                          `json:"abbreviation"`
	Summary             string                          `json:"summary"`
	ModIDs              []modIdentifierPayload          `json:"modIds"`
	DefaultLocale       string                          `json:"defaultLocale"`
	Localizations       []catalogLocalizationEdit       `json:"localizations"`
	Environment         string                          `json:"environment"`
	PrimaryCategory     string                          `json:"primaryCategory"`
	Compatibilities     []modLoaderCompatibilityPayload `json:"compatibilities"`
	Tags                []string                        `json:"tags"`
	SearchKeywords      []string                        `json:"searchKeywords"`
	Authors             []modAuthorPayload              `json:"authors"`
	OfficialStatus      string                          `json:"officialStatus"`
	SourceStatus        string                          `json:"sourceStatus"`
	OriginalLicense     string                          `json:"originalLicense,omitempty"`
	License             string                          `json:"license"`
	CurseForgeProjectID string                          `json:"curseforgeProjectId"`
	ModrinthProjectID   string                          `json:"modrinthProjectId"`
	GitHubProjectPath   string                          `json:"githubProjectPath"`
	IconURL             string                          `json:"iconUrl"`
	BodyMarkdown        string                          `json:"bodyMarkdown"`
	SubmissionMethod    string                          `json:"submissionMethod"`
	Links               []modLinkPayload                `json:"links"`
	RelationshipGroups  []modRelationshipGroupPayload   `json:"relationshipGroups"`
	GalleryImages       []modGalleryImagePayload        `json:"galleryImages"`
}

type modResponse struct {
	Stats                *projectCatalogStats            `json:"stats,omitempty"`
	ID                   int64                           `json:"-"`
	PublicID             string                          `json:"id"`
	UniqueID             string                          `json:"uniqueId"`
	SiteID               string                          `json:"siteId"`
	PrimaryName          string                          `json:"primaryName"`
	SecondaryName        string                          `json:"secondaryName"`
	Abbreviation         string                          `json:"abbreviation"`
	Summary              string                          `json:"summary"`
	ModIDs               []modIdentifierPayload          `json:"modIds"`
	DefaultLocale        string                          `json:"defaultLocale"`
	Localizations        []catalogLocalizationEdit       `json:"localizations"`
	Environment          string                          `json:"environment"`
	PrimaryCategory      string                          `json:"primaryCategory"`
	Compatibilities      []modLoaderCompatibilityPayload `json:"compatibilities"`
	OfficialStatus       string                          `json:"officialStatus"`
	SourceStatus         string                          `json:"sourceStatus"`
	License              string                          `json:"license"`
	CurseForgeProjectID  string                          `json:"curseforgeProjectId"`
	ModrinthProjectID    string                          `json:"modrinthProjectId"`
	GitHubProjectPath    string                          `json:"githubProjectPath"`
	IconURL              string                          `json:"iconUrl"`
	BodyMarkdown         string                          `json:"bodyMarkdown"`
	SearchKeywords       []string                        `json:"searchKeywords"`
	SubmissionMethod     string                          `json:"submissionMethod"`
	ReviewStatus         string                          `json:"reviewStatus"`
	SubmittedByInternal  *int64                          `json:"-"`
	SubmittedBy          string                          `json:"submittedBy,omitempty"`
	CreatedAt            time.Time                       `json:"createdAt"`
	UpdatedAt            time.Time                       `json:"updatedAt"`
	PublishedAt          *time.Time                      `json:"publishedAt,omitempty"`
	PublishedRevisionID  *string                         `json:"publishedRevisionId,omitempty"`
	SubmissionRevisionID string                          `json:"submissionRevisionId,omitempty"`
	ChangeRequestID      string                          `json:"changeRequestId,omitempty"`
	Tags                 []string                        `json:"tags"`
	Authors              []modAuthorPayload              `json:"authors"`
	Links                []modLinkPayload                `json:"links"`
	RelationshipGroups   []modRelationshipGroupPayload   `json:"relationshipGroups"`
	GalleryImages        []modGalleryImagePayload        `json:"galleryImages"`
}

type modCatalogCard struct {
	modpackCatalogCard
	UniqueID          string                 `json:"uniqueId"`
	ModIDs            []modIdentifierPayload `json:"modIds"`
	GitHubProjectPath string                 `json:"githubProjectPath"`
	SubmissionMethod  string                 `json:"submissionMethod"`
}

type modListResponse struct {
	Items []modCatalogCard `json:"items"`
	Total int              `json:"total"`
}

var allowedModEnvironments = stringSet("clientOnly", "serverOnly", "bothRequired", "clientOptional", "serverOptional")
var allowedModStatuses = stringSet("active", "lowFrequency", "discontinued", "archived", "development")
var allowedModSourceStatuses = stringSet("open", "partial", "closed", "unknown")
var allowedModLicenses = stringSet("MIT", "GPL-3.0", "LGPL-3.0", "Apache-2.0", "ARR", "Custom")
var allowedModSubmissionMethods = stringSet("manual", "modrinth", "curseforge", "github")
var allowedModCategories = stringSet("technology", "magic", "adventure", "agriculture", "decoration", "utility", "assistance", "customization", "library")
var allowedModTags = stringSet(
	"building", "creatures", "worldGeneration", "biomes", "structures", "weapons", "tools", "storage", "logistics", "energy", "redstone", "automation",
	"optimization", "assistance", "modpackSupport", "adventure", "economy", "equipment", "gameMechanics", "management", "minigames", "social", "transportation",
)
var allowedModRelationshipTypes = stringSet("dependency", "integration", "conflict")
var errModSiteIDTaken = errors.New("mod site ID already exists")
var allowedModLinkTypes = stringSet(
	"official", "curseforge", "modrinth", "mcmod", "klpbbs", "minebbs", "redstoneRelay", "mcbbsMemorial", "mcbbsArchive", "sourceforge", "minecraftForum", "planetMinecraft", "mcpedl", "spigotmc", "wiki",
	"github", "gitlab", "gitee", "gitea", "gitpod", "gitcode", "bitbucket", "maven", "crowdin", "mastodon", "issue",
	"baiduPan", "aliyunDrive", "quarkDrive", "weiyun", "lanzou", "chinaMobileCloud", "tianyiCloud", "cowTransfer", "googleDrive", "oneDrive", "dropbox", "mediaFire",
	"bilibili", "weibo", "tieba", "zhihu", "bcy", "ftb", "patreon", "buyMeACoffee", "kofi", "aifadian", "kook", "discord", "twitter", "youtube", "reddit", "other",
)

type modAssociationError struct {
	error
	status  int
	message string
}

func (e *modAssociationError) Unwrap() error {
	return e.error
}

func modIdentifierWriteError(err error) error {
	if isUniqueViolation(err) {
		return &modAssociationError{err, http.StatusConflict, "a mod ID is already assigned to another mod"}
	}
	return &modAssociationError{err, http.StatusInternalServerError, "failed to save mod IDs"}
}

func writeModCreationError(w http.ResponseWriter, err error) {
	var association *modAssociationError
	if errors.As(err, &association) {
		writeError(w, association.status, association.message)
		return
	}
	writeError(w, http.StatusInternalServerError, "发布模组版本失败")
}

func (s *Server) createMod(w http.ResponseWriter, r *http.Request) {
	var req createModRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "请求格式不正确")
		return
	}
	cmd := projectCreationCommand{claims: currentClaims(r), request: r}
	result, err := s.executeModCreation(r.Context(), cmd, req)
	if err != nil {
		writeCreationFailure(w, err)
		return
	}
	if !s.requireSecurityVersionRefresh(w, r, "create_mod", 0, s.refreshProjectACLVersion(r.Context())) {
		return
	}

	writeJSON(w, 201, result.Response)
}

func (s *Server) executeModCreation(ctx context.Context, cmd projectCreationCommand, req createModRequest) (projectCreationTransactionResult, error) {
	claims, r := cmd.claims, cmd.request
	if err := normalizeAndValidateModRequest(&req); err != nil {
		return projectFailure(http.StatusBadRequest, err.Error(), err)
	}

	ossCfg := s.ossConfigFromSettings(ctx)
	var err error
	if req.SiteID == "" {
		req.SiteID, err = availableModSiteID(ctx, s.db, req.PrimaryName)
	} else {
		err = ensureModSiteIDAvailable(ctx, s.db, req.SiteID, 0)
	}
	if errors.Is(err, errModSiteIDTaken) {
		return projectFailure(http.StatusConflict, "模组站内 ID 已被占用", err)
	}
	if err != nil {
		return projectFailure(http.StatusInternalServerError, "生成模组站内 ID 失败", err)
	}
	uniqueID, err := availableModUniqueID(ctx, s.db)
	if err != nil {
		return projectFailure(http.StatusInternalServerError, "生成模组唯一 ID 失败", err)
	}
	if req.SubmissionMethod != "manual" {
		for index := range req.Authors {
			author := &req.Authors[index]
			if author.CreatorID != "" || author.AvatarURL == "" {
				continue
			}
			kind := author.Kind
			if kind == "" {
				kind = "author"
			}
			mirroredAvatar, mirrorErr := s.mirrorExternalCreatorAvatar(ctx, author.AvatarURL, kind, author.Name, claims.Subject)
			if mirrorErr != nil {
				log.Printf("store imported mod author avatar: provider=%s error_type=%T", req.SubmissionMethod, mirrorErr)
				author.AvatarURL = ""
				continue
			}
			author.AvatarURL = mirroredAvatar.URL
			filePublicID := mirroredAvatar.FilePublicID
			fileInternalID := mirroredAvatar.FileInternalID
			author.AvatarFileID = &filePublicID
			author.AvatarInternalID = &fileInternalID
		}
	}
	if req.IconURL != "" && req.SubmissionMethod != "manual" {
		mirroredIconURL, mirrorErr := s.mirrorExternalProjectIcon(ctx, req.IconURL, "mod", uniqueID, claims.Subject)
		if mirrorErr != nil {
			return projectFailure(http.StatusBadGateway, "failed to store imported mod icon", mirrorErr)
		}
		req.IconURL = mirroredIconURL
	}
	// Mirroring reads settings and registers its owned OSS file through the pool.
	// Prepare it before acquiring the business connection; final file ownership
	// and live scan state are still checked and locked inside this transaction.
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return projectFailure(http.StatusInternalServerError, "创建模组失败", err)
	}
	defer tx.Rollback(ctx)
	req.IconURL, err = validateStoredProjectIconURL(ctx, tx, ossCfg, req.IconURL, "", claims.Subject)
	if errors.Is(err, errInvalidStoredProjectIcon) {
		return projectFailure(http.StatusBadRequest, errInvalidStoredProjectIcon.Error(), err)
	}
	if err != nil {
		return projectFailure(http.StatusServiceUnavailable, "failed to validate project icon", err)
	}
	claims, reviewStatus, err := cmd.authorize(ctx, tx, "mod")
	if err != nil {
		return projectCreationTransactionResult{}, err
	}
	var modID int64
	err = tx.QueryRow(
		ctx,
		`insert into mods (
			project_code, slug, primary_name, secondary_name, abbreviation, summary, environment, primary_category,
			official_status, source_status, license, curseforge_project_id, modrinth_project_id, github_project_path, icon_url,
			body_markdown, search_keywords, submission_method, review_status, submitted_by, published_at
		 ) values ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,case when $19='approved' then now() else null end)
		 returning id`,
		uniqueID, req.SiteID, req.PrimaryName, req.SecondaryName, req.Abbreviation, req.Summary, req.Environment, req.PrimaryCategory,
		req.OfficialStatus, req.SourceStatus, req.License, req.CurseForgeProjectID, req.ModrinthProjectID, req.GitHubProjectPath, req.IconURL,
		req.BodyMarkdown, req.SearchKeywords, req.SubmissionMethod, reviewStatus, claims.Subject,
	).Scan(&modID)
	if err != nil {
		if isUniqueViolation(err) {
			return projectFailure(http.StatusConflict, "模组站内 ID 已被占用", err)
		}
		return projectFailure(http.StatusInternalServerError, "保存模组资料失败", err)
	}
	if err = validateModGalleryFilesTx(ctx, tx, 0, claims.Subject, req.GalleryImages); err != nil {
		return projectFailure(http.StatusBadRequest, err.Error(), err)
	}
	canManageAuthors, canManageTeams := projectRelationshipPermissionsForClaims(claims)
	if reviewStatus != "approved" {
		if err = insertModIdentifiersTx(ctx, tx, modID, req.ModIDs); err != nil {
			return projectCreationTransactionResult{}, modIdentifierWriteError(err)
		}
		if err = insertModAssociationsTx(ctx, tx, modID, req, claims.Subject, false, canManageAuthors, canManageTeams, r); err != nil {
			return projectCreationTransactionResult{}, err
		}
	}
	snapshot, err := json.Marshal(req)
	if err != nil {
		return projectFailure(http.StatusInternalServerError, "生成审核快照失败", err)
	}
	createdRevision, err := createContentRevisionTx(ctx, tx, createContentRevisionParams{
		EntityType:    "mod",
		EntityID:      modID,
		AggregateType: "mod",
		AggregateKey:  uniqueID,
		Snapshot:      snapshot,
		ActorID:       claims.Subject,
		Source:        req.SubmissionMethod,
		Status:        reviewStatus,
		Metadata:      map[string]any{"modId": modID, "siteId": req.SiteID, "initial": true},
		Request:       r,
	})
	if err != nil {
		return projectFailure(http.StatusInternalServerError, "保存审核版本失败", err)
	}
	if reviewStatus == "approved" {
		if err = applyModSnapshot(ctx, tx, modID, createdRevision.RevisionID, claims.Subject,
			canManageAuthors, canManageTeams, req, r); err != nil {
			return projectCreationTransactionResult{}, err
		}
		if err = appendReviewResolutionTx(ctx, tx, createdRevision.ChangeRequestID, "approved", claims.Subject, "automatic approval", r); err != nil {
			log.Printf("record automatic mod approval: mod=%s change_request=%d: %v", uniqueID, createdRevision.ChangeRequestID, err)
			return projectFailure(http.StatusInternalServerError, "记录自动审核失败", err)
		}
		if err = enqueueOSSRehomeJobTx(ctx, tx, modID); err != nil {
			return projectFailure(http.StatusInternalServerError, "安排资料图片迁址失败", err)
		}
	}
	if err = adoptExternalImages(ctx, tx, ossCfg, req.IconURL, req.Authors, claims.Subject); err != nil {
		return projectFailure(500, "failed to adopt imported images", err)
	}
	result := projectCreationTransactionResult{
		ProjectType: "mod", ProjectID: modID, ProjectPublicID: uniqueID, SiteID: req.SiteID,
		ProjectTitle: req.PrimaryName, TargetURL: "/mods/" + url.PathEscape(req.SiteID), ReviewStatus: reviewStatus,
		ChangeRequestID: createdRevision.ChangeRequestID, ChangeRequestUID: createdRevision.ChangeRequestPublicID,
	}
	if err = cmd.finish(ctx, tx, result); err != nil {
		if cmd.hook != nil {
			return projectCreationTransactionResult{}, err
		}
		return projectFailure(500, "failed to persist project activity", err)
	}
	mod, err := modByID(ctx, tx, modID, claims.Subject)
	if err != nil {
		return projectFailure(http.StatusInternalServerError, "读取已创建模组失败", err)
	}
	mod.SubmissionRevisionID = createdRevision.RevisionPublicID
	mod.ChangeRequestID = createdRevision.ChangeRequestPublicID
	if err = tx.Commit(ctx); err != nil {
		return projectFailure(http.StatusInternalServerError, "提交模组资料失败", err)
	}
	result.Response = mod
	return result, nil
}

var publicModCatalogFilter = `where (m.review_status='approved' or m.submitted_by=$1)
	` + projectTextPredicate("mod", "m", "project_code") + projectCompatibilityPredicate("mod", "m") + `
	and (cardinality($7::text[])=0 or m.primary_category=any($7::text[]))
	and (cardinality($8::text[])=0 or not exists(select 1 from unnest($8::text[]) requested(value) where not exists(
		select 1 from mod_tags tag where tag.mod_id=m.id and tag.tag=requested.value)))
	and (cardinality($10::text[])=0 or m.environment=any($10::text[]))
	and (cardinality($11::text[])=0 or m.official_status=any($11::text[]))
	and (cardinality($12::text[])=0 or m.source_status=any($12::text[]))
	and (cardinality($13::text[])=0 or m.license=any($13::text[]))
	and (cardinality($14::text[])=0 or not exists(select 1 from unnest($14::text[]) requested(value) where not case requested.value
		when 'gallery' then exists(select 1 from mod_gallery_images gallery where gallery.mod_id=m.id)
		when 'downloads' then ` + catalogDownloadSourceSQL("mod", "m") + `
		when 'reviewed' then m.review_status='approved'
		else false end))
	and ($15::integer=0 or $15>0 and m.updated_at>=now()-make_interval(days=>$15)
		or $15<0 and m.updated_at<now()-make_interval(days=>abs($15)))`

func (s *Server) publicMods(w http.ResponseWriter, r *http.Request) {
	page := parseProjectCatalogPage(w, r, "mod")
	if page == nil {
		return
	}
	claims, query, excludeSiteID := currentClaims(r), page.query, page.excludeSiteID
	args := append([]any{claims.Subject, query, false, []int64{}}, page.filters...)
	args = append(args, excludeSiteID)
	rows, total, release := s.catalogRows(w, r, page, "mod", "m", `m.id,m.project_code,m.slug,m.primary_name,m.secondary_name,m.abbreviation,m.summary,
 coalesce((select default_locale from content_subjects where subject_type='mod' and subject_id=m.id),'en-US'),
 m.environment,m.primary_category,m.official_status,m.source_status,m.license,m.curseforge_project_id,m.modrinth_project_id,
 m.icon_url,m.search_keywords[1:40],m.review_status,m.created_at,m.updated_at,m.published_at,
 exists(select 1 from mod_gallery_images gallery where gallery.mod_id=m.id),`+projectCatalogStatsSQL+`,
 m.github_project_path,m.submission_method`,
		publicModCatalogFilter+` and ($16='' or m.slug<>$16)`, excludeSiteID == "", args)
	if rows == nil {
		return
	}
	defer release()
	defer rows.Close()

	items := make([]modCatalogCard, 0, page.limit)
	for rows.Next() {
		var mod modCatalogCard
		err := scanCatalogCard(rows, &mod.modpackCatalogCard, &mod.GitHubProjectPath, &mod.SubmissionMethod)
		mod.UniqueID = mod.PublicID
		mod.ModIDs = []modIdentifierPayload{}
		if err != nil {
			writeSearchError(w, r, "解析模组列表失败")
			return
		}
		items = append(items, mod)
	}
	if err := rows.Err(); err != nil {
		writeSearchError(w, r, "读取模组列表失败")
		return
	}
	rows.Close()
	if err := s.loadModCatalogAssociations(r.Context(), items); err != nil {
		writeSearchError(w, r, "读取模组关联资料失败")
		return
	}
	ossCfg := s.ossConfigFromSettings(r.Context())
	var imageFields []*string
	for i := range items {
		imageFields = append(imageFields, &items[i].IconURL)
	}
	if err := s.resolveProjectImageFields(r.Context(), ossCfg, imageFields); err != nil {
		writeError(w, http.StatusBadGateway, "failed to generate mod image URLs")
		return
	}
	writeBoundedCatalogJSON(w, modListResponse{Items: items, Total: total})
}

func (s *Server) publicModDetail(w http.ResponseWriter, r *http.Request) {
	siteID := normalizeModSiteID(r.PathValue("siteId"))
	if siteID == "" {
		writeError(w, http.StatusBadRequest, "模组地址无效")
		return
	}
	claims := currentClaims(r)
	mod, err := s.modBySiteID(r.Context(), siteID, claims.Subject)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "模组不存在")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取模组详情失败")
		return
	}
	if err = s.loadIncomingModRelationships(r.Context(), &mod); err != nil {
		writeError(w, http.StatusInternalServerError, "读取反向模组关系失败")
		return
	}
	ossCfg := s.ossConfigFromSettings(r.Context())
	if err = s.resolveProjectImageFields(r.Context(), ossCfg, appendProjectAuthorImages([]*string{&mod.IconURL}, mod.Authors)); err != nil {
		writeError(w, http.StatusBadGateway, "failed to generate mod image URLs")
		return
	}
	writeJSON(w, http.StatusOK, mod)
}

func appendProjectAuthorImages(fields []*string, authors []modAuthorPayload) []*string {
	for i := range authors {
		fields = append(fields, &authors[i].AvatarURL)
		for j := range authors[i].Members {
			fields = append(fields, &authors[i].Members[j].AvatarURL)
		}
	}
	return fields
}

func (s *Server) resolveProjectImageFields(ctx context.Context, cfg ossConfigPayload, fields []*string) error {
	return resolveImageFields(fields, func(urls []string) ([]string, error) {
		return s.resolveStoredOSSImageURLsWithConfig(ctx, cfg, urls)
	})
}

func resolveImageFields(fields []*string, resolve func([]string) ([]string, error)) error {
	for len(fields) > 0 {
		batch := fields[:min(len(fields), 256)]
		urls := make([]string, len(batch))
		for i, field := range batch {
			urls[i] = *field
		}
		resolved, err := resolve(urls)
		if err != nil {
			return err
		}
		for i, field := range batch {
			*field = resolved[i]
		}
		fields = fields[len(batch):]
	}
	return nil
}

func normalizeProjectAuthors(authors []modAuthorPayload) ([]modAuthorPayload, error) {
	if len(authors) > 64 {
		return nil, errors.New("project contains too many authors or teams")
	}
	result := make([]modAuthorPayload, 0, len(authors))
	for _, author := range authors {
		author.CreatorID = strings.ToLower(strings.TrimSpace(author.CreatorID))
		author.Kind = strings.ToLower(strings.TrimSpace(author.Kind))
		author.Name = strings.TrimSpace(author.Name)
		author.Role = strings.TrimSpace(author.Role)
		author.AvatarURL = strings.TrimSpace(author.AvatarURL)
		if author.CreatorID == "" && author.Name == "" {
			continue
		}
		if author.CreatorID != "" && !validCatalogPublicID(author.CreatorID) ||
			author.Kind != "" && author.Kind != "author" && author.Kind != "team" ||
			author.AvatarURL != "" && !validHTTPURL(author.AvatarURL) {
			return nil, errors.New("invalid project author")
		}
		result = append(result, author)
	}
	return result, nil
}

func (s *Server) publicModIcon(w http.ResponseWriter, r *http.Request) {
	s.publicProjectIcon(w, r, "mod")
}

func (s *Server) publicProjectIcon(w http.ResponseWriter, r *http.Request, projectKind string) {
	siteID := normalizeModSiteID(r.PathValue("siteId"))
	if siteID == "" {
		writeError(w, http.StatusBadRequest, projectKind+" site ID is invalid")
		return
	}
	query := `select icon_url,coalesce(review_status='approved' or submitted_by=0,false)
		from mods where slug=$1 and (review_status='approved' or submitted_by=$2)`
	if projectKind == "modpack" {
		query = `select icon_url,coalesce(review_status='approved' or submitted_by=0,false)
			from modpacks where slug=$1 and (review_status='approved' or submitted_by=$2)`
	}
	var iconURL string
	var parentAllowsAnonymous bool
	err := s.db.QueryRow(r.Context(), query, siteID, currentClaims(r).Subject).Scan(&iconURL, &parentAllowsAnonymous)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && strings.TrimSpace(iconURL) == "") {
		writeError(w, http.StatusNotFound, projectKind+" icon does not exist")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load "+projectKind+" icon")
		return
	}
	s.redirectStoredRasterURLWithPublicEmbedding(w, r, iconURL, parentAllowsAnonymous)
}

func (s *Server) modEditorDetail(w http.ResponseWriter, r *http.Request) {
	siteID := normalizeModSiteID(r.PathValue("siteId"))
	identity, err := s.modIdentity(r.Context(), siteID)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "mod does not exist")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load mod")
		return
	}
	if !canEditMod(currentClaims(r), identity) {
		writeError(w, http.StatusForbidden, "permission denied")
		return
	}
	mod, err := s.modBySiteIDForEditor(r.Context(), siteID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load mod editor")
		return
	}
	writeJSON(w, http.StatusOK, mod)
}

// Both pool-backed reads and mutation receipts use the same project
// projection. The caller selects its reading transaction.
type projectDetailReader interface {
	databaseQuery
	Query(context.Context, string, ...any) (pgx.Rows, error)
}

type scanner interface {
	Scan(dest ...any) error
}

func scanMod(row scanner, extraColumns ...any) (modResponse, error) {
	var mod modResponse
	columns := []any{
		&mod.ID, &mod.UniqueID, &mod.SiteID, &mod.PrimaryName, &mod.SecondaryName, &mod.Abbreviation, &mod.Summary,
		&mod.Environment, &mod.PrimaryCategory, &mod.OfficialStatus, &mod.SourceStatus, &mod.License,
		&mod.CurseForgeProjectID, &mod.ModrinthProjectID, &mod.GitHubProjectPath, &mod.IconURL, &mod.BodyMarkdown, &mod.SearchKeywords,
		&mod.SubmissionMethod, &mod.ReviewStatus, &mod.SubmittedByInternal, &mod.CreatedAt, &mod.UpdatedAt, &mod.PublishedAt, &mod.PublishedRevisionID,
	}
	err := row.Scan(append(columns, extraColumns...)...)
	mod.PublicID = mod.UniqueID
	mod.Tags = []string{}
	mod.ModIDs = []modIdentifierPayload{}
	mod.Localizations = []catalogLocalizationEdit{}
	mod.GalleryImages = []modGalleryImagePayload{}
	mod.Authors = []modAuthorPayload{}
	mod.Links = []modLinkPayload{}
	mod.RelationshipGroups = []modRelationshipGroupPayload{}
	mod.Compatibilities = []modLoaderCompatibilityPayload{}
	return mod, err
}

func (s *Server) loadModCatalogAssociations(ctx context.Context, mods []modCatalogCard) error {
	if len(mods) == 0 {
		return nil
	}
	byID := make(map[int64]*modCatalogCard, len(mods))
	ids := make([]int64, 0, len(mods))
	for index := range mods {
		byID[mods[index].ID] = &mods[index]
		ids = append(ids, mods[index].ID)
	}

	rows, err := s.db.Query(ctx, `select mod_id,identifier,is_primary,minecraft_version_min,minecraft_version_max,minecraft_versions[1:32] from (
 select *,row_number() over(partition by mod_id order by is_primary desc,display_order,id) pos
 from mod_identifiers where mod_id=any($1)) ranked where pos<=16 order by mod_id,pos`, ids)
	if err != nil {
		return err
	}
	for rows.Next() {
		var modID int64
		var item modIdentifierPayload
		if err = rows.Scan(&modID, &item.Identifier, &item.Primary, &item.MinecraftVersionMin, &item.MinecraftVersionMax, &item.MinecraftVersions); err != nil {
			rows.Close()
			return err
		}
		byID[modID].ModIDs = append(byID[modID].ModIDs, item)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()

	cards := make(map[int64]*modpackCatalogCard, len(mods))
	for id, mod := range byID {
		cards[id] = &mod.modpackCatalogCard
	}
	return s.loadCatalogCardFields(ctx, ids, cards, "mod")
}

func modByID(ctx context.Context, reader projectDetailReader, id int64, viewerID int64) (modResponse, error) {
	row := reader.QueryRow(
		ctx,
		`select id, project_code, slug, primary_name, secondary_name, abbreviation, summary, environment, primary_category,
		        official_status, source_status, license, curseforge_project_id, modrinth_project_id, github_project_path, icon_url,
		        body_markdown, search_keywords, submission_method, review_status, submitted_by, created_at, updated_at, published_at,
		        (select revision.public_id from content_revisions revision where revision.id=mods.published_revision_id)
		 from mods where id = $1 and (review_status = 'approved' or submitted_by = $2)`,
		id, viewerID,
	)
	mod, err := scanMod(row)
	if err != nil {
		return mod, err
	}
	err = loadModAssociations(ctx, reader, &mod)
	return mod, err
}

func (s *Server) modBySiteID(ctx context.Context, siteID string, viewerID int64) (modResponse, error) {
	row := s.db.QueryRow(
		ctx,
		`select id, project_code, slug, primary_name, secondary_name, abbreviation, summary, environment, primary_category,
		        official_status, source_status, license, curseforge_project_id, modrinth_project_id, github_project_path, icon_url,
		        body_markdown, search_keywords, submission_method, review_status, submitted_by, created_at, updated_at, published_at,
		        (select revision.public_id from content_revisions revision where revision.id=mods.published_revision_id)
		 from mods where slug = $1 and (review_status = 'approved' or submitted_by = $2)`,
		siteID, viewerID,
	)
	mod, err := scanMod(row)
	if err != nil {
		return mod, err
	}
	err = loadModAssociations(ctx, s.db, &mod)
	return mod, err
}

func (s *Server) modBySiteIDForEditor(ctx context.Context, siteID string) (modResponse, error) {
	row := s.db.QueryRow(ctx, `select id, project_code, slug, primary_name, secondary_name, abbreviation, summary, environment, primary_category,
		official_status, source_status, license, curseforge_project_id, modrinth_project_id, github_project_path, icon_url,
		body_markdown, search_keywords, submission_method, review_status, submitted_by, created_at, updated_at, published_at,
		(select revision.public_id from content_revisions revision where revision.id=mods.published_revision_id)
		from mods where slug=$1`, siteID)
	mod, err := scanMod(row)
	if err != nil {
		return mod, err
	}
	err = loadModAssociations(ctx, s.db, &mod)
	return mod, err
}

func loadModAssociations(ctx context.Context, reader projectDetailReader, mod *modResponse) error {
	if mod.SubmittedByInternal != nil {
		if err := reader.QueryRow(ctx, `select public_id from users where id=$1`, *mod.SubmittedByInternal).Scan(&mod.SubmittedBy); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
	}
	if err := reader.QueryRow(ctx, `select default_locale from content_subjects where subject_id=$1 and subject_type='mod'`, mod.ID).Scan(&mod.DefaultLocale); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if mod.DefaultLocale == "" {
		mod.DefaultLocale = "en-US"
	}
	rows, err := reader.Query(ctx, `select id,identifier,is_primary,minecraft_version_min,minecraft_version_max,minecraft_versions
		from mod_identifiers where mod_id=$1 order by is_primary desc,display_order,id`, mod.ID)
	if err != nil {
		return err
	}
	for rows.Next() {
		var item modIdentifierPayload
		if err = rows.Scan(&item.ID, &item.Identifier, &item.Primary, &item.MinecraftVersionMin, &item.MinecraftVersionMax, &item.MinecraftVersions); err != nil {
			rows.Close()
			return err
		}
		mod.ModIDs = append(mod.ModIDs, item)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()

	rows, err = reader.Query(ctx, `select locale,name,summary,content_markdown from content_localizations
		where subject_id=$1 and subject_type='mod' and review_status='approved' order by locale`, mod.ID)
	if err != nil {
		return err
	}
	for rows.Next() {
		var item catalogLocalizationEdit
		if err = rows.Scan(&item.Locale, &item.Name, &item.Summary, &item.ContentMarkdown); err != nil {
			rows.Close()
			return err
		}
		mod.Localizations = append(mod.Localizations, item)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()

	rows, err = reader.Query(ctx, `select gallery.public_id,file.public_id,file.original_name,file.content_type,file.size_bytes
		from mod_gallery_images gallery join oss_files file on file.id=gallery.oss_file_id
		where gallery.mod_id=$1 and file.status='active' order by gallery.display_order,gallery.id`, mod.ID)
	if err != nil {
		return err
	}
	for rows.Next() {
		var item modGalleryImagePayload
		if err = rows.Scan(&item.PublicID, &item.FileID, &item.Name, &item.ContentType, &item.SizeBytes); err != nil {
			rows.Close()
			return err
		}
		item.URL = fmt.Sprintf("/api/v1/mods/%s/gallery/%s", url.PathEscape(mod.SiteID), item.PublicID)
		mod.GalleryImages = append(mod.GalleryImages, item)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()

	rows, err = reader.Query(ctx, `select link_type, url, note from mod_links where mod_id = $1 order by display_order, id`, mod.ID)
	if err != nil {
		return err
	}
	for rows.Next() {
		var item modLinkPayload
		if err = rows.Scan(&item.Type, &item.URL, &item.Note); err != nil {
			rows.Close()
			return err
		}
		mod.Links = append(mod.Links, item)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()

	rows, err = reader.Query(ctx, `select loader, array_agg(minecraft_version order by minecraft_version desc) from mod_loader_compatibilities where mod_id=$1 group by loader order by loader`, mod.ID)
	if err != nil {
		return err
	}
	for rows.Next() {
		var item modLoaderCompatibilityPayload
		if err = rows.Scan(&item.Loader, &item.Versions); err != nil {
			rows.Close()
			return err
		}
		mod.Compatibilities = append(mod.Compatibilities, item)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()

	rows, err = reader.Query(ctx, `select tag from mod_tags where mod_id = $1 order by tag`, mod.ID)
	if err != nil {
		return err
	}
	for rows.Next() {
		var tag string
		if err = rows.Scan(&tag); err != nil {
			rows.Close()
			return err
		}
		mod.Tags = append(mod.Tags, tag)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()

	rows, err = reader.Query(ctx, `select creator.public_id,creator.kind,creator.name,creator.avatar_url,
		role.public_id,coalesce(role.name,author.role_snapshot),
		coalesce((select jsonb_agg(jsonb_build_object(
			'creatorId',member.public_id,'kind',member.kind,'name',member.name,'avatarUrl',member.avatar_url,
			'roleId',member_role.public_id,'role',member_role.name,'title',membership.title
		) order by membership.display_order,membership.created_at)
		from creator_team_members membership
		join creators member on member.id=membership.member_creator_id
		join creator_role_definitions member_role on member_role.id=membership.role_id
		where membership.team_id=creator.id and membership.status='approved'),'[]'::jsonb)
		from content_creator_bindings author
		join creators creator on creator.id=author.creator_id
		left join creator_role_definitions role on role.id=author.role_id
		where author.subject_id=$1 and author.subject_type='mod' and author.status='approved'
		order by author.display_order,author.id`, mod.ID)
	if err != nil {
		return err
	}
	for rows.Next() {
		var item modAuthorPayload
		var membersRaw []byte
		if err = rows.Scan(&item.CreatorID, &item.Kind, &item.Name, &item.AvatarURL, &item.RoleID, &item.Role, &membersRaw); err != nil {
			rows.Close()
			return err
		}
		if err = json.Unmarshal(membersRaw, &item.Members); err != nil {
			rows.Close()
			return err
		}
		mod.Authors = append(mod.Authors, item)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()

	rows, err = reader.Query(ctx, `select relationship_group.id,relationship_group.label,relationship_group.loader,
		relationship_group.minecraft_versions,relationship_group.mod_version,
		relationship.id,coalesce(relationship.relation_type,''),coalesce(relationship.related_mod_public_id,''),
		coalesce(relationship.related_mod_site_id,''),coalesce(relationship.related_mod_name,''),
		coalesce(relationship.related_mod_identifier,'')
		from mod_relationship_groups relationship_group
		left join lateral (
			select item.id,item.relation_type,coalesce(related.project_code,'') related_mod_public_id,
				coalesce(related.slug,'') related_mod_site_id,item.related_mod_name,item.related_mod_identifier,
				item.display_order
			from mod_relationships item
			left join mods related on related.id=item.related_mod_id and related.review_status='approved'
			where item.group_id=relationship_group.id
			  and (item.related_mod_id is null or related.id is not null)
			order by item.display_order,item.id
		) relationship on true
		where relationship_group.mod_id=$1
		order by relationship_group.display_order,relationship_group.id,relationship.display_order,relationship.id`, mod.ID)
	if err != nil {
		return err
	}
	groupIndexes := map[int64]int{}
	for rows.Next() {
		var groupID int64
		var label, loader, modVersion string
		var minecraftVersions []string
		var relationshipID *int64
		var relationship modRelationshipPayload
		if err = rows.Scan(
			&groupID,
			&label,
			&loader,
			&minecraftVersions,
			&modVersion,
			&relationshipID,
			&relationship.Type,
			&relationship.RelatedModPublicID,
			&relationship.RelatedModSiteID,
			&relationship.RelatedModName,
			&relationship.RelatedModIdentifier,
		); err != nil {
			rows.Close()
			return err
		}
		index, exists := groupIndexes[groupID]
		if !exists {
			index = len(mod.RelationshipGroups)
			groupIndexes[groupID] = index
			mod.RelationshipGroups = append(mod.RelationshipGroups, modRelationshipGroupPayload{
				Label: label, Loader: loader, MinecraftVersions: minecraftVersions, ModVersion: modVersion,
				Direction: "outgoing", Relationships: []modRelationshipPayload{},
			})
		}
		if relationshipID != nil {
			mod.RelationshipGroups[index].Relationships = append(mod.RelationshipGroups[index].Relationships, relationship)
		}
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	return nil
}

func (s *Server) loadIncomingModRelationships(ctx context.Context, mod *modResponse) error {
	rows, err := s.db.Query(ctx, `select relationship_group.id,relationship_group.label,relationship_group.loader,
		relationship_group.minecraft_versions,relationship_group.mod_version,relationship.relation_type,
		source_mod.project_code,source_mod.slug,source_mod.primary_name
		from mod_relationships relationship
		join mod_relationship_groups relationship_group on relationship_group.id=relationship.group_id
		join mods source_mod on source_mod.id=relationship.mod_id
		where relationship.related_mod_id=$1 and source_mod.review_status='approved'
		order by relationship_group.display_order,relationship_group.id,relationship.display_order,relationship.id`, mod.ID)
	if err != nil {
		return err
	}
	defer rows.Close()
	groupIndexes := map[int64]int{}
	for rows.Next() {
		var groupID int64
		var label, loader, modVersion, relationshipType, sourceModPublicID, sourceModSiteID, sourceModName string
		var minecraftVersions []string
		if err = rows.Scan(&groupID, &label, &loader, &minecraftVersions, &modVersion, &relationshipType, &sourceModPublicID, &sourceModSiteID, &sourceModName); err != nil {
			return err
		}
		index, exists := groupIndexes[groupID]
		if !exists {
			index = len(mod.RelationshipGroups)
			groupIndexes[groupID] = index
			mod.RelationshipGroups = append(mod.RelationshipGroups, modRelationshipGroupPayload{
				Label: label, Loader: loader, MinecraftVersions: minecraftVersions, ModVersion: modVersion,
				Direction: "incoming", Relationships: []modRelationshipPayload{},
			})
		}
		mod.RelationshipGroups[index].Relationships = append(mod.RelationshipGroups[index].Relationships, modRelationshipPayload{
			Type: relationshipType, RelatedModPublicID: sourceModPublicID, RelatedModSiteID: sourceModSiteID, RelatedModName: sourceModName,
		})
	}
	return rows.Err()
}
