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
	"github.com/jackc/pgx/v5/pgconn"
	"mcmods-cn-backend/internal/security"
)

const simpleProjectAggregate = "simple_project"

const simpleProjectCatalogLocalizationsSQL = `select project.id,localization.locale,localization.name,localization.summary
	from simple_projects project join lateral (
		select candidate.locale,candidate.name,candidate.summary from simple_project_localizations candidate
		where candidate.project_id=project.id
		order by case when candidate.locale=$2 then 0 when candidate.locale=project.default_locale then 1
			when split_part(lower(candidate.locale),'-',1)=split_part(lower($2),'-',1) then 2 else 3 end,candidate.locale
		limit 2
	) localization on true where project.id=any($1) order by project.id,
	case when localization.locale=$2 then 0 when localization.locale=project.default_locale then 1 else 2 end,localization.locale`

var simpleProjectTypeRegistry = []string{"plugin", "map", "resource_pack", "shader_pack", "datapack", "addon"}
var simpleProjectTypes = stringSet(simpleProjectTypeRegistry...)
var simpleProjectParentTypes = stringSet("mod", "modpack", "plugin", "map", "resource_pack", "shader_pack", "datapack")

type simpleProjectLocalization struct {
	Locale       string `json:"locale"`
	Name         string `json:"name"`
	Summary      string `json:"summary"`
	BodyMarkdown string `json:"bodyMarkdown"`
}

type simpleProjectParent struct {
	PublicID   string `json:"publicId,omitempty"`
	Type       string `json:"type"`
	Identifier string `json:"identifier,omitempty"`
	Name       string `json:"name,omitempty"`
	SiteID     string `json:"siteId,omitempty"`
	IconURL    string `json:"iconUrl,omitempty"`
	Unresolved bool   `json:"unresolved"`
}

type simpleProjectSnapshot struct {
	UnmappedVersions    []string                    `json:"unmappedVersions,omitempty"`
	SuggestedLoaders    []string                    `json:"suggestedLoaders,omitempty"`
	LoaderEvidence      string                      `json:"loaderEvidence,omitempty"`
	ProjectType         string                      `json:"projectType"`
	SiteID              string                      `json:"siteId"`
	DefaultLocale       string                      `json:"defaultLocale"`
	Localizations       []simpleProjectLocalization `json:"localizations"`
	Abbreviation        string                      `json:"abbreviation"`
	MinecraftVersions   []string                    `json:"minecraftVersions"`
	Loaders             []string                    `json:"loaders"`
	Categories          []string                    `json:"categories"`
	Features            []string                    `json:"features"`
	Resolution          string                      `json:"resolution"`
	Performance         string                      `json:"performance"`
	MapSize             string                      `json:"mapSize"`
	OfficialStatus      string                      `json:"officialStatus"`
	SourceStatus        string                      `json:"sourceStatus"`
	OriginalLicense     string                      `json:"originalLicense,omitempty"`
	License             string                      `json:"license"`
	CurseForgeProjectID string                      `json:"curseforgeProjectId"`
	ModrinthProjectID   string                      `json:"modrinthProjectId"`
	IconURL             string                      `json:"iconUrl"`
	SearchKeywords      []string                    `json:"searchKeywords"`
	SubmissionMethod    string                      `json:"submissionMethod"`
	Authors             []modAuthorPayload          `json:"authors"`
	Links               []modLinkPayload            `json:"links"`
	GalleryImages       []modGalleryImagePayload    `json:"galleryImages"`
	ParentProjects      []simpleProjectParent       `json:"parentProjects"`
}

type simpleProjectResponse struct {
	ID       int64  `json:"-"`
	PublicID string `json:"id"`
	simpleProjectSnapshot
	ReviewStatus         string     `json:"reviewStatus"`
	SubmittedByInternal  *int64     `json:"-"`
	SubmittedBy          string     `json:"submittedBy,omitempty"`
	PublishedRevisionID  *string    `json:"publishedRevisionId,omitempty"`
	SubmissionRevisionID string     `json:"submissionRevisionId,omitempty"`
	ChangeRequestID      string     `json:"changeRequestId,omitempty"`
	CreatedAt            time.Time  `json:"createdAt"`
	UpdatedAt            time.Time  `json:"updatedAt"`
	PublishedAt          *time.Time `json:"publishedAt,omitempty"`
	CanEdit              bool       `json:"canEdit"`
}

type catalogCardAuthorPayload struct {
	Name string `json:"name"`
	Role string `json:"role"`
}

type simpleProjectCatalogLocalization struct {
	Locale  string `json:"locale"`
	Name    string `json:"name"`
	Summary string `json:"summary"`
}

type simpleProjectCatalogParent struct {
	PublicID   string `json:"publicId,omitempty"`
	Type       string `json:"type"`
	Identifier string `json:"identifier,omitempty"`
	Name       string `json:"name,omitempty"`
	SiteID     string `json:"siteId,omitempty"`
	Unresolved bool   `json:"unresolved"`
}

type simpleProjectCatalogCard struct {
	ID                int64                              `json:"-"`
	PublicID          string                             `json:"id"`
	ProjectType       string                             `json:"projectType"`
	SiteID            string                             `json:"siteId"`
	DefaultLocale     string                             `json:"defaultLocale"`
	Localizations     []simpleProjectCatalogLocalization `json:"localizations"`
	Abbreviation      string                             `json:"abbreviation"`
	MinecraftVersions []string                           `json:"minecraftVersions"`
	Loaders           []string                           `json:"loaders"`
	Categories        []string                           `json:"categories"`
	Features          []string                           `json:"features"`
	Resolution        string                             `json:"resolution"`
	Performance       string                             `json:"performance"`
	MapSize           string                             `json:"mapSize"`
	OfficialStatus    string                             `json:"officialStatus"`
	SourceStatus      string                             `json:"sourceStatus"`
	License           string                             `json:"license"`
	IconURL           string                             `json:"iconUrl"`
	Authors           []catalogCardAuthorPayload         `json:"authors"`
	ParentProjects    []simpleProjectCatalogParent       `json:"parentProjects"`
	ReviewStatus      string                             `json:"reviewStatus"`
	CreatedAt         time.Time                          `json:"createdAt"`
	UpdatedAt         time.Time                          `json:"updatedAt"`
	PublishedAt       *time.Time                         `json:"publishedAt,omitempty"`
}

var simpleProjectCatalogFilter = `where project.project_type=$1
	and (project.review_status='approved' or project.submitted_by=$2)
	and (($7 and project.id=any($8::bigint[])) or (not $7 and ($3='' or project.slug ilike '%%'||$3||'%%' or project.public_id ilike '%%'||$3||'%%'
		or project.primary_name ilike '%%'||$3||'%%' or project.summary ilike '%%'||$3||'%%'
		or exists(select 1 from simple_project_localizations localization where localization.project_id=project.id
			and (localization.name ilike '%%'||$3||'%%' or localization.summary ilike '%%'||$3||'%%')))))
	and (cardinality($4::text[])=0 or project.categories @> $4::text[])
 and (cardinality($5::text[])=0
		or $18='all' and project.minecraft_versions @> $5::text[]
		or $18='any' and project.minecraft_versions && $5::text[])
	and (cardinality($6::text[])=0 or project.loaders && $6::text[])
	and (cardinality($9::text[])=0 or project.features @> $9::text[])
 and (cardinality($10::text[])=0 or project.resolution=any($10::text[]))
	and (cardinality($11::text[])=0 or project.performance=any($11::text[]))
	and (cardinality($12::text[])=0 or project.map_size=any($12::text[]))
	and (cardinality($13::text[])=0 or exists(select 1 from simple_project_parent_refs parent
		left join mods parent_mod on parent.target_type='mod' and parent_mod.id=parent.target_id and parent_mod.review_status='approved'
		left join modpacks parent_pack on parent.target_type='modpack' and parent_pack.id=parent.target_id and parent_pack.review_status='approved'
		left join simple_projects parent_project on parent.target_type=parent_project.project_type and parent_project.id=parent.target_id and parent_project.review_status='approved'
		where parent.project_id=project.id and (parent.target_id is null or coalesce(parent_mod.id,parent_pack.id,parent_project.id) is not null)
		and ` + simpleParentKeySQL("parent") + `=any($13::text[])))
	and (cardinality($14::text[])=0 or project.official_status=any($14::text[]))
	and (cardinality($15::text[])=0 or project.source_status=any($15::text[]))
	and (cardinality($16::text[])=0 or project.license=any($16::text[]))
	and ($17::integer=0 or $17>0 and project.updated_at>=now()-make_interval(days=>$17)
		or $17<0 and project.updated_at<now()-make_interval(days=>abs($17)))`

func (s *Server) simpleProjects(w http.ResponseWriter, r *http.Request) {
	setPrivateProjectHeaders(w)
	projectType := normalizeSimpleProjectType(r.PathValue("projectType"))
	if projectType == "" {
		writeError(w, http.StatusNotFound, "project type not found")
		return
	}
	if r.Method == http.MethodPost {
		s.createSimpleProject(w, r, projectType)
		return
	}
	claims := currentClaims(r)
	requestedLocale, validLocale := simpleProjectCatalogLocale(r)
	query, validQuery := parseCatalogQuery(r.URL.Query().Get("q"))
	excludeSiteID, exclusionErr := parseCatalogSlugExclusion(r.URL.Query())
	categories, validCategories := parseCatalogList(r.URL.Query().Get("category"), 20)
	versions, validVersions := parseCatalogList(r.URL.Query().Get("version"), 20)
	loaders, validLoaders := parseCatalogList(r.URL.Query().Get("loader"), 20)
	features, validFeatures := parseCatalogList(r.URL.Query().Get("feature"), 20)
	resolutions, validResolutions := parseCatalogList(r.URL.Query().Get("resolution"), 20)
	performances, validPerformances := parseCatalogList(r.URL.Query().Get("performance"), 20)
	mapSizes, validMapSizes := parseCatalogList(r.URL.Query().Get("mapSize"), 20)
	parents, validParents := parseCatalogList(strings.Join(r.URL.Query()["parent"], ","), 20)
	statuses, validStatuses := parseCatalogList(r.URL.Query().Get("status"), 10)
	sources, validSources := parseCatalogList(r.URL.Query().Get("source"), 10)
	licenses, validLicenses := parseCatalogList(r.URL.Query().Get("license"), 20)
	updatedDays, validUpdated := parseCatalogUpdatedRange(r.URL.Query().Get("updated"))
	versionMode, validVersionMode := parseCatalogVersionMode(r.URL.Query().Get("versionMode"))
	if !validLocale || !validQuery || exclusionErr != nil || !validCategories || !validVersions || !validLoaders || !validFeatures || !validResolutions ||
		!validPerformances || !validMapSizes || !validParents || !validStatuses || !validSources ||
		!validLicenses || !validUpdated || !validVersionMode || !validSimpleProjectOptions(projectType, loaders, categories, features) ||
		!everyCatalogValueAllowed(statuses, allowedModStatuses) || !everyCatalogValueAllowed(sources, allowedModSourceStatuses) ||
		!everyCatalogValueAllowed(licenses, allowedModLicenses) {
		writeError(w, http.StatusBadRequest, "invalid catalog filter")
		return
	}
	rawSort := r.URL.Query().Get("sort")
	sort, validSort := parseCatalogSort(rawSort)
	direction, validDirection := parseCatalogSortDirection(r.URL.Query().Get("order"), sort)
	if !validSort || !validDirection || sort == catalogSortRelevance && direction == catalogSortAscending && query != "" {
		writeError(w, http.StatusBadRequest, "invalid catalog sort")
		return
	}
	limit := boundedLimit(r.URL.Query().Get("limit"), 24, 100)
	offset := boundedOffset(r.URL.Query().Get("offset"))
	indexed := indexedSearchPage{}
	exactMatch := false
	filtered := len(categories)+len(versions)+len(loaders)+len(features)+len(resolutions)+len(performances)+
		len(mapSizes)+len(parents)+len(statuses)+len(sources)+len(licenses) > 0 || updatedDays != 0
	if query != "" {
		budget, cancel := context.WithTimeout(r.Context(), 3500*time.Millisecond)
		defer cancel()
		r = r.WithContext(budget)
	}
	if catalogSortUsesSearchIndex(sort) && !filtered && excludeSiteID == "" {
		indexed = s.searchProjectPage(r.Context(), query, projectType, firstCatalogValue(categories), firstCatalogValue(versions), firstCatalogValue(loaders), claims, limit, offset, r.URL.Query().Get("includeTotal") != "false")
	}
	if !indexed.Used && query != "" {
		bounded, release := searchSQLBudget(w, r)
		if release == nil {
			return
		}
		defer release()
		r = bounded
		// A complete, visible public ID can use the unique index. Keep the
		// ordinary type, visibility and facet predicates on the final read.
		if id := strings.ToLower(query); validCatalogPublicID(id) {
			var exact int64
			err := s.db.QueryRow(r.Context(), `select id from simple_projects where public_id=$1 and project_type=$2 and (review_status='approved' or submitted_by=$3)`, id, projectType, claims.Subject).Scan(&exact)
			if err == nil {
				query = ""
				exactMatch = true
				indexed.IDs = []int64{exact}
			} else if !errors.Is(err, pgx.ErrNoRows) {
				writeSearchError(w, r, "failed to resolve project ID")
				return
			}
		}
	}
	databaseOffset := offset
	if indexed.Used {
		databaseOffset = 0
	}
	var total int
	if indexed.Used {
		total = indexed.Total
	}
	orderSQL := catalogOrderSQL(sort, direction, indexed.Used, 8,
		"coalesce(project.published_at,project.created_at)", "project.updated_at", "project.id", "project.primary_name")
	if sort == catalogSortRelevance && !indexed.Used && query != "" {
		orderSQL = catalogRelevanceOrder("project", "public_id", "$3")
	}
	rows, err := s.db.Query(r.Context(), `with matched as materialized (select project.id from simple_projects project `+simpleProjectCatalogFilter+` and ($19='' or project.slug<>$19)),
    page as (select project.id,project.public_id,project.project_type,project.slug,project.default_locale,
		project.abbreviation,project.minecraft_versions,project.loaders,project.categories,project.features,project.resolution,
		project.performance,project.map_size,project.official_status,project.source_status,project.license,project.icon_url,
		project.review_status,project.created_at,project.updated_at,project.published_at,row_number() over(order by `+orderSQL+`) pos from matched join simple_projects project using(id)
		left join public_routes popularity_route on popularity_route.entity_type=project.project_type and popularity_route.internal_id=project.id
		left join content_popularity_stats popularity on popularity.object_route_id=popularity_route.id
		order by `+orderSQL+` limit $20 offset $21)
    select page.*,(select count(*) from matched) from (values(1)) singleton(n) left join page on true order by page.pos`, projectType, claims.Subject, query, categories, versions, loaders,
		indexed.Used || exactMatch, indexed.IDs, features, resolutions, performances, mapSizes, parents, statuses, sources,
		licenses, updatedDays, versionMode, excludeSiteID, limit, databaseOffset)
	if err != nil {
		writeSearchError(w, r, "failed to load projects")
		return
	}
	defer rows.Close()
	items := make([]simpleProjectCatalogCard, 0)
	for rows.Next() {
		if rows.RawValues()[0] == nil {
			var count int
			dest := make([]any, len(rows.RawValues()))
			dest[len(dest)-1] = &count
			if err = rows.Scan(dest...); err != nil {
				writeSearchError(w, r, "failed to count projects")
				return
			}
			if !indexed.Used {
				total = count
			}
			continue
		}
		var count int
		item, scanErr := scanSimpleProjectCatalogCard(rows, &count)
		if !indexed.Used {
			total = count
		}
		if scanErr != nil {
			writeSearchError(w, r, "failed to decode project")
			return
		}
		items = append(items, item)
	}
	if err = rows.Err(); err != nil {
		writeSearchError(w, r, "failed to load project details")
		return
	}
	rows.Close()
	if err = s.loadSimpleProjectCatalogAssociations(r.Context(), items, requestedLocale); err != nil {
		writeSearchError(w, r, "failed to load project details")
		return
	}
	ossCfg := s.ossConfigFromSettings(r.Context())
	iconURLs := make([]string, len(items))
	for index := range items {
		iconURLs[index] = items[index].IconURL
	}
	iconURLs, err = s.resolveStoredOSSImageURLsWithConfig(r.Context(), ossCfg, iconURLs)
	if err != nil {
		writeError(w, http.StatusBadGateway, "failed to generate project icon URL")
		return
	}
	for index := range items {
		items[index].IconURL = iconURLs[index]
	}
	writeBoundedCatalogJSON(w, map[string]any{"items": items, "total": total})
}

func (s *Server) simpleProjectItem(w http.ResponseWriter, r *http.Request) {
	setPrivateProjectHeaders(w)
	projectType := normalizeSimpleProjectType(r.PathValue("projectType"))
	siteID := normalizeModSiteID(r.PathValue("siteId"))
	if projectType == "" || siteID == "" {
		writeError(w, http.StatusNotFound, "project not found")
		return
	}
	if r.Method == http.MethodPut {
		s.createSimpleProjectRevision(w, r, projectType, siteID)
		return
	}
	item, err := simpleProjectBySiteID(r.Context(), s.db, projectType, siteID, currentClaims(r).Subject, false)
	if err != nil {
		writeProjectReadError(w, err, "project")
		return
	}
	item.CanEdit = canEditSimpleProject(currentClaims(r), item)
	ossCfg := s.ossConfigFromSettings(r.Context())
	imageFields := appendProjectAuthorImages([]*string{&item.IconURL}, item.Authors)
	for i := range item.ParentProjects {
		imageFields = append(imageFields, &item.ParentProjects[i].IconURL)
	}
	if err = s.resolveProjectImageFields(r.Context(), ossCfg, imageFields); err != nil {
		writeError(w, http.StatusBadGateway, "failed to generate project image URLs")
		return
	}
	writeJSON(w, http.StatusOK, item)
}

func (s *Server) simpleProjectIcon(w http.ResponseWriter, r *http.Request) {
	projectType := normalizeSimpleProjectType(r.PathValue("projectType"))
	siteID := normalizeModSiteID(r.PathValue("siteId"))
	if projectType == "" || siteID == "" {
		writeError(w, http.StatusBadRequest, "project icon path is invalid")
		return
	}
	var iconURL string
	var parentAllowsAnonymous bool
	err := s.db.QueryRow(r.Context(), `select icon_url,coalesce(review_status='approved' or submitted_by=0,false) from simple_projects
		where project_type=$1 and slug=$2 and (review_status='approved' or submitted_by=$3)`,
		projectType, siteID, currentClaims(r).Subject).Scan(&iconURL, &parentAllowsAnonymous)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && strings.TrimSpace(iconURL) == "") {
		writeError(w, http.StatusNotFound, "project icon does not exist")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load project icon")
		return
	}
	s.redirectStoredRasterURLWithPublicEmbedding(w, r, iconURL, parentAllowsAnonymous)
}

func (s *Server) simpleProjectEditor(w http.ResponseWriter, r *http.Request) {
	setPrivateProjectHeaders(w)
	item, err := simpleProjectBySiteID(r.Context(), s.db, normalizeSimpleProjectType(r.PathValue("projectType")),
		normalizeModSiteID(r.PathValue("siteId")), currentClaims(r).Subject, true)
	if err != nil {
		writeProjectReadError(w, err, "project")
		return
	}
	if !canEditSimpleProject(currentClaims(r), item) {
		writeError(w, http.StatusForbidden, "permission denied")
		return
	}
	item.CanEdit = true
	writeJSON(w, http.StatusOK, item)
}

func (s *Server) createSimpleProject(w http.ResponseWriter, r *http.Request, projectType string) {
	claims := currentClaims(r)
	if !claimsAllow(claims, "project.create."+projectType) {
		writeCreateDenied(w)
		return
	}
	var snapshot simpleProjectSnapshot
	if decodeJSON(r, &snapshot) != nil {
		writeError(w, http.StatusBadRequest, "invalid project")
		return
	}
	cmd := projectCreationCommand{claims: currentClaims(r), request: r}
	result, err := s.executeSimpleProjectCreation(r.Context(), cmd, projectType, snapshot)
	if err != nil {
		writeCreationFailure(w, err)
		return
	}
	if !s.requireSecurityVersionRefresh(w, r, "create_simple_project", 0,
		s.refreshProjectACLVersion(r.Context())) {
		return
	}
	writeJSON(w, 201, result.Response)
}

func (s *Server) executeSimpleProjectCreation(ctx context.Context, cmd projectCreationCommand, projectType string, snapshot simpleProjectSnapshot) (projectCreationTransactionResult, error) {
	claims, r := cmd.claims, cmd.request
	snapshot.ProjectType = projectType
	if err := normalizeAndValidateSimpleProject(&snapshot); err != nil {
		return projectFailure(http.StatusBadRequest, err.Error(), err)
	}
	publicID, err := availableModUniqueID(ctx, s.db)
	if err != nil {
		return projectFailure(http.StatusInternalServerError, "failed to allocate project ID", err)
	}
	if err = s.prepareImportedSimpleProjectAssets(ctx, &snapshot, publicID, claims.Subject); err != nil {
		return projectCreationTransactionResult{}, err
	}
	// External mirroring reads settings and registers files through the pool.
	// Keep slug allocation, parent checks and final live-file locks in the Tx.
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return projectFailure(http.StatusInternalServerError, "failed to start project creation", err)
	}
	defer tx.Rollback(ctx)
	if _, err = authoritativeMinecraftVersionCodes(ctx, tx, snapshot.MinecraftVersions, 500); err != nil {
		if errors.Is(err, errUnknownMinecraftVersionCodes) || errors.Is(err, errInvalidMinecraftVersionCodes) {
			return projectFailure(400, err.Error(), err)
		}
		return projectFailure(503, "version catalog unavailable", err)
	}
	parents, err := resolveSimpleProjectParentsTx(ctx, tx, snapshot.ParentProjects)
	if err != nil {
		return projectCreationTransactionResult{}, projectParentFailure{err}
	}
	if snapshot.SiteID == "" {
		snapshot.SiteID, err = availableSimpleProjectSiteID(ctx, tx, projectType, defaultSimpleProjectLocalization(snapshot).Name)
	} else {
		err = ensureSimpleProjectSiteIDAvailable(ctx, tx, projectType, snapshot.SiteID, 0)
	}
	if err != nil {
		if errors.Is(err, errSimpleProjectSiteIDTaken) {
			return projectFailure(http.StatusConflict, "project site ID is already used", err)
		} else {
			return projectFailure(http.StatusInternalServerError, "failed to allocate project site ID", err)
		}
	}
	ossCfg := s.ossConfigFromSettingsWithQueryer(ctx, tx)
	snapshot.IconURL, err = validateCreationIcon(ctx, tx, ossCfg, snapshot.IconURL, snapshot.SubmissionMethod, projectType, publicID, claims.Subject)
	if err != nil {
		return projectCreationTransactionResult{}, err
	}
	claims, reviewStatus, err := cmd.authorize(ctx, tx, projectType)
	if err != nil {
		return projectCreationTransactionResult{}, err
	}
	localization := defaultSimpleProjectLocalization(snapshot)
	var projectID int64
	err = tx.QueryRow(ctx, `insert into simple_projects(public_id,project_type,slug,default_locale,primary_name,summary,
		body_markdown,abbreviation,minecraft_versions,loaders,categories,features,resolution,performance,map_size,
		official_status,source_status,license,curseforge_project_id,modrinth_project_id,icon_url,search_keywords,
		submission_method,review_status,submitted_by,published_at) values($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,
		$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24,$25,case when $24='approved' then now() else null end) returning id`,
		publicID, projectType, snapshot.SiteID, snapshot.DefaultLocale, localization.Name, localization.Summary,
		localization.BodyMarkdown, snapshot.Abbreviation, snapshot.MinecraftVersions, snapshot.Loaders, snapshot.Categories,
		snapshot.Features, snapshot.Resolution, snapshot.Performance, snapshot.MapSize, snapshot.OfficialStatus,
		snapshot.SourceStatus, snapshot.License, snapshot.CurseForgeProjectID, snapshot.ModrinthProjectID, snapshot.IconURL,
		snapshot.SearchKeywords, snapshot.SubmissionMethod, reviewStatus, claims.Subject).Scan(&projectID)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == "simple_projects_project_type_slug_key" {
			return projectFailure(409, "project site ID is already used", err)
		}
		logCatalogEditorReadFailure("insert simple project", err)
		return projectFailure(503, "failed to save project", err)
	}
	if err = validateSimpleProjectGalleryTx(ctx, tx, 0, claims.Subject, snapshot.GalleryImages); err != nil {
		if errors.Is(err, errProjectBindingChanged) {
			return projectFailure(http.StatusBadRequest, err.Error(), err)
		}
		return projectFailure(503, "gallery validation unavailable", err)
	}
	if err = bindNewCreatorIdentities(ctx, tx, snapshot.Authors, claims.Subject, r); err != nil {
		return projectCreationTransactionResult{}, err
	}
	raw, _ := json.Marshal(snapshot)
	created, err := createContentRevisionTx(ctx, tx, createContentRevisionParams{
		EntityType: projectType, EntityID: projectID, AggregateType: simpleProjectAggregate, AggregateKey: publicID,
		Snapshot: raw, ActorID: claims.Subject, Source: snapshot.SubmissionMethod, Status: reviewStatus,
		Metadata: map[string]any{"projectType": projectType, "siteId": snapshot.SiteID, "initial": true}, Request: r,
	})
	if err != nil {
		if errors.Is(err, errReviewInProgress) {
			return projectFailure(http.StatusConflict, errReviewInProgress.Error(), err)
		} else {
			return projectFailure(http.StatusInternalServerError, "failed to create project revision", err)
		}
	}
	canManageAuthors, canManageTeams := projectRelationshipPermissionsForClaims(claims)
	if reviewStatus == "approved" {
		if err = applySimpleProjectSnapshotTx(ctx, tx, projectID, created.RevisionID, claims.Subject,
			canManageAuthors, canManageTeams, snapshot, parents); err == nil {
			err = resolveContentReviewTx(ctx, r, tx, created.ChangeRequestID, claims.Subject, "approved", "automatic approval", true)
		}
		if err != nil {
			return projectFailure(http.StatusInternalServerError, "failed to publish project", err)
		}
	} else if err = replaceSimpleProjectAssociationsTx(ctx, tx, projectID, projectType, created.RevisionID,
		claims.Subject, false, canManageAuthors, canManageTeams, snapshot, parents); err != nil {
		return projectFailure(http.StatusInternalServerError, "failed to save project relations", err)
	}
	if err = adoptExternalImages(ctx, tx, ossCfg, snapshot.IconURL, snapshot.Authors, claims.Subject); err != nil {
		return projectFailure(500, "failed to adopt imported images", err)
	}
	result := projectCreationTransactionResult{
		ProjectType: projectType, ProjectID: projectID, ProjectPublicID: publicID, SiteID: snapshot.SiteID,
		ProjectTitle: localization.Name, TargetURL: simpleProjectWebPath(projectType, url.PathEscape(snapshot.SiteID)),
		ReviewStatus: reviewStatus, ChangeRequestID: created.ChangeRequestID, ChangeRequestUID: created.ChangeRequestPublicID,
	}
	if err = cmd.finish(ctx, tx, result); err != nil {
		if cmd.hook != nil {
			return projectCreationTransactionResult{}, err
		}
		return projectFailure(500, "failed to persist project activity", err)
	}
	item, err := simpleProjectBySiteID(ctx, tx, projectType, snapshot.SiteID, claims.Subject, true)
	if err != nil {
		return projectFailure(http.StatusInternalServerError, "failed to read created project", err)
	}
	item.CanEdit = canEditSimpleProject(claims, item)
	item.SubmissionRevisionID = created.RevisionPublicID
	item.ChangeRequestID = created.ChangeRequestPublicID
	if err = commitProject(ctx, r, tx, publicID, snapshot.SiteID, reviewStatus, item.SubmissionRevisionID, item.ChangeRequestID); err != nil {
		return projectFailure(http.StatusInternalServerError, "failed to commit project", err)
	}
	result.Response = item
	return result, nil
}

func (s *Server) createSimpleProjectRevision(w http.ResponseWriter, r *http.Request, projectType, siteID string) {
	claims := currentClaims(r)
	current, err := simpleProjectBySiteID(r.Context(), s.db, projectType, siteID, claims.Subject, true)
	if err != nil {
		writeProjectReadError(w, err, "project")
		return
	}
	if !canEditSimpleProject(claims, current) {
		writeError(w, http.StatusForbidden, "permission denied")
		return
	}
	var request struct {
		Snapshot       simpleProjectSnapshot `json:"snapshot"`
		BaseRevisionID string                `json:"baseRevisionId"`
		ChangeReason   string                `json:"changeReason"`
	}
	if decodeJSON(r, &request) != nil {
		writeError(w, http.StatusBadRequest, "invalid project revision")
		return
	}
	request.Snapshot.ProjectType = projectType
	if err = normalizeAndValidateSimpleProject(&request.Snapshot); err != nil {
		if !writeProjectIconFailure(w, err) {
			writeError(w, http.StatusBadRequest, err.Error())
		}
		return
	}
	if !validModSiteID(request.Snapshot.SiteID) {
		writeError(w, http.StatusBadRequest, errSimpleProjectRevisionSiteID.Error())
		return
	}
	if err = ensureSimpleProjectSiteIDAvailable(r.Context(), s.db, projectType, request.Snapshot.SiteID, current.ID); err != nil {
		if errors.Is(err, errSimpleProjectSiteIDTaken) {
			writeError(w, http.StatusConflict, "project site ID is already used")
		} else {
			writeError(w, http.StatusInternalServerError, "failed to validate project site ID")
		}
		return
	}
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to start project revision")
		return
	}
	defer tx.Rollback(r.Context())
	if !validateSimpleVersions(w, r, tx, request.Snapshot.MinecraftVersions, 400) {
		return
	}
	parents, err := resolveSimpleProjectParentsTx(r.Context(), tx, request.Snapshot.ParentProjects)
	if err != nil {
		writeSimpleProjectParentValidationError(w, err)
		return
	}
	request.Snapshot.IconURL, err = s.validateRevisionIcon(r.Context(), tx, request.Snapshot.IconURL, claims.Subject)
	if err != nil {
		writeProjectIconFailure(w, err)
		return
	}
	if err = validateSimpleProjectGalleryTx(r.Context(), tx, current.ID, claims.Subject, request.Snapshot.GalleryImages); err != nil {
		writeGalleryValidationError(w, err)
		return
	}
	var baseRevision *int64
	if request.BaseRevisionID != "" {
		var value int64
		if err = tx.QueryRow(r.Context(), `select id from content_revisions where public_id=$1 and aggregate_type=$2 and aggregate_key=$3`,
			request.BaseRevisionID, simpleProjectAggregate, current.PublicID).Scan(&value); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				writeError(w, 409, "base revision is invalid")
			} else {
				reviewReadError(w, err, "project revision")
			}
			return
		}
		baseRevision = &value
	}
	raw, _ := json.Marshal(request.Snapshot)
	created, ok := createManualProjectEdit(w, r, tx, createContentRevisionParams{
		EntityType: projectType, EntityID: current.ID, AggregateType: simpleProjectAggregate, AggregateKey: current.PublicID,
		BaseRevision: baseRevision, Snapshot: raw, Reason: strings.TrimSpace(request.ChangeReason),
		Source: "user", Metadata: map[string]any{"projectType": projectType, "siteId": request.Snapshot.SiteID}, Request: r,
	})
	if !ok {
		return
	}
	claims = created.actor
	status := created.status
	if status == "approved" {
		canManageAuthors, canManageTeams := projectRelationshipPermissionsForClaims(claims)
		if err = applySimpleProjectSnapshotTx(r.Context(), tx, current.ID, created.RevisionID, claims.Subject,
			canManageAuthors, canManageTeams, request.Snapshot, parents); err == nil {
			err = resolveContentReviewTx(r.Context(), r, tx, created.ChangeRequestID, claims.Subject, "approved", "automatic approval", true)
		}
	}
	if writeCreatorChoice(w, err) {
		return
	}
	if errors.Is(err, errSimpleProjectSiteIDTaken) {
		writeAPIError(w, 409, "PROJECT_SLUG_TAKEN", "project site ID is already used", 0, nil)
		return
	}
	if errors.Is(err, errProjectModerationHidden) {
		writeError(w, http.StatusConflict, errProjectModerationHidden.Error())
		return
	}
	if err == nil {
		if intentErr := enqueueRequestActivityTx(r, tx); intentErr != nil {
			writeError(w, http.StatusInternalServerError, "failed to persist project activity")
			return
		}
	}
	if err != nil || tx.Commit(r.Context()) != nil {
		writeError(w, http.StatusInternalServerError, "failed to save project revision")
		return
	}
	if !s.requireSecurityVersionRefresh(w, r, "create_simple_project_revision", 0,
		s.refreshProjectACLVersion(r.Context())) {
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"id": created.RevisionPublicID, "status": status, "siteId": request.Snapshot.SiteID, "changeRequestId": created.ChangeRequestPublicID})
}

func normalizeAndValidateSimpleProject(snapshot *simpleProjectSnapshot) error {
	return normalizeAndValidateSimpleProjectDraft(snapshot, false)
}

func normalizeAndValidateSimpleProjectDraft(snapshot *simpleProjectSnapshot, allowMissingAddonParent bool) error {
	snapshot.ProjectType = normalizeSimpleProjectType(snapshot.ProjectType)
	snapshot.SiteID = normalizeModSiteID(snapshot.SiteID)
	snapshot.DefaultLocale = normalizeContentLocale(snapshot.DefaultLocale)
	snapshot.Abbreviation = strings.TrimSpace(snapshot.Abbreviation)
	if len(snapshot.MinecraftVersions) > 500 {
		return errInvalidMinecraftVersionCodes
	}
	snapshot.MinecraftVersions = uniqueTrimmed(snapshot.MinecraftVersions, 500)
	snapshot.Loaders = normalizedSimpleProjectOptions(snapshot.Loaders)
	snapshot.Categories = normalizedSimpleProjectOptions(snapshot.Categories)
	snapshot.Features = normalizedSimpleProjectOptions(snapshot.Features)
	snapshot.Resolution = strings.ToLower(strings.TrimSpace(snapshot.Resolution))
	snapshot.Performance = strings.ToLower(strings.TrimSpace(snapshot.Performance))
	snapshot.MapSize = strings.ToLower(strings.TrimSpace(snapshot.MapSize))
	snapshot.OfficialStatus = strings.TrimSpace(snapshot.OfficialStatus)
	snapshot.SourceStatus = strings.TrimSpace(snapshot.SourceStatus)
	snapshot.License = strings.TrimSpace(snapshot.License)
	snapshot.CurseForgeProjectID = strings.TrimSpace(snapshot.CurseForgeProjectID)
	snapshot.ModrinthProjectID = strings.TrimSpace(snapshot.ModrinthProjectID)
	snapshot.IconURL = strings.TrimSpace(snapshot.IconURL)
	snapshot.SearchKeywords = uniqueTrimmed(snapshot.SearchKeywords, 80)
	snapshot.SubmissionMethod = strings.ToLower(strings.TrimSpace(snapshot.SubmissionMethod))
	if snapshot.ProjectType == "" || !validContentLocaleTag(snapshot.DefaultLocale) || !isEditableContentLocale(snapshot.DefaultLocale) || snapshot.SiteID != "" && !validModSiteID(snapshot.SiteID) ||
		!allowedModStatuses[snapshot.OfficialStatus] || !allowedModSourceStatuses[snapshot.SourceStatus] ||
		!allowedModLicenses[snapshot.License] || !stringSet("manual", "modrinth", "curseforge")[snapshot.SubmissionMethod] {
		return errors.New("invalid project identity or status")
	}
	if len(snapshot.MinecraftVersions) == 0 && !(allowMissingAddonParent && len(snapshot.UnmappedVersions) > 0) {
		return errors.New("at least one Minecraft version is required")
	}
	if !validSimpleProjectOptions(snapshot.ProjectType, snapshot.Loaders, snapshot.Categories, snapshot.Features) {
		return errors.New("invalid project classification")
	}
	if !allowMissingAddonParent && (snapshot.ProjectType == "plugin" || snapshot.ProjectType == "shader_pack" || (snapshot.ProjectType == "datapack" && len(snapshot.SuggestedLoaders) > 0)) && len(snapshot.Loaders) == 0 {
		return errors.New("at least one loader is required")
	}
	if snapshot.ProjectType == "resource_pack" && !stringSet("", "8x_or_lower", "16x", "32x", "48x", "64x", "128x", "256x", "512x_or_higher")[snapshot.Resolution] ||
		snapshot.ProjectType == "shader_pack" && !stringSet("", "potato", "low", "medium", "high", "cinematic", "supercomputer")[snapshot.Performance] ||
		snapshot.ProjectType == "map" && !stringSet("", "tiny", "small", "medium", "large", "huge")[snapshot.MapSize] {
		return errors.New("invalid project-specific classification")
	}
	if snapshot.IconURL != "" && !validHTTPURL(snapshot.IconURL) {
		return iconFailure("PROJECT_IMAGE_INVALID", "url", errInvalidStoredProjectIcon)
	}
	localizations := make([]simpleProjectLocalization, 0, len(snapshot.Localizations))
	seenLocales := map[string]bool{}
	for _, localization := range snapshot.Localizations {
		localization.Locale = normalizeContentLocale(localization.Locale)
		localization.Name = strings.TrimSpace(localization.Name)
		localization.Summary = strings.TrimSpace(localization.Summary)
		localization.BodyMarkdown = strings.TrimSpace(localization.BodyMarkdown)
		if !validContentLocaleTag(localization.Locale) || !isEditableContentLocale(localization.Locale) || localization.Name == "" || seenLocales[localization.Locale] || len([]rune(localization.Name)) > 160 || len([]rune(localization.Summary)) > 500 || len(localization.BodyMarkdown) > 1<<20 {
			return errors.New("invalid project localization")
		}
		seenLocales[localization.Locale] = true
		localizations = append(localizations, localization)
	}
	snapshot.Localizations = localizations
	if !seenLocales[snapshot.DefaultLocale] {
		return errors.New("the default language content is required")
	}
	links, linkErr := normalizeProjectLinks(snapshot.Links)
	if linkErr != nil {
		return linkErr
	}
	if len(links) == 0 {
		return errors.New("at least one related link is required")
	}
	snapshot.Links = links
	authors, err := normalizeProjectAuthors(snapshot.Authors)
	if err != nil {
		return err
	}
	snapshot.Authors = authors
	if snapshot.GalleryImages == nil {
		snapshot.GalleryImages = []modGalleryImagePayload{}
	}
	if len(snapshot.GalleryImages) > 32 {
		return errors.New("project contains too many gallery images")
	}
	parents := make([]simpleProjectParent, 0, len(snapshot.ParentProjects))
	seenParents := map[string]bool{}
	for _, parent := range snapshot.ParentProjects {
		parent.Type = strings.ToLower(strings.TrimSpace(parent.Type))
		parent.PublicID = strings.ToLower(strings.TrimSpace(parent.PublicID))
		parent.Identifier = strings.TrimSpace(parent.Identifier)
		if parent.PublicID != "" {
			parent.Identifier = ""
		}
		keyID, valid := projectReferenceIdentity(parent.Identifier)
		if !simpleProjectParentTypes[parent.Type] || parent.PublicID == "" && !valid || parent.PublicID != "" && !validCatalogPublicID(parent.PublicID) {
			return errors.New("invalid parent project reference")
		}
		key := parent.Type + "\x00" + parent.PublicID + "\x00" + keyID
		if !seenParents[key] {
			seenParents[key] = true
			parents = append(parents, parent)
		}
	}
	if snapshot.ProjectType == "addon" && len(parents) == 0 && !allowMissingAddonParent {
		return errors.New("an add-on requires at least one parent project")
	}
	if snapshot.ProjectType != "addon" {
		parents = []simpleProjectParent{}
	}
	snapshot.ParentProjects = parents
	return nil
}

func (s *Server) prepareImportedSimpleProjectAssets(ctx context.Context, snapshot *simpleProjectSnapshot, publicID string, actorID int64) error {
	if snapshot.SubmissionMethod == "manual" {
		return nil
	}
	for index := range snapshot.Authors {
		author := &snapshot.Authors[index]
		if author.CreatorID != "" || author.AvatarURL == "" {
			continue
		}
		kind := author.Kind
		if kind == "" {
			kind = "author"
		}
		avatar, err := s.mirrorExternalCreatorAvatar(ctx, author.AvatarURL, kind, author.Name, actorID)
		if err != nil {
			log.Printf("store imported %s author avatar: provider=%s error_type=%T", snapshot.ProjectType, snapshot.SubmissionMethod, err)
			author.AvatarURL = ""
			continue
		}
		author.AvatarURL = avatar.URL
		author.AvatarFileID, author.AvatarInternalID = &avatar.FilePublicID, &avatar.FileInternalID
	}
	if snapshot.IconURL != "" {
		iconURL, err := s.mirrorExternalProjectIcon(ctx, snapshot.IconURL, snapshot.ProjectType, publicID, actorID)
		if err != nil {
			return err
		}
		snapshot.IconURL = iconURL
	}
	return nil
}

func normalizedSimpleProjectOptions(values []string) []string {
	for index := range values {
		values[index] = strings.ToLower(strings.TrimSpace(values[index]))
	}
	return uniqueTrimmed(values, 100)
}

var simpleProjectLoaders = map[string]map[string]bool{
	"plugin":        stringSet("bukkit", "spigot", "paper", "purpur", "folia", "sponge", "bungeecord", "waterfall", "velocity"),
	"map":           {},
	"resource_pack": {},
	"shader_pack":   stringSet("optifine", "iris", "oculus", "canvas"),
	"datapack":      stringSet("vanilla", "fabric", "forge", "neoforge", "quilt"),
	"addon":         stringSet("vanilla", "fabric", "forge", "neoforge", "quilt", "bukkit", "spigot", "paper"),
}

func validSimpleProjectOptions(projectType string, loaders, categories, features []string) bool {
	return everySimpleProjectOptionAllowed(loaders, simpleProjectLoaders[projectType]) &&
		everySimpleProjectOptionAllowed(categories, simpleProjectCategoryLabels[projectType]) &&
		everySimpleProjectOptionAllowed(features, simpleProjectFeatureLabels[projectType])
}

func everySimpleProjectOptionAllowed[T any](values []string, allowed map[string]T) bool {
	for _, value := range values {
		if _, ok := allowed[value]; !ok {
			return false
		}
	}
	return true
}

func defaultSimpleProjectLocalization(snapshot simpleProjectSnapshot) simpleProjectLocalization {
	for _, localization := range snapshot.Localizations {
		if localization.Locale == snapshot.DefaultLocale {
			return localization
		}
	}
	return simpleProjectLocalization{}
}

var errUnavailableSimpleProjectParent = errors.New("selected parent project is not published")

type simpleProjectParentBatch struct {
	types       []string
	targetIDs   []int64
	identifiers []string
}

// Lock the published source rows until the surrounding submission or approval
// commits. WITH ORDINALITY keeps raw references interleaved with resolved ones.
func resolveSimpleProjectParentsTx(ctx context.Context, tx pgx.Tx, parents []simpleProjectParent) (simpleProjectParentBatch, error) {
	batch := simpleProjectParentBatch{
		types:       make([]string, len(parents)),
		targetIDs:   make([]int64, len(parents)),
		identifiers: make([]string, len(parents)),
	}
	publicIDs := make([]string, len(parents))
	want := 0
	for i, parent := range parents {
		if parent.PublicID != "" {
			parent.Identifier = ""
		}
		batch.types[i], batch.identifiers[i], publicIDs[i] = parent.Type, parent.Identifier, parent.PublicID
		if parent.PublicID != "" {
			want++
		}
	}
	if want == 0 {
		return batch, nil
	}
	rows, err := tx.Query(ctx, `with requested as (
		select input.ordinal,route.entity_type,route.internal_id
		from unnest($1::text[], $2::text[]) with ordinality input(kind,public_id,ordinal)
		join public_routes route on route.entity_type=input.kind and route.public_id=input.public_id
		where input.public_id<>''
	), locked_mods as (
		select req.ordinal, m.id from requested req join mods m on req.entity_type='mod' and m.id=req.internal_id
		where m.review_status='approved' order by m.id for share of m
	), locked_modpacks as (
		select req.ordinal, p.id from requested req join modpacks p on req.entity_type='modpack' and p.id=req.internal_id
		where p.review_status='approved' order by p.id for share of p
	), locked_projects as (
		select req.ordinal, p.id from requested req join simple_projects p on p.project_type=req.entity_type and p.id=req.internal_id
		where p.review_status='approved' order by p.id for share of p
	)
	select * from locked_mods union all select * from locked_modpacks union all select * from locked_projects`, batch.types, publicIDs)
	if err != nil {
		return simpleProjectParentBatch{}, err
	}
	defer rows.Close()
	resolved := 0
	for rows.Next() {
		var ordinal int
		var id int64
		if err = rows.Scan(&ordinal, &id); err != nil {
			return simpleProjectParentBatch{}, err
		}
		batch.targetIDs[ordinal-1] = id
		resolved++
	}
	if err = rows.Err(); err != nil {
		return simpleProjectParentBatch{}, err
	}
	if resolved != want {
		return simpleProjectParentBatch{}, errUnavailableSimpleProjectParent
	}
	return batch, nil
}

func (parents simpleProjectParentBatch) insertTx(ctx context.Context, tx pgx.Tx, projectID int64) error {
	_, err := tx.Exec(ctx, `with desired as materialized (
        select kind,tid,raw,ord-1 pos from unnest($2::text[], $3::bigint[], $4::text[]) with ordinality input(kind,tid,raw,ord)
    ), removed as (
        delete from simple_project_parent_refs p where p.project_id=$1 and not exists(
            select from desired d where (p.target_type,coalesce(p.target_id,0),p.raw_identifier)=(d.kind,d.tid,d.raw))
        returning id
    ), retired as (
        delete from unresolved_references u using removed where u.source_type='simple_project_parent' and u.source_id=removed.id and u.status='pending'
    ), inserted as (
        insert into simple_project_parent_refs as current(project_id,target_type,target_id,raw_identifier,display_order)
        select $1,kind,nullif(tid,0),raw,pos from desired order by pos
        on conflict(project_id,target_type,coalesce(target_id,0),raw_identifier) do update set display_order=excluded.display_order
        where current.display_order<>excluded.display_order returning id,target_type,target_id,raw_identifier
    )
    insert into unresolved_references(source_type,source_id,field_path,reference_type,raw_identifier,normalized_identifier,metadata)
	select 'simple_project_parent',id,'parentProjects',target_type,raw_identifier,case when strpos(raw_identifier,':')>0 then raw_identifier else lower(raw_identifier) end,jsonb_build_object('projectId',$1::bigint,'source',case when strpos(raw_identifier,':')>0 then split_part(raw_identifier,':',1) else 'slug' end)
	from inserted where target_id is null
	on conflict(source_type,source_id,field_path,reference_type,normalized_identifier) do update set raw_identifier=excluded.raw_identifier,
		status='pending',resolved_type='',resolved_id=null,resolved_at=null,metadata=excluded.metadata,updated_at=now()`,
		projectID, parents.types, parents.targetIDs, parents.identifiers)
	return err
}

func writeSimpleProjectParentValidationError(w http.ResponseWriter, err error) {
	if errors.Is(err, errUnavailableSimpleProjectParent) {
		writeError(w, http.StatusBadRequest, "selected parent project is not published")
	} else {
		writeError(w, http.StatusServiceUnavailable, "parent project validation is unavailable")
	}
}

var errSimpleProjectRevisionSiteID = errors.New("project revision requires a valid site ID")

func applySimpleProjectSnapshotTx(ctx context.Context, tx pgx.Tx, projectID, revisionID, actorID int64,
	canManageAuthors, canManageTeams bool, snapshot simpleProjectSnapshot, parents simpleProjectParentBatch) error {
	if !validModSiteID(snapshot.SiteID) {
		return errSimpleProjectRevisionSiteID
	}
	if err := checkProjectRevisionModerationTx(ctx, tx, simpleProjectAggregate, projectID); err != nil {
		return err
	}
	localization := defaultSimpleProjectLocalization(snapshot)
	if _, err := tx.Exec(ctx, `update simple_projects set slug=$2,default_locale=$3,primary_name=$4,summary=$5,
		body_markdown=$6,abbreviation=$7,minecraft_versions=$8,loaders=$9,categories=$10,features=$11,resolution=$12,
		performance=$13,map_size=$14,official_status=$15,source_status=$16,license=$17,curseforge_project_id=$18,
		modrinth_project_id=$19,icon_url=$20,search_keywords=$21,submission_method=$22,review_status='approved',
		published_revision_id=$23,published_at=coalesce(published_at,now()),updated_at=now() where id=$1`, projectID,
		snapshot.SiteID, snapshot.DefaultLocale, localization.Name, localization.Summary, localization.BodyMarkdown,
		snapshot.Abbreviation, snapshot.MinecraftVersions, snapshot.Loaders, snapshot.Categories, snapshot.Features,
		snapshot.Resolution, snapshot.Performance, snapshot.MapSize, snapshot.OfficialStatus, snapshot.SourceStatus,
		snapshot.License, snapshot.CurseForgeProjectID, snapshot.ModrinthProjectID, snapshot.IconURL,
		snapshot.SearchKeywords, snapshot.SubmissionMethod, revisionID); err != nil {
		if uniqueConstraint(err, "simple_projects_project_type_slug_key") {
			return errSimpleProjectSiteIDTaken
		}
		return err
	}
	if err := replaceSimpleProjectAssociationsTx(ctx, tx, projectID, snapshot.ProjectType, revisionID, actorID,
		true, canManageAuthors, canManageTeams, snapshot, parents); err != nil {
		return err
	}
	return resolvePendingSimpleProjectReferencesTx(ctx, tx, projectID, snapshot.ProjectType)
}

func resolvePendingSimpleProjectReferencesTx(ctx context.Context, tx pgx.Tx, projectID int64, projectType string) error {
	// Unqualified references are site slugs. Qualified references preserve
	// provider case and need one published owner.
	for _, ref := range []struct{ table, owner, source string }{
		{"simple_project_parent_refs", "project_id", "simple_project_parent"},
		{"community_post_project_refs", "post_id", "community_post_project"},
	} {
		query := strings.NewReplacer("@table", ref.table, "@owner", ref.owner).Replace(`with target as (
            select * from simple_projects where id=$1 and project_type=$2 and review_status='approved'
        ), candidates as (
            select r.id,r.@owner parent,r.display_order,r.target_id from @table r join target t on t.project_type=r.target_type
            where ($3<>'simple_project_parent' or r.@owner<>$1) and (r.target_id=$1 or
             (r.target_id is null and exists(select from unresolved_references u where u.source_type=$3 and u.source_id=r.id and u.status='pending' and u.reference_type=$2)
             and (lower(r.raw_identifier)=lower(t.slug)
             or ((t.modrinth_project_id<>'' and r.raw_identifier='modrinth:'||t.modrinth_project_id or t.curseforge_project_id<>'' and r.raw_identifier='curseforge:'||t.curseforge_project_id)
             and not exists(select from simple_projects x where x.project_type=$2 and x.id<>t.id and x.review_status='approved' and
              (r.raw_identifier='modrinth:'||x.modrinth_project_id or r.raw_identifier='curseforge:'||x.curseforge_project_id))))))
            order by r.id for update of r
        ), ranked as (
            select *,row_number() over(partition by parent order by target_id nulls last,display_order,id) as rn,
            min(display_order) over(partition by parent) as first_position from candidates
        ), duplicates as (
            delete from @table r using ranked q where r.id=q.id and q.rn>1
        ), resolved as (
            update @table r set target_id=$1,raw_identifier='',display_order=q.first_position
            from ranked q where r.id=q.id and q.rn=1 and (r.target_id is null or r.display_order<>q.first_position)
        )
        update unresolved_references u set status='resolved',resolved_type=$2,resolved_id=$1,resolved_at=now(),updated_at=now()
        from ranked q where u.source_type=$3 and u.source_id=q.id and u.reference_type=$2 and u.status='pending'`)
		if _, err := tx.Exec(ctx, query, projectID, projectType, ref.source); err != nil {
			return fmt.Errorf("resolve %s: %w", ref.source, err)
		}
	}
	return nil
}

func projectReferenceIdentity(value string) (string, bool) {
	if value == "" || len(value) > 256 || strings.ContainsAny(value, ",\r\n\t") {
		return "", false
	}
	if source, id, ok := strings.Cut(value, ":"); ok {
		return value, (source == "modrinth" || source == "curseforge") && id != "" && !strings.ContainsAny(id, " :")
	}
	return strings.ToLower(value), true
}

func validateSimpleVersions(w http.ResponseWriter, r *http.Request, tx pgx.Tx, values []string, status int) bool {
	err := validatePublicationVersions(r.Context(), tx, values, 500)
	if err == nil {
		return true
	}
	if errors.Is(err, errUnknownMinecraftVersionCodes) || errors.Is(err, errInvalidMinecraftVersionCodes) {
		writeError(w, status, err.Error())
	} else {
		reviewReadError(w, err, "version catalog")
	}
	return false
}

func replaceSimpleProjectAssociationsTx(ctx context.Context, tx pgx.Tx, projectID int64, projectType string,
	revisionID, actorID int64, projectApproved, canManageAuthors, canManageTeams bool, snapshot simpleProjectSnapshot, parents simpleProjectParentBatch) error {
	if _, err := tx.Exec(ctx, `with desired as materialized (
        select v->>'locale' locale,v->>'name' name,v->>'summary' summary,v->>'bodyMarkdown' body from jsonb_array_elements(coalesce(nullif($2::jsonb,'null'),'[]')) v
    ), removed as (delete from simple_project_localizations l where project_id=$1 and not exists(select from desired where locale=l.locale))
    insert into simple_project_localizations as l(project_id,locale,name,summary,body_markdown)
    select $1,locale,name,summary,body from desired
    on conflict(project_id,locale) do update set name=excluded.name,summary=excluded.summary,body_markdown=excluded.body_markdown
    where (l.name,l.summary,l.body_markdown) is distinct from (excluded.name,excluded.summary,excluded.body_markdown)`, projectID, snapshot.Localizations); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `with desired as materialized (
        select v->>'type' kind,v->>'url' url,coalesce(v->>'note','') note,ord-1 pos from jsonb_array_elements(coalesce(nullif($2::jsonb,'null'),'[]')) with ordinality a(v,ord)
    ), removed as (delete from simple_project_links l where project_id=$1 and not exists(select from desired d where d.kind=l.link_type and d.url=l.url))
    insert into simple_project_links as l(project_id,link_type,url,note,display_order)
    select $1,kind,url,note,pos from desired on conflict(project_id,link_type,url) do update set note=excluded.note,display_order=excluded.display_order
    where (l.note,l.display_order) is distinct from (excluded.note,excluded.display_order)`, projectID, snapshot.Links); err != nil {
		return err
	}
	if err := syncProjectCreatorBindingsTx(ctx, tx, projectType, projectID, snapshot.Authors, actorID,
		projectApproved, canManageAuthors, canManageTeams, nil); err != nil {
		return err
	}
	if err := parents.insertTx(ctx, tx, projectID); err != nil {
		return err
	}
	return replaceSimpleProjectGalleryTx(ctx, tx, projectID, revisionID, actorID, snapshot.GalleryImages)
}

func scanSimpleProject(row scanner) (simpleProjectResponse, error) {
	var item simpleProjectResponse
	err := row.Scan(&item.ID, &item.PublicID, &item.ProjectType, &item.SiteID, &item.DefaultLocale, &item.Abbreviation,
		&item.MinecraftVersions, &item.Loaders, &item.Categories, &item.Features, &item.Resolution, &item.Performance,
		&item.MapSize, &item.OfficialStatus, &item.SourceStatus, &item.License, &item.CurseForgeProjectID,
		&item.ModrinthProjectID, &item.IconURL, &item.SearchKeywords, &item.SubmissionMethod, &item.ReviewStatus,
		&item.SubmittedByInternal, &item.SubmittedBy, &item.PublishedRevisionID, &item.CreatedAt, &item.UpdatedAt, &item.PublishedAt)
	item.Localizations = []simpleProjectLocalization{}
	item.Authors = []modAuthorPayload{}
	item.Links = []modLinkPayload{}
	item.GalleryImages = []modGalleryImagePayload{}
	item.ParentProjects = []simpleProjectParent{}
	return item, err
}

func scanSimpleProjectCatalogCard(row scanner, count *int) (simpleProjectCatalogCard, error) {
	var item simpleProjectCatalogCard
	err := row.Scan(&item.ID, &item.PublicID, &item.ProjectType, &item.SiteID, &item.DefaultLocale, &item.Abbreviation,
		&item.MinecraftVersions, &item.Loaders, &item.Categories, &item.Features, &item.Resolution, &item.Performance,
		&item.MapSize, &item.OfficialStatus, &item.SourceStatus, &item.License, &item.IconURL, &item.ReviewStatus,
		&item.CreatedAt, &item.UpdatedAt, &item.PublishedAt, nil, count)
	item.Localizations = []simpleProjectCatalogLocalization{}
	item.Authors = []catalogCardAuthorPayload{}
	item.ParentProjects = []simpleProjectCatalogParent{}
	return item, err
}

func simpleProjectCatalogLocale(r *http.Request) (string, bool) {
	raw := strings.TrimSpace(r.URL.Query().Get("locale"))
	if raw != "" && !validContentLocaleTag(raw) {
		return "", false
	}
	locale := normalizeContentLocale(raw)
	if locale == "" {
		locale = firstAcceptedContentLocale(r.Header.Get("Accept-Language"))
		if locale != "" && !validContentLocaleTag(locale) {
			locale = ""
		}
	}
	if locale == "" {
		locale = "zh-CN"
	}
	return locale, true
}

func (s *Server) loadSimpleProjectCatalogAssociations(ctx context.Context, items []simpleProjectCatalogCard, requestedLocale string) error {
	if len(items) == 0 {
		return nil
	}
	byID := make(map[int64]*simpleProjectCatalogCard, len(items))
	ids := make([]int64, 0, len(items))
	for index := range items {
		byID[items[index].ID] = &items[index]
		ids = append(ids, items[index].ID)
	}
	rows, err := s.db.Query(ctx, simpleProjectCatalogLocalizationsSQL, ids, requestedLocale)
	if err != nil {
		return err
	}
	for rows.Next() {
		var id int64
		var value simpleProjectCatalogLocalization
		if err = rows.Scan(&id, &value.Locale, &value.Name, &value.Summary); err != nil {
			rows.Close()
			return err
		}
		byID[id].Localizations = append(byID[id].Localizations, value)
	}
	if err = finishRows(rows); err != nil {
		return err
	}
	rows, err = s.db.Query(ctx, `select subject_id,name,role from (
		select binding.subject_id,creator.name,coalesce(role.name,binding.role_snapshot) role,row_number() over(
			partition by binding.subject_id order by binding.display_order,binding.id) position
		from content_creator_bindings binding join creators creator on creator.id=binding.creator_id and creator.review_status='approved'
		left join creator_role_definitions role on role.id=binding.role_id
		join simple_projects project on project.id=binding.subject_id and project.project_type=binding.subject_type
		where project.id=any($1) and binding.status='approved'
	) ranked where position<=8 order by subject_id,position`, ids)
	if err != nil {
		return err
	}
	for rows.Next() {
		var id int64
		var value catalogCardAuthorPayload
		if err = rows.Scan(&id, &value.Name, &value.Role); err != nil {
			rows.Close()
			return err
		}
		byID[id].Authors = append(byID[id].Authors, value)
	}
	if err = finishRows(rows); err != nil {
		return err
	}
	rows, err = s.db.Query(ctx, `select project_id,public_id,target_type,raw_identifier,site_id,name,target_id is null from (
		select ref.project_id,coalesce(route.public_id,'') public_id,ref.target_type,ref.raw_identifier,
			coalesce(mod.slug,modpack.slug,target.slug,'') site_id,
			coalesce(mod.primary_name,modpack.primary_name,target.primary_name,ref.raw_identifier) name,ref.target_id,
			row_number() over(partition by ref.project_id order by ref.display_order,ref.id) position
		from simple_project_parent_refs ref
		left join public_routes route on route.entity_type=ref.target_type and route.internal_id=ref.target_id
		left join mods mod on ref.target_type='mod' and mod.id=ref.target_id and mod.review_status='approved'
		left join modpacks modpack on ref.target_type='modpack' and modpack.id=ref.target_id and modpack.review_status='approved'
		left join simple_projects target on target.project_type=ref.target_type and target.id=ref.target_id and target.review_status='approved'
		where ref.project_id=any($1) and (ref.target_id is null or coalesce(mod.id,modpack.id,target.id) is not null)
	) ranked where position<=3 order by project_id,position`, ids)
	if err != nil {
		return err
	}
	for rows.Next() {
		var id int64
		var value simpleProjectCatalogParent
		if err = rows.Scan(&id, &value.PublicID, &value.Type, &value.Identifier, &value.SiteID, &value.Name, &value.Unresolved); err != nil {
			rows.Close()
			return err
		}
		byID[id].ParentProjects = append(byID[id].ParentProjects, value)
	}
	return finishRows(rows)
}

func simpleProjectBySiteID(ctx context.Context, reader projectDetailReader, projectType, siteID string, viewerID int64, editor bool) (simpleProjectResponse, error) {
	if pool, ok := reader.(interface {
		BeginTx(context.Context, pgx.TxOptions) (pgx.Tx, error)
	}); ok {
		tx, err := pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly, IsoLevel: pgx.RepeatableRead})
		if err != nil {
			return simpleProjectResponse{}, err
		}
		defer tx.Rollback(ctx)
		item, err := simpleProjectBySiteID(ctx, tx, projectType, siteID, viewerID, editor)
		if err != nil {
			return item, err
		}
		return item, tx.Commit(ctx)
	}
	row := reader.QueryRow(ctx, `select project.id,project.public_id,project.project_type,project.slug,project.default_locale,
		project.abbreviation,project.minecraft_versions,project.loaders,project.categories,project.features,project.resolution,
		project.performance,project.map_size,project.official_status,project.source_status,project.license,
		project.curseforge_project_id,project.modrinth_project_id,project.icon_url,project.search_keywords,
		project.submission_method,project.review_status,project.submitted_by,coalesce(account.public_id,''),revision.public_id,
		project.created_at,project.updated_at,project.published_at from simple_projects project
		left join users account on account.id=project.submitted_by left join content_revisions revision on revision.id=project.published_revision_id
		where project.project_type=$1 and project.slug=$2 and ($3 or project.review_status='approved' or project.submitted_by=$4)`, projectType, siteID, editor, viewerID)
	item, err := scanSimpleProject(row)
	if err != nil {
		return item, err
	}
	values := []simpleProjectResponse{item}
	if err = loadSimpleProjectAssociations(ctx, reader, values); err != nil {
		return item, err
	}
	return values[0], nil
}

func loadSimpleProjectAssociations(ctx context.Context, reader projectDetailReader, items []simpleProjectResponse) error {
	if len(items) == 0 {
		return nil
	}
	byID := make(map[int64]*simpleProjectResponse, len(items))
	ids := make([]int64, 0, len(items))
	for index := range items {
		byID[items[index].ID] = &items[index]
		ids = append(ids, items[index].ID)
	}
	rows, err := reader.Query(ctx, `select project_id,locale,name,summary,body_markdown from simple_project_localizations where project_id=any($1) order by project_id,locale`, ids)
	if err != nil {
		return err
	}
	for rows.Next() {
		var id int64
		var value simpleProjectLocalization
		if err = rows.Scan(&id, &value.Locale, &value.Name, &value.Summary, &value.BodyMarkdown); err != nil {
			rows.Close()
			return err
		}
		byID[id].Localizations = append(byID[id].Localizations, value)
	}
	if err = finishRows(rows); err != nil {
		return err
	}
	rows, err = reader.Query(ctx, `select project_id,link_type,url,note from simple_project_links where project_id=any($1) order by project_id,display_order,id`, ids)
	if err != nil {
		return err
	}
	for rows.Next() {
		var id int64
		var value modLinkPayload
		if err = rows.Scan(&id, &value.Type, &value.URL, &value.Note); err != nil {
			rows.Close()
			return err
		}
		byID[id].Links = append(byID[id].Links, value)
	}
	if err = finishRows(rows); err != nil {
		return err
	}
	if err = publishedProjectAuthors(ctx, reader, ids, simpleProjectTypeValues(), func(id int64, v modAuthorPayload) { byID[id].Authors = append(byID[id].Authors, v) }); err != nil {
		return err
	}
	rows, err = reader.Query(ctx, `select gallery.project_id,gallery.public_id,file.public_id,file.original_name,file.content_type,file.size_bytes
		from simple_project_gallery_images gallery join oss_files file on file.id=gallery.oss_file_id and `+trustedRasterFileSQL+`
		where gallery.project_id=any($1) order by gallery.project_id,gallery.display_order,gallery.id`, ids)
	if err != nil {
		return err
	}
	for rows.Next() {
		var id int64
		var value modGalleryImagePayload
		if err = rows.Scan(&id, &value.PublicID, &value.FileID, &value.Name, &value.ContentType, &value.SizeBytes); err != nil {
			rows.Close()
			return err
		}
		value.URL = "/api/v1/content-projects/" + url.PathEscape(byID[id].ProjectType) + "/" + url.PathEscape(byID[id].SiteID) + "/gallery/" + value.PublicID
		byID[id].GalleryImages = append(byID[id].GalleryImages, value)
	}
	if err = finishRows(rows); err != nil {
		return err
	}
	rows, err = reader.Query(ctx, `select ref.project_id,coalesce(route.public_id,''),ref.target_type,ref.raw_identifier,
		coalesce(mod.slug,modpack.slug,target.slug,''),coalesce(mod.primary_name,modpack.primary_name,target.primary_name,ref.raw_identifier),
		coalesce(mod.icon_url,modpack.icon_url,target.icon_url,''),ref.target_id is null
		from simple_project_parent_refs ref left join public_routes route on route.entity_type=ref.target_type and route.internal_id=ref.target_id
		left join mods mod on ref.target_type='mod' and mod.id=ref.target_id and mod.review_status='approved'
		left join modpacks modpack on ref.target_type='modpack' and modpack.id=ref.target_id and modpack.review_status='approved'
		left join simple_projects target on target.project_type=ref.target_type and target.id=ref.target_id and target.review_status='approved'
		where ref.project_id=any($1) and (ref.target_id is null or coalesce(mod.id,modpack.id,target.id) is not null) order by ref.project_id,ref.display_order,ref.id`, ids)
	if err != nil {
		return err
	}
	for rows.Next() {
		var id int64
		var value simpleProjectParent
		if err = rows.Scan(&id, &value.PublicID, &value.Type, &value.Identifier, &value.SiteID, &value.Name, &value.IconURL, &value.Unresolved); err != nil {
			rows.Close()
			return err
		}
		byID[id].ParentProjects = append(byID[id].ParentProjects, value)
	}
	return finishRows(rows)
}

func simpleProjectTypeValues() []string {
	return simpleProjectTypeRegistry
}

func canEditSimpleProject(claims security.Claims, item simpleProjectResponse) bool {
	return canEditProjectRevision(claims, item.ProjectType, item.PublicID)
}

func normalizeSimpleProjectType(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	value = strings.ReplaceAll(value, "-", "_")
	if value == "resourcepack" || value == "texture_pack" || value == "texturepack" {
		value = "resource_pack"
	}
	if value == "shader" || value == "shaderpack" {
		value = "shader_pack"
	}
	if simpleProjectTypes[value] {
		return value
	}
	return ""
}

func simpleProjectWebPath(projectType, siteID string) string {
	prefixes := map[string]string{
		"plugin":        "/plugins/",
		"map":           "/maps/",
		"resource_pack": "/resource-packs/",
		"shader_pack":   "/shaders/",
		"datapack":      "/datapacks/",
		"addon":         "/addons/",
	}
	return prefixes[projectType] + siteID
}

var errSimpleProjectSiteIDTaken = errors.New("project site ID exists")

func availableSimpleProjectSiteID(ctx context.Context, tx pgx.Tx, projectType, name string) (string, error) {
	base := modSiteIDBase(name)
	// Keep allocation serialized until its insert commits, across server instances.
	// A process-local lock or a read before taking this lock cannot reserve a slug.
	if _, err := tx.Exec(ctx, `select pg_advisory_xact_lock(hashtextextended($1,0))`, "simple-project-slug:"+projectType+":"+base); err != nil {
		return "", err
	}
	return availableProjectSiteID(base, errSimpleProjectSiteIDTaken, func(candidate string) error {
		return ensureSimpleProjectSiteIDAvailable(ctx, tx, projectType, candidate, 0)
	})
}

func ensureSimpleProjectSiteIDAvailable(ctx context.Context, query databaseQuery, projectType, siteID string, excludeID int64) error {
	var exists bool
	if err := query.QueryRow(ctx, `select exists(select 1 from simple_projects where project_type=$1 and slug=$2 and id<>$3)`, projectType, siteID, excludeID).Scan(&exists); err != nil {
		return err
	}
	if exists {
		return errSimpleProjectSiteIDTaken
	}
	return nil
}

func validateSimpleProjectGalleryTx(ctx context.Context, tx pgx.Tx, projectID, actorID int64, images []modGalleryImagePayload) error {
	return validateProjectGalleryTx(ctx, tx, "simple", projectID, actorID, images)
}

func replaceSimpleProjectGalleryTx(ctx context.Context, tx pgx.Tx, projectID, revisionID, actorID int64, images []modGalleryImagePayload) error {
	return syncProjectGalleryTx(ctx, tx, "simple", projectID, revisionID, actorID, images)
}

func (s *Server) simpleProjectGalleryImage(w http.ResponseWriter, r *http.Request) {
	projectType := normalizeSimpleProjectType(r.PathValue("projectType"))
	var objectKey, contentType string
	var anonymousAllowed bool
	lookup := func(q ossConfigQueryRower) error {
		return q.QueryRow(r.Context(), `select file.object_key,file.content_type,
		coalesce(project.review_status='approved' or project.submitted_by=0,false)
		from simple_project_gallery_images gallery
		join simple_projects project on project.id=gallery.project_id and project.project_type=$1 and project.slug=$2
		join oss_files file on file.id=gallery.oss_file_id and `+trustedRasterFileSQL+`
		where gallery.public_id=$3 and (project.review_status='approved' or project.submitted_by=$4)`, projectType,
			normalizeModSiteID(r.PathValue("siteId")), strings.ToLower(r.PathValue("publicId")), currentClaims(r).Subject).Scan(&objectKey, &contentType, &anonymousAllowed)
	}
	err := lookup(s.db)
	if err != nil {
		writeProjectReadError(w, err, "project gallery image")
		return
	}
	s.redirectCatalogOSSAsset(anonymousPublicRasterRedirect(w, anonymousAllowed), r, objectKey, contentType, func(tx pgx.Tx) error {
		previous := objectKey
		if e := lookup(tx); e != nil {
			return e
		}
		if previous != objectKey {
			return errOSSCompletedIdentityConflict
		}
		return nil
	})
}

func (s *Server) simpleProjectHistory(w http.ResponseWriter, r *http.Request) {
	setPrivateProjectHeaders(w)
	projectType := normalizeSimpleProjectType(r.PathValue("projectType"))
	siteID := normalizeModSiteID(r.PathValue("siteId"))
	page, err := parseContentHistoryPageRequest(r.URL.Query(), contentHistoryScope("simple-project", projectType, siteID))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	parent := s.db.QueryRow(r.Context(), `select public_id,review_status,coalesce(submitted_by,0),published_revision_id from simple_projects where project_type=$1 and slug=$2`, projectType, siteID)
	s.writeProjectHistory(w, r, parent, "project", projectType, simpleProjectAggregate, page)
}
