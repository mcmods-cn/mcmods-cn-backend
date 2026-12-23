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
	"mcmods-cn-backend/internal/catalogpolicy"
	"mcmods-cn-backend/internal/security"
)

const modpackAggregate = "modpack"

const modpackCatalogCompatibilitiesSQL = `select modpack_id,loader,array_agg(minecraft_version order by minecraft_version desc) from (
	select modpack_id,loader,minecraft_version,
		dense_rank() over(partition by modpack_id order by loader) loader_position,
		row_number() over(partition by modpack_id,loader order by minecraft_version desc) version_position
	from modpack_loader_compatibilities where modpack_id=any($1)
) ranked where loader_position<=16 and version_position<=32 group by modpack_id,loader order by modpack_id,loader`

type modpackModPayload struct {
	ModPublicID       string `json:"modPublicId,omitempty"`
	ModSiteID         string `json:"modSiteId,omitempty"`
	ModName           string `json:"modName"`
	IconURL           string `json:"iconUrl,omitempty"`
	Provider          string `json:"provider"`
	ProviderProjectID string `json:"providerProjectId,omitempty"`
	ProviderVersionID string `json:"providerVersionId,omitempty"`
	Identifier        string `json:"identifier,omitempty"`
	FileName          string `json:"fileName,omitempty"`
	ClientRequired    bool   `json:"clientRequired"`
	ServerRequired    bool   `json:"serverRequired"`
	Resolved          bool   `json:"resolved"`
}

type modpackImportSelection struct {
	SuggestedLoaders []string `json:"suggestedLoaders,omitempty"`
	Provider         string   `json:"provider"`
	ProjectID        string   `json:"projectId"`
	VersionID        string   `json:"versionId"`
	VersionName      string   `json:"versionName"`
	FileID           string   `json:"fileId"`
	FileName         string   `json:"fileName"`
	ReleaseType      string   `json:"releaseType"`
	PublishedAt      string   `json:"publishedAt"`
}

type createModpackRequest struct {
	SiteID              string                          `json:"siteId"`
	PrimaryName         string                          `json:"primaryName"`
	SecondaryName       string                          `json:"secondaryName"`
	Abbreviation        string                          `json:"abbreviation"`
	Summary             string                          `json:"summary"`
	DefaultLocale       string                          `json:"defaultLocale"`
	Environment         string                          `json:"environment"`
	PrimaryCategory     string                          `json:"primaryCategory"`
	PackType            string                          `json:"packType"`
	PackagingMethod     string                          `json:"packagingMethod"`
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
	IconURL             string                          `json:"iconUrl"`
	BodyMarkdown        string                          `json:"bodyMarkdown"`
	SubmissionMethod    string                          `json:"submissionMethod"`
	Links               []modLinkPayload                `json:"links"`
	GalleryImages       []modGalleryImagePayload        `json:"galleryImages"`
	Mods                []modpackModPayload             `json:"mods"`
	ImportSelection     *modpackImportSelection         `json:"importSelection,omitempty"`
}

type modpackResponse struct {
	ID                   int64                           `json:"-"`
	PublicID             string                          `json:"id"`
	SiteID               string                          `json:"siteId"`
	PrimaryName          string                          `json:"primaryName"`
	SecondaryName        string                          `json:"secondaryName"`
	Abbreviation         string                          `json:"abbreviation"`
	Summary              string                          `json:"summary"`
	DefaultLocale        string                          `json:"defaultLocale"`
	Environment          string                          `json:"environment"`
	PrimaryCategory      string                          `json:"primaryCategory"`
	PackType             string                          `json:"packType"`
	PackagingMethod      string                          `json:"packagingMethod"`
	OfficialStatus       string                          `json:"officialStatus"`
	SourceStatus         string                          `json:"sourceStatus"`
	License              string                          `json:"license"`
	CurseForgeProjectID  string                          `json:"curseforgeProjectId"`
	ModrinthProjectID    string                          `json:"modrinthProjectId"`
	IconURL              string                          `json:"iconUrl"`
	BodyMarkdown         string                          `json:"bodyMarkdown"`
	SearchKeywords       []string                        `json:"searchKeywords"`
	SubmissionMethod     string                          `json:"submissionMethod"`
	ReviewStatus         string                          `json:"reviewStatus"`
	SubmittedByInternal  *int64                          `json:"-"`
	SubmittedBy          string                          `json:"submittedBy,omitempty"`
	PublishedRevisionID  *string                         `json:"publishedRevisionId,omitempty"`
	SubmissionRevisionID string                          `json:"submissionRevisionId,omitempty"`
	ChangeRequestID      string                          `json:"changeRequestId,omitempty"`
	CreatedAt            time.Time                       `json:"createdAt"`
	UpdatedAt            time.Time                       `json:"updatedAt"`
	PublishedAt          *time.Time                      `json:"publishedAt,omitempty"`
	Compatibilities      []modLoaderCompatibilityPayload `json:"compatibilities"`
	Tags                 []string                        `json:"tags"`
	Authors              []modAuthorPayload              `json:"authors"`
	Links                []modLinkPayload                `json:"links"`
	GalleryImages        []modGalleryImagePayload        `json:"galleryImages"`
	Mods                 []modpackModPayload             `json:"mods"`
	CanEdit              bool                            `json:"canEdit"`
}

type modpackCatalogCard struct {
	Stats               *projectCatalogStats            `json:"stats,omitempty"`
	ID                  int64                           `json:"-"`
	PublicID            string                          `json:"id"`
	SiteID              string                          `json:"siteId"`
	PrimaryName         string                          `json:"primaryName"`
	SecondaryName       string                          `json:"secondaryName"`
	Abbreviation        string                          `json:"abbreviation"`
	Summary             string                          `json:"summary"`
	DefaultLocale       string                          `json:"defaultLocale"`
	Environment         string                          `json:"environment"`
	PrimaryCategory     string                          `json:"primaryCategory"`
	OfficialStatus      string                          `json:"officialStatus"`
	SourceStatus        string                          `json:"sourceStatus"`
	License             string                          `json:"license"`
	CurseForgeProjectID string                          `json:"curseforgeProjectId"`
	ModrinthProjectID   string                          `json:"modrinthProjectId"`
	IconURL             string                          `json:"iconUrl"`
	SearchKeywords      []string                        `json:"searchKeywords"`
	ReviewStatus        string                          `json:"reviewStatus"`
	CreatedAt           time.Time                       `json:"createdAt"`
	UpdatedAt           time.Time                       `json:"updatedAt"`
	PublishedAt         *time.Time                      `json:"publishedAt,omitempty"`
	Compatibilities     []modLoaderCompatibilityPayload `json:"compatibilities"`
	Tags                []string                        `json:"tags"`
	Authors             []catalogCardAuthorPayload      `json:"authors"`
	HasGallery          bool                            `json:"hasGallery"`
}

type modpackListResponse struct {
	Items []modpackCatalogCard `json:"items"`
	Total int                  `json:"total"`
}

var allowedModpackCategories = stringSet(catalogpolicy.ModpackCategories()...)

var publicModpackCatalogFilter = `where (pack.review_status='approved' or pack.submitted_by=$1)
	` + projectTextPredicate("modpack", "pack", "public_id") + projectCompatibilityPredicate("modpack", "pack") + `
	and (cardinality($7::text[])=0 or pack.primary_category=any($7::text[]))
	and (cardinality($8::text[])=0 or not exists(select 1 from unnest($8::text[]) requested(value) where not exists(
		select 1 from modpack_tags tag where tag.modpack_id=pack.id and tag.tag=requested.value)))
	and (cardinality($10::text[])=0 or pack.environment=any($10::text[]))
	and (cardinality($11::text[])=0 or pack.official_status=any($11::text[]))
	and (cardinality($12::text[])=0 or pack.source_status=any($12::text[]))
	and (cardinality($13::text[])=0 or pack.license=any($13::text[]))
	and (cardinality($14::text[])=0 or not exists(select 1 from unnest($14::text[]) requested(value) where not case requested.value
		when 'gallery' then exists(select 1 from modpack_gallery_images gallery where gallery.modpack_id=pack.id)
		when 'downloads' then ` + catalogDownloadSourceSQL("modpack", "pack") + `
		when 'reviewed' then pack.review_status='approved'
		else false end))
	and ($15::integer=0 or $15>0 and pack.updated_at>=now()-make_interval(days=>$15)
		or $15<0 and pack.updated_at<now()-make_interval(days=>abs($15)))
	and (cardinality($16::text[])=0 or not exists(
 with refs as materialized (` + storedMemberRefs + `and e.modpack_id=pack.id)` + memberResolution + `
 select from unnest($16::text[]) requested(value) where not exists(
  select from modpack_mods entry left join resolved_members pending on pending.pos=entry.id
  left join mods candidate on candidate.id=coalesce(entry.mod_id,pending.target) and candidate.review_status='approved'
  where entry.modpack_id=pack.id and (lower(entry.identifier)=requested.value or lower(entry.provider_project_id)=requested.value
   or lower(candidate.project_code)=requested.value or lower(candidate.slug)=requested.value
   or exists(select from mod_identifiers i where i.mod_id=candidate.id and lower(i.identifier)=requested.value)))))`

func (s *Server) modpacks(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost {
		s.createModpack(w, r)
		return
	}
	page := parseProjectCatalogPage(w, r, "modpack")
	if page == nil {
		return
	}
	claims, query, excludeSiteID := currentClaims(r), page.query, page.excludeSiteID
	args := append([]any{claims.Subject, query, false, []int64{}}, page.filters...)
	modFilters := page.modFilters
	args = append(args, modFilters, excludeSiteID)
	rows, total, release := s.catalogRows(w, r, page, "modpack", "pack", `pack.id,pack.public_id,pack.slug,pack.primary_name,pack.secondary_name,
		pack.abbreviation,pack.summary,pack.default_locale,pack.environment,pack.primary_category,pack.official_status,
		pack.source_status,pack.license,pack.curseforge_project_id,pack.modrinth_project_id,pack.icon_url,
		pack.search_keywords,pack.review_status,pack.created_at,pack.updated_at,pack.published_at,
		exists(select 1 from modpack_gallery_images gallery where gallery.modpack_id=pack.id),`+projectCatalogStatsSQL+``,
		publicModpackCatalogFilter+` and ($17='' or pack.slug<>$17)`, excludeSiteID == "", args)
	if rows == nil {
		return
	}
	defer release()
	defer rows.Close()
	items := make([]modpackCatalogCard, 0)
	for rows.Next() {
		item, scanErr := scanModpackCatalogCard(rows)
		if scanErr != nil {
			writeSearchError(w, r, "failed to decode modpack")
			return
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		writeSearchError(w, r, "failed to load modpacks")
		return
	}
	rows.Close()
	if err := s.loadModpackCatalogAssociations(r.Context(), items); err != nil {
		writeSearchError(w, r, "failed to load modpack relations")
		return
	}
	ossCfg := s.ossConfigFromSettings(r.Context())
	iconURLs := make([]string, len(items))
	for index := range items {
		iconURLs[index] = items[index].IconURL
	}
	iconURLs, err := s.resolveStoredOSSImageURLsWithConfig(r.Context(), ossCfg, iconURLs)
	if err != nil {
		writeError(w, http.StatusBadGateway, "failed to generate modpack icon URL")
		return
	}
	for index := range items {
		items[index].IconURL = iconURLs[index]
	}
	writeBoundedCatalogJSON(w, modpackListResponse{Items: items, Total: total})
}

func (s *Server) modpackItem(w http.ResponseWriter, r *http.Request) {
	siteID := normalizeModSiteID(r.PathValue("siteId"))
	claims := currentClaims(r)
	if r.Method == http.MethodPut {
		s.createModpackRevision(w, r, siteID)
		return
	}
	item, err := modpackBySiteID(r.Context(), s.db, siteID, claims.Subject, false)
	if err != nil {
		writeProjectReadError(w, err, "modpack")
		return
	}
	item.CanEdit = canEditModpack(claims, item)
	ossCfg := s.ossConfigFromSettings(r.Context())
	imageFields := appendProjectAuthorImages([]*string{&item.IconURL}, item.Authors)
	for i := range item.Mods {
		imageFields = append(imageFields, &item.Mods[i].IconURL)
	}
	if err = s.resolveProjectImageFields(r.Context(), ossCfg, imageFields); err != nil {
		writeError(w, http.StatusBadGateway, "failed to generate project image URLs")
		return
	}
	writeJSON(w, http.StatusOK, item)
}

func (s *Server) modpackIcon(w http.ResponseWriter, r *http.Request) {
	s.publicProjectIcon(w, r, "modpack")
}

func (s *Server) modpackEditor(w http.ResponseWriter, r *http.Request) {
	item, err := modpackBySiteID(r.Context(), s.db, normalizeModSiteID(r.PathValue("siteId")), currentClaims(r).Subject, true)
	if err != nil {
		writeProjectReadError(w, err, "modpack")
		return
	}
	if !canEditModpack(currentClaims(r), item) {
		writeError(w, http.StatusForbidden, "permission denied")
		return
	}
	item.CanEdit = true
	writeJSON(w, http.StatusOK, item)
}

func (s *Server) createModpack(w http.ResponseWriter, r *http.Request) {
	claims := currentClaims(r)
	if !claimsAllow(claims, "modpack.create") && !claimsAllow(claims, "admin.*") {
		writeError(w, http.StatusForbidden, "modpack creation permission is required")
		return
	}
	var snapshot createModpackRequest
	if decodeJSON(r, &snapshot) != nil {
		writeAPIError(w, 400, "INVALID_JSON", "invalid modpack JSON", 0, nil)
		return
	}
	if err := normalizeAndValidateModpackRequest(&snapshot); err != nil {
		writeModpackValidation(w, err)
		return
	}
	ossCfg := s.ossConfigFromSettings(r.Context())
	publicID, err := availableModUniqueID(r.Context(), s.db)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to allocate modpack ID")
		return
	}
	if err = s.prepareImportedModpackAssets(r.Context(), &snapshot, publicID, claims.Subject); err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	// External mirroring reads settings and registers files through the pool.
	// Keep slug allocation, parent checks and final live-file locks in the Tx.
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to start modpack creation")
		return
	}
	defer tx.Rollback(r.Context())
	if snapshot.SiteID == "" {
		snapshot.SiteID, err = availableModpackSiteID(r.Context(), tx, snapshot.PrimaryName)
	} else {
		err = ensureModpackSiteIDAvailable(r.Context(), tx, snapshot.SiteID, 0)
	}
	if err != nil {
		writeModpackSiteIDError(w, err)
		return
	}
	snapshot.IconURL, err = validateStoredProjectIconURL(r.Context(), tx, ossCfg, snapshot.IconURL, "", claims.Subject)
	if err != nil {
		if errors.Is(err, errInvalidStoredProjectIcon) {
			writeError(w, http.StatusBadRequest, "project icon must be an accessible, scanned raster image")
		} else {
			writeError(w, http.StatusServiceUnavailable, "project icon validation is unavailable")
		}
		return
	}
	claims, reviewStatus, allowed := currentProjectCreation(w, r, tx, "modpack")
	if !allowed {
		return
	}
	var modpackID int64
	err = tx.QueryRow(r.Context(), `insert into modpacks(public_id,slug,primary_name,secondary_name,abbreviation,summary,
		default_locale,environment,primary_category,pack_type,packaging_method,official_status,source_status,license,curseforge_project_id,
		modrinth_project_id,icon_url,body_markdown,search_keywords,submission_method,review_status,submitted_by,published_at)
		values($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,
		case when $21='approved' then now() else null end) returning id`, publicID, snapshot.SiteID, snapshot.PrimaryName,
		snapshot.SecondaryName, snapshot.Abbreviation, snapshot.Summary, snapshot.DefaultLocale, snapshot.Environment,
		snapshot.PrimaryCategory, snapshot.PackType, snapshot.PackagingMethod, snapshot.OfficialStatus, snapshot.SourceStatus, snapshot.License,
		snapshot.CurseForgeProjectID, snapshot.ModrinthProjectID, snapshot.IconURL, snapshot.BodyMarkdown,
		snapshot.SearchKeywords, snapshot.SubmissionMethod, reviewStatus, claims.Subject).Scan(&modpackID)
	if err != nil {
		writeError(w, http.StatusConflict, "failed to save modpack")
		return
	}
	if err = validateModpackGalleryFilesTx(r.Context(), tx, 0, claims.Subject, snapshot.GalleryImages); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	canManageAuthors, canManageTeams := projectRelationshipPermissionsForClaims(claims)
	if modpackCreationNeedsPreviewAssociations(reviewStatus) {
		if err = replaceModpackAssociationsTx(r.Context(), tx, modpackID, 0, claims.Subject,
			false, canManageAuthors, canManageTeams, snapshot); err != nil {
			if writeProjectBindingConflict(w, err) {
				return
			}
			writeError(w, http.StatusInternalServerError, "failed to save modpack relations")
			return
		}
	}
	raw, _ := json.Marshal(snapshot)
	created, err := createContentRevisionTx(r.Context(), tx, createContentRevisionParams{
		EntityType: "modpack", EntityID: modpackID, AggregateType: modpackAggregate, AggregateKey: publicID,
		Snapshot: raw, ActorID: claims.Subject, Source: snapshot.SubmissionMethod, Status: reviewStatus,
		Metadata: map[string]any{"siteId": snapshot.SiteID, "initial": true}, Request: r,
	})
	if err != nil {
		if errors.Is(err, errReviewInProgress) {
			writeError(w, http.StatusConflict, errReviewInProgress.Error())
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to create modpack revision")
		return
	}
	if reviewStatus == "approved" {
		if err = applyModpackSnapshotTx(r.Context(), tx, modpackID, created.RevisionID, claims.Subject,
			canManageAuthors, canManageTeams, snapshot); err == nil {
			err = appendReviewResolutionTx(r.Context(), tx, created.ChangeRequestID, "approved", claims.Subject, "automatic approval", r)
		}
		if err != nil {
			if writeProjectBindingConflict(w, err) {
				return
			}
			writeError(w, http.StatusInternalServerError, "failed to publish modpack")
			return
		}
	}
	if err = adoptExternalImages(r.Context(), tx, ossCfg, snapshot.IconURL, snapshot.Authors, claims.Subject); err != nil {
		writeError(w, 500, "failed to adopt imported images")
		return
	}
	if err = enqueueRequestActivityTx(r, tx); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to persist project activity")
		return
	}
	item, err := modpackBySiteID(r.Context(), tx, snapshot.SiteID, claims.Subject, true)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to read created modpack")
		return
	}
	item.CanEdit = canEditModpack(claims, item)
	item.SubmissionRevisionID = created.RevisionPublicID
	item.ChangeRequestID = created.ChangeRequestPublicID
	if err = tx.Commit(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to commit modpack")
		return
	}
	if !s.requireSecurityVersionRefresh(w, r, "create_modpack", 0, s.refreshProjectACLVersion(r.Context())) {
		return
	}
	writeJSON(w, http.StatusCreated, item)
}

func modpackCreationNeedsPreviewAssociations(reviewStatus string) bool {
	return reviewStatus != "approved"
}

func (s *Server) createModpackRevision(w http.ResponseWriter, r *http.Request, siteID string) {
	claims := currentClaims(r)
	current, err := modpackBySiteID(r.Context(), s.db, siteID, claims.Subject, true)
	if err != nil {
		writeProjectReadError(w, err, "modpack")
		return
	}
	if !canEditModpack(claims, current) {
		writeError(w, http.StatusForbidden, "permission denied")
		return
	}
	var request struct {
		Snapshot       json.RawMessage `json:"snapshot"`
		BaseRevisionID string          `json:"baseRevisionId"`
		ChangeReason   string          `json:"changeReason"`
	}
	if decodeJSON(r, &request) != nil {
		writeAPIError(w, 400, "INVALID_JSON", "invalid modpack revision JSON", 0, nil)
		return
	}
	snapshot, err := decodeModpackEdit(request.Snapshot, current.SiteID)
	if err != nil {
		writeModpackValidation(w, err)
		return
	}
	ossCfg := s.ossConfigFromSettings(r.Context())
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to start modpack revision")
		return
	}
	defer tx.Rollback(r.Context())
	snapshot.IconURL, err = validateStoredProjectIconURL(r.Context(), tx, ossCfg, snapshot.IconURL, current.IconURL, claims.Subject)
	if err != nil {
		if errors.Is(err, errInvalidStoredProjectIcon) {
			writeError(w, http.StatusBadRequest, "project icon must be an accessible, scanned raster image")
		} else {
			writeError(w, http.StatusServiceUnavailable, "project icon validation is unavailable")
		}
		return
	}
	if err = ensureModpackSiteIDAvailable(r.Context(), tx, snapshot.SiteID, current.ID); err != nil {
		writeModpackSiteIDError(w, err)
		return
	}
	if err = validateModpackGalleryFilesTx(r.Context(), tx, current.ID, claims.Subject, snapshot.GalleryImages); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	var baseRevision *int64
	if request.BaseRevisionID != "" {
		var value int64
		if err = tx.QueryRow(r.Context(), `select id from content_revisions where public_id=$1 and aggregate_type=$2 and aggregate_key=$3`,
			request.BaseRevisionID, modpackAggregate, current.PublicID).Scan(&value); err != nil {
			writeError(w, http.StatusConflict, "base revision is invalid")
			return
		}
		baseRevision = &value
	}
	raw, _ := json.Marshal(snapshot)
	created, ok := createManualProjectEdit(w, r, tx, createContentRevisionParams{
		EntityType: "modpack", EntityID: current.ID, AggregateType: modpackAggregate, AggregateKey: current.PublicID,
		BaseRevision: baseRevision, Snapshot: raw, Reason: strings.TrimSpace(request.ChangeReason),
		Source: "user", Metadata: map[string]any{"siteId": snapshot.SiteID}, Request: r,
	})
	if !ok {
		return
	}
	claims = created.actor
	status := created.status
	if status != "approved" {
		if err = validateMemberTargets(r.Context(), tx, snapshot.Mods); err != nil {
			if !writeProjectBindingConflict(w, err) {
				writeError(w, 500, "failed to check modpack members")
			}
			return
		}
	}
	if status == "approved" {
		canManageAuthors, canManageTeams := projectRelationshipPermissionsForClaims(claims)
		if err = applyModpackSnapshotTx(r.Context(), tx, current.ID, created.RevisionID, claims.Subject,
			canManageAuthors, canManageTeams, snapshot); err == nil {
			err = appendReviewResolutionTx(r.Context(), tx, created.ChangeRequestID, "approved", claims.Subject, "automatic approval", r)
		}
	}
	if writeProjectBindingConflict(w, err) {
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
		writeError(w, http.StatusInternalServerError, "failed to save modpack revision")
		return
	}
	if !s.requireSecurityVersionRefresh(w, r, "create_modpack_revision", 0,
		s.refreshProjectACLVersion(r.Context())) {
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"id": created.RevisionPublicID, "status": status, "siteId": snapshot.SiteID, "changeRequestId": created.ChangeRequestPublicID})
}

func decodeModpackEdit(raw json.RawMessage, current string) (createModpackRequest, error) {
	var snapshot createModpackRequest
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&snapshot); err != nil {
		return snapshot, fieldError("snapshot", "invalid modpack snapshot")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return snapshot, fieldError("snapshot", "expected object")
	}
	present := false
	for k := range fields {
		if strings.EqualFold(k, "siteId") {
			present = true
		}
	}
	if !present {
		snapshot.SiteID = current
	}
	if !validModSiteID(normalizeModSiteID(snapshot.SiteID)) {
		return snapshot, fieldError("siteId", "invalid or empty modpack address")
	}
	err := normalizeAndValidateModpackRequest(&snapshot)
	return snapshot, err
}

func normalizeAndValidateModpackRequest(request *createModpackRequest) error {
	err := normalizeAndValidateModpackRequestMode(request, false)
	request.ImportSelection = nil
	return err
}

func normalizeAndValidateModpackImportDraft(request *createModpackRequest) error {
	return normalizeAndValidateModpackRequestMode(request, true)
}

func normalizeAndValidateModpackRequestMode(request *createModpackRequest, importDraft bool) error {
	request.SiteID = normalizeModSiteID(request.SiteID)
	request.PrimaryName = strings.TrimSpace(request.PrimaryName)
	request.SecondaryName = strings.TrimSpace(request.SecondaryName)
	request.Abbreviation = strings.TrimSpace(request.Abbreviation)
	request.Summary = strings.TrimSpace(request.Summary)
	request.BodyMarkdown = strings.TrimSpace(request.BodyMarkdown)
	request.DefaultLocale = normalizeContentLocale(request.DefaultLocale)
	request.Environment = strings.TrimSpace(request.Environment)
	request.PrimaryCategory = strings.TrimSpace(request.PrimaryCategory)
	request.PackType = strings.ToLower(strings.TrimSpace(request.PackType))
	request.PackagingMethod = strings.ToLower(strings.TrimSpace(request.PackagingMethod))
	request.OfficialStatus = strings.TrimSpace(request.OfficialStatus)
	request.SourceStatus = strings.TrimSpace(request.SourceStatus)
	request.License = strings.TrimSpace(request.License)
	request.CurseForgeProjectID = strings.TrimSpace(request.CurseForgeProjectID)
	request.ModrinthProjectID = strings.TrimSpace(request.ModrinthProjectID)
	request.IconURL = strings.TrimSpace(request.IconURL)
	request.SubmissionMethod = strings.ToLower(strings.TrimSpace(request.SubmissionMethod))
	request.SearchKeywords = uniqueTrimmed(request.SearchKeywords, 80)
	request.Tags = uniqueTrimmed(request.Tags, 80)
	if request.PackType == "" {
		request.PackType = "native"
	}
	if request.PackagingMethod == "" {
		request.PackagingMethod = "other"
	}
	validLocale := isEditableContentLocale(request.DefaultLocale) || importDraft && request.DefaultLocale == "und"
	for _, check := range []struct {
		field string
		valid bool
	}{
		{"primaryName", request.PrimaryName != "" && len([]rune(request.PrimaryName)) <= 160}, {"defaultLocale", validLocale}, {"siteId", request.SiteID == "" || validModSiteID(request.SiteID)}, {"summary", len([]rune(request.Summary)) <= 500}, {"bodyMarkdown", len(request.BodyMarkdown) <= 1<<20},
		{"environment", stringSet("clientOnly", "serverOnly", "bothRequired")[request.Environment]},
		{"packType", stringSet("native", "customized")[request.PackType]},
		{"packagingMethod", stringSet("curseforge", "ftb", "other_launcher", "manual", "atlauncher", "modrinth", "mcbbs", "other")[request.PackagingMethod]},
		{"officialStatus", allowedModStatuses[request.OfficialStatus]}, {"sourceStatus", allowedModSourceStatuses[request.SourceStatus]},
		{"license", allowedModLicenses[request.License]}, {"submissionMethod", stringSet("manual", "modrinth", "curseforge")[request.SubmissionMethod]},
	} {
		if !check.valid {
			return fieldError(check.field, "invalid modpack value")
		}
	}
	if request.PrimaryCategory == "" {
		request.PrimaryCategory = "adventure"
	}
	if !catalogpolicy.IsModpackCategory(request.PrimaryCategory) {
		return fieldError("primaryCategory", "invalid modpack primary category")
	}
	for i, category := range request.Tags {
		if !allowedModpackCategories[category] {
			return fieldError(fmt.Sprintf("tags[%d]", i), "invalid modpack category")
		}
	}
	if request.IconURL != "" && !validHTTPURL(request.IconURL) {
		return fieldError("iconUrl", "invalid modpack icon URL")
	}
	if importDraft && (request.ImportSelection == nil || request.ImportSelection.Provider == "" || request.ImportSelection.ProjectID == "" ||
		request.ImportSelection.VersionID == "" || request.ImportSelection.FileName == "" || request.ImportSelection.ReleaseType != "release" || request.ImportSelection.PublishedAt == "") {
		return errors.New("invalid modpack import selection")
	}
	compatibilities, err := normalizeProjectCompatibility(request.Compatibilities)
	if err != nil {
		return err
	}
	if len(compatibilities) == 0 && !(importDraft && request.ImportSelection != nil && len(request.ImportSelection.SuggestedLoaders) > 0) {
		return fieldError("compatibilities", "a modpack requires at least one loader and Minecraft version")
	}
	request.Compatibilities = compatibilities
	request.Links, err = normalizeProjectLinks(request.Links)
	if err != nil {
		return err
	}
	authors, err := normalizeProjectAuthors(request.Authors)
	if err != nil {
		return err
	}
	request.Authors = authors
	if len(request.GalleryImages) > 32 {
		return fieldError("galleryImages", "too many gallery images")
	}
	if len(request.Mods) > 2000 {
		return fieldError("mods", "too many mods")
	}
	type referenceKey struct {
		modPublicID, provider, providerProjectID, providerVersionID, fileName string
		fallbackIdentifier                                                    string
	}
	mods := make([]modpackModPayload, 0, len(request.Mods))
	seenMods := make(map[referenceKey]int, len(request.Mods))
	for i, item := range request.Mods {
		item.ModPublicID = strings.ToLower(strings.TrimSpace(item.ModPublicID))
		item.Provider = strings.ToLower(strings.TrimSpace(item.Provider))
		item.ProviderProjectID = strings.TrimSpace(item.ProviderProjectID)
		item.ProviderVersionID = strings.TrimSpace(item.ProviderVersionID)
		item.Identifier = strings.TrimSpace(item.Identifier)
		item.ModName = strings.TrimSpace(item.ModName)
		item.FileName = strings.TrimSpace(item.FileName)
		if item.Provider == "" {
			item.Provider = "manual"
		}
		if len(item.Identifier) > 256 || len(item.FileName) > 1024 || len(item.ProviderProjectID) > 256 || len(item.ProviderVersionID) > 256 || len(item.ModName) > 512 || item.ModPublicID != "" && !validCatalogPublicID(item.ModPublicID) || !stringSet("manual", "modrinth", "curseforge", "index")[item.Provider] ||
			item.ModPublicID == "" && item.ProviderProjectID == "" && item.Identifier == "" {
			return fieldError(fmt.Sprintf("mods[%d]", i), "invalid modpack mod reference")
		}
		key := referenceKey{
			modPublicID: item.ModPublicID, provider: item.Provider, providerProjectID: item.ProviderProjectID,
			providerVersionID: item.ProviderVersionID, fileName: item.FileName,
		}
		if item.ModPublicID == "" && item.ProviderProjectID == "" {
			key.fallbackIdentifier = strings.ToLower(item.Identifier)
		}
		if prev, ok := seenMods[key]; ok {
			other := mods[prev]
			// Keep the first occurrence's display and requirement metadata,
			// but never silently discard contradicting identity evidence.
			if !strings.EqualFold(item.Identifier, other.Identifier) {
				return fieldError(fmt.Sprintf("mods[%d]", i), "duplicate member has conflicting identifier")
			}
			continue
		}
		seenMods[key] = len(mods)
		mods = append(mods, item)
	}
	request.Mods = mods
	return nil
}

func (s *Server) prepareImportedModpackAssets(ctx context.Context, snapshot *createModpackRequest, publicID string, actorID int64) error {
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
			log.Printf("store imported modpack author avatar: provider=%s author=%q: %v", snapshot.SubmissionMethod, author.Name, err)
			author.AvatarURL = ""
			continue
		}
		author.AvatarURL = avatar.URL
		author.AvatarFileID, author.AvatarInternalID = &avatar.FilePublicID, &avatar.FileInternalID
	}
	if snapshot.IconURL != "" {
		iconURL, err := s.mirrorExternalProjectIcon(ctx, snapshot.IconURL, "modpack", publicID, actorID)
		if err != nil {
			return fmt.Errorf("failed to store imported modpack icon: %w", err)
		}
		snapshot.IconURL = iconURL
	}
	return nil
}

func applyModpackSnapshotTx(ctx context.Context, tx pgx.Tx, modpackID, revisionID, actorID int64,
	canManageAuthors, canManageTeams bool, snapshot createModpackRequest) error {
	if err := checkProjectRevisionModerationTx(ctx, tx, modpackAggregate, modpackID); err != nil {
		return err
	}
	if !validModSiteID(snapshot.SiteID) {
		return errModpackSiteIDTaken
	}
	if err := ensureModpackSiteIDAvailable(ctx, tx, snapshot.SiteID, modpackID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `update modpacks set slug=$2,primary_name=$3,secondary_name=$4,abbreviation=$5,
		summary=$6,default_locale=$7,environment=$8,primary_category=$9,pack_type=$10,packaging_method=$11,
		official_status=$12,source_status=$13,license=$14,curseforge_project_id=$15,modrinth_project_id=$16,
		icon_url=$17,body_markdown=$18,search_keywords=$19,submission_method=$20,review_status='approved',published_revision_id=$21,
		published_at=coalesce(published_at,now()),updated_at=now() where id=$1`, modpackID, snapshot.SiteID,
		snapshot.PrimaryName, snapshot.SecondaryName, snapshot.Abbreviation, snapshot.Summary, snapshot.DefaultLocale,
		snapshot.Environment, snapshot.PrimaryCategory, snapshot.PackType, snapshot.PackagingMethod,
		snapshot.OfficialStatus, snapshot.SourceStatus, snapshot.License,
		snapshot.CurseForgeProjectID, snapshot.ModrinthProjectID, snapshot.IconURL, snapshot.BodyMarkdown,
		snapshot.SearchKeywords, snapshot.SubmissionMethod, revisionID); err != nil {
		return err
	}
	return replaceModpackAssociationsTx(ctx, tx, modpackID, revisionID, actorID, true,
		canManageAuthors, canManageTeams, snapshot)
}

func replaceModpackAssociationsTx(ctx context.Context, tx pgx.Tx, modpackID, revisionID, actorID int64,
	projectApproved, canManageAuthors, canManageTeams bool, snapshot createModpackRequest) error {
	if err := syncProjectMetadata(ctx, tx, "modpack", modpackID, snapshot.Links, snapshot.Tags, snapshot.Compatibilities); err != nil {
		return err
	}
	if err := syncProjectCreatorBindingsTx(ctx, tx, "modpack", modpackID, snapshot.Authors, actorID,
		projectApproved, canManageAuthors, canManageTeams, nil); err != nil {
		return err
	}
	if err := syncModpackMembers(ctx, tx, modpackID, snapshot.Mods); err != nil {
		return err
	}
	if revisionID > 0 {
		var uploader int64
		if err := tx.QueryRow(ctx, `select coalesce(created_by,0) from content_revisions where id=$1`, revisionID).Scan(&uploader); err != nil {
			return err
		}
		return replaceModpackGalleryImagesTx(ctx, tx, modpackID, revisionID, uploader, snapshot.GalleryImages)
	}
	return nil
}

func scanModpack(row scanner) (modpackResponse, error) {
	var item modpackResponse
	err := row.Scan(&item.ID, &item.PublicID, &item.SiteID, &item.PrimaryName, &item.SecondaryName,
		&item.Abbreviation, &item.Summary, &item.DefaultLocale, &item.Environment, &item.PrimaryCategory,
		&item.PackType, &item.PackagingMethod, &item.OfficialStatus, &item.SourceStatus, &item.License, &item.CurseForgeProjectID, &item.ModrinthProjectID,
		&item.IconURL, &item.BodyMarkdown, &item.SearchKeywords, &item.SubmissionMethod, &item.ReviewStatus,
		&item.SubmittedByInternal, &item.SubmittedBy, &item.PublishedRevisionID, &item.CreatedAt, &item.UpdatedAt, &item.PublishedAt)
	item.Compatibilities = []modLoaderCompatibilityPayload{}
	item.Tags = []string{}
	item.Authors = []modAuthorPayload{}
	item.Links = []modLinkPayload{}
	item.GalleryImages = []modGalleryImagePayload{}
	item.Mods = []modpackModPayload{}
	return item, err
}

func scanModpackCatalogCard(row scanner) (modpackCatalogCard, error) {
	var item modpackCatalogCard
	err := scanCatalogCard(row, &item)
	return item, err
}
func scanCatalogCard(row scanner, item *modpackCatalogCard, extra ...any) error {
	columns := []any{&item.ID, &item.PublicID, &item.SiteID, &item.PrimaryName, &item.SecondaryName, &item.Abbreviation, &item.Summary, &item.DefaultLocale, &item.Environment, &item.PrimaryCategory,
		&item.OfficialStatus, &item.SourceStatus, &item.License, &item.CurseForgeProjectID, &item.ModrinthProjectID,
		&item.IconURL, &item.SearchKeywords, &item.ReviewStatus, &item.CreatedAt, &item.UpdatedAt, &item.PublishedAt,
		&item.HasGallery, &item.Stats}
	err := row.Scan(append(columns, extra...)...)
	item.Compatibilities = []modLoaderCompatibilityPayload{}
	item.Tags = []string{}
	item.Authors = []catalogCardAuthorPayload{}
	return err
}

func (s *Server) loadModpackCatalogAssociations(ctx context.Context, items []modpackCatalogCard) error {
	if len(items) == 0 {
		return nil
	}
	byID := make(map[int64]*modpackCatalogCard, len(items))
	ids := make([]int64, 0, len(items))
	for index := range items {
		byID[items[index].ID] = &items[index]
		ids = append(ids, items[index].ID)
	}
	return s.loadCatalogCardFields(ctx, ids, byID, "modpack")
}

func (s *Server) loadCatalogCardFields(ctx context.Context, ids []int64, byID map[int64]*modpackCatalogCard, kind string) error {
	compatibilitySQL := modpackCatalogCompatibilitiesSQL
	if kind == "mod" {
		compatibilitySQL = strings.ReplaceAll(compatibilitySQL, "modpack_", "mod_")
	}
	rows, err := s.db.Query(ctx, compatibilitySQL, ids)
	if err != nil {
		return err
	}
	for rows.Next() {
		var id int64
		var value modLoaderCompatibilityPayload
		if err = rows.Scan(&id, &value.Loader, &value.Versions); err != nil {
			rows.Close()
			return err
		}
		byID[id].Compatibilities = append(byID[id].Compatibilities, value)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	tagsSQL := `select modpack_id,tag from (
		select modpack_id,tag,row_number() over(partition by modpack_id order by tag) position
		from modpack_tags where modpack_id=any($1)
	) ranked where position<=32 order by modpack_id,position`
	if kind == "mod" {
		tagsSQL = strings.ReplaceAll(tagsSQL, "modpack_", "mod_")
	}
	rows, err = s.db.Query(ctx, tagsSQL, ids)
	if err != nil {
		return err
	}
	for rows.Next() {
		var id int64
		var tag string
		if err = rows.Scan(&id, &tag); err != nil {
			rows.Close()
			return err
		}
		byID[id].Tags = append(byID[id].Tags, tag)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	rows, err = s.db.Query(ctx, `select subject_id,name,role from (
		select binding.subject_id,creator.name,coalesce(role.name,binding.role_snapshot) role,row_number() over(
			partition by binding.subject_id order by binding.display_order,binding.id) position
		from content_creator_bindings binding join creators creator on creator.id=binding.creator_id
		left join creator_role_definitions role on role.id=binding.role_id
		where binding.subject_type=$2 and binding.subject_id=any($1) and binding.status='approved'
	) ranked where position<=8 order by subject_id,position`, ids, kind)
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
	rows.Close()
	return rows.Err()
}

func modpackBySiteID(ctx context.Context, reader projectDetailReader, siteID string, viewerID int64, editor bool) (modpackResponse, error) {
	row := reader.QueryRow(ctx, `select pack.id,pack.public_id,pack.slug,pack.primary_name,pack.secondary_name,
		pack.abbreviation,pack.summary,pack.default_locale,pack.environment,pack.primary_category,pack.pack_type,
		pack.packaging_method,pack.official_status,
		pack.source_status,pack.license,pack.curseforge_project_id,pack.modrinth_project_id,pack.icon_url,
		pack.body_markdown,pack.search_keywords,pack.submission_method,pack.review_status,pack.submitted_by,
		coalesce(account.public_id,''),revision.public_id,pack.created_at,pack.updated_at,pack.published_at
		from modpacks pack left join users account on account.id=pack.submitted_by
		left join content_revisions revision on revision.id=pack.published_revision_id
		where pack.slug=$1 and ($2 or pack.review_status='approved' or pack.submitted_by=$3)`, siteID, editor, viewerID)
	item, err := scanModpack(row)
	if err != nil {
		return item, err
	}
	values := []modpackResponse{item}
	if err = loadModpackAssociations(ctx, reader, values); err != nil {
		return item, err
	}
	return values[0], nil
}

func loadModpackAssociations(ctx context.Context, reader projectDetailReader, items []modpackResponse) error {
	if len(items) == 0 {
		return nil
	}
	byID := make(map[int64]*modpackResponse, len(items))
	ids := make([]int64, 0, len(items))
	for index := range items {
		byID[items[index].ID] = &items[index]
		ids = append(ids, items[index].ID)
	}
	rows, err := reader.Query(ctx, `select modpack_id,loader,array_agg(minecraft_version order by minecraft_version desc)
		from modpack_loader_compatibilities where modpack_id=any($1) group by modpack_id,loader order by modpack_id,loader`, ids)
	if err != nil {
		return err
	}
	for rows.Next() {
		var id int64
		var value modLoaderCompatibilityPayload
		if err = rows.Scan(&id, &value.Loader, &value.Versions); err != nil {
			rows.Close()
			return err
		}
		byID[id].Compatibilities = append(byID[id].Compatibilities, value)
	}
	if err = finishRows(rows); err != nil {
		return err
	}
	rows, err = reader.Query(ctx, `select modpack_id,tag from modpack_tags where modpack_id=any($1) order by modpack_id,tag`, ids)
	if err != nil {
		return err
	}
	for rows.Next() {
		var id int64
		var tag string
		if err = rows.Scan(&id, &tag); err != nil {
			rows.Close()
			return err
		}
		byID[id].Tags = append(byID[id].Tags, tag)
	}
	if err = finishRows(rows); err != nil {
		return err
	}
	rows, err = reader.Query(ctx, `select modpack_id,link_type,url,note from modpack_links where modpack_id=any($1) order by modpack_id,display_order,id`, ids)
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
	rows, err = reader.Query(ctx, `select binding.subject_id,creator.public_id,creator.kind,creator.name,creator.avatar_url,
		coalesce(role.public_id,''),coalesce(role.name,binding.role_snapshot),coalesce((select jsonb_agg(jsonb_build_object(
		'creatorId',member.public_id,'kind',member.kind,'name',member.name,'avatarUrl',member.avatar_url,
		'roleId',member_role.public_id,'role',member_role.name,'title',membership.title) order by membership.display_order,membership.created_at)
		from creator_team_members membership join creators member on member.id=membership.member_creator_id
		join creator_role_definitions member_role on member_role.id=membership.role_id
		where membership.team_id=creator.id and membership.status='approved'),'[]'::jsonb)
		from content_creator_bindings binding join creators creator on creator.id=binding.creator_id
		left join creator_role_definitions role on role.id=binding.role_id
		where binding.subject_type='modpack' and binding.subject_id=any($1) and binding.status='approved'
		order by binding.subject_id,binding.display_order,binding.id`, ids)
	if err != nil {
		return err
	}
	for rows.Next() {
		var id int64
		var value modAuthorPayload
		var raw []byte
		if err = rows.Scan(&id, &value.CreatorID, &value.Kind, &value.Name, &value.AvatarURL, &value.RoleID, &value.Role, &raw); err != nil {
			rows.Close()
			return err
		}
		_ = json.Unmarshal(raw, &value.Members)
		byID[id].Authors = append(byID[id].Authors, value)
	}
	if err = finishRows(rows); err != nil {
		return err
	}
	rows, err = reader.Query(ctx, `select gallery.modpack_id,gallery.public_id,file.public_id,file.original_name,file.content_type,file.size_bytes
		from modpack_gallery_images gallery join oss_files file on file.id=gallery.oss_file_id and file.status='active'
		where gallery.modpack_id=any($1) order by gallery.modpack_id,gallery.display_order,gallery.id`, ids)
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
		value.URL = "/api/v1/modpacks/" + url.PathEscape(byID[id].SiteID) + "/gallery/" + value.PublicID
		byID[id].GalleryImages = append(byID[id].GalleryImages, value)
	}
	if err = finishRows(rows); err != nil {
		return err
	}
	rows, err = reader.Query(ctx, modpackMemberDetails, ids)
	if err != nil {
		return err
	}
	for rows.Next() {
		var id int64
		var value modpackModPayload
		if err = rows.Scan(&id, &value.ModPublicID, &value.ModSiteID, &value.ModName, &value.IconURL, &value.Provider, &value.ProviderProjectID, &value.ProviderVersionID, &value.Identifier, &value.FileName, &value.ClientRequired, &value.ServerRequired, &value.Resolved); err != nil {
			rows.Close()
			return err
		}
		byID[id].Mods = append(byID[id].Mods, value)
	}
	return finishRows(rows)
}

func canEditModpack(claims security.Claims, item modpackResponse) bool {
	return canEditProjectRevision(claims, "modpack", item.PublicID)
}

var errModpackSiteIDTaken = errors.New("modpack site ID exists")

func availableModpackSiteID(ctx context.Context, query databaseQuery, name string) (string, error) {
	return availableProjectSiteID(modSiteIDBase(name), errModpackSiteIDTaken, func(candidate string) error {
		return ensureModpackSiteIDAvailable(ctx, query, candidate, 0)
	})
}

func writeModpackSiteIDError(w http.ResponseWriter, err error) {
	if errors.Is(err, errModpackSiteIDTaken) {
		writeError(w, http.StatusConflict, "modpack site ID is already used")
	} else {
		writeError(w, http.StatusInternalServerError, "failed to check modpack site ID")
	}
}

func ensureModpackSiteIDAvailable(ctx context.Context, query databaseQuery, siteID string, excludeID int64) error {
	var exists bool
	if err := query.QueryRow(ctx, `select exists(select 1 from modpacks where slug=$1 and id<>$2)`, siteID, excludeID).Scan(&exists); err != nil {
		return err
	}
	if exists {
		return errModpackSiteIDTaken
	}
	return nil
}

func validateModpackGalleryFilesTx(ctx context.Context, tx pgx.Tx, modpackID, actorID int64, images []modGalleryImagePayload) error {
	if err := lockProjectGallery(ctx, tx, "modpack", modpackID, images); err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, image := range images {
		if image.FileID == "" || seen[image.FileID] {
			return errors.New("modpack gallery contains an invalid or duplicate image")
		}
		seen[image.FileID] = true
		allowExisting := false
		if image.PublicID != "" {
			var existingModpackID int64
			var existingFileID string
			err := tx.QueryRow(ctx, `select gallery.modpack_id,file.public_id from modpack_gallery_images gallery join oss_files file on file.id=gallery.oss_file_id where gallery.public_id=$1`, image.PublicID).Scan(&existingModpackID, &existingFileID)
			allowExisting = err == nil && existingModpackID == modpackID && existingFileID == image.FileID
			if err != nil && !errors.Is(err, pgx.ErrNoRows) || err == nil && !allowExisting {
				return errors.New("modpack gallery image reference is invalid")
			}
		}
		file, err := resolveTrustedRasterOSSFilePublicID(ctx, tx, image.FileID, ossRasterBindingScope{UploaderID: actorID, AllowAnyUploader: allowExisting})
		if err != nil {
			return errors.New("modpack gallery image is unavailable or not owned by the editor")
		}
		var used bool
		if err = tx.QueryRow(ctx, `select exists(select 1 from modpack_gallery_images where oss_file_id=$1 and modpack_id<>$2)`, file.ID, modpackID).Scan(&used); err != nil || used {
			return errors.New("modpack gallery image is already used")
		}
	}
	return nil
}

func replaceModpackGalleryImagesTx(ctx context.Context, tx pgx.Tx, modpackID, revisionID, actorID int64, images []modGalleryImagePayload) error {
	return syncProjectGalleryTx(ctx, tx, "modpack", modpackID, revisionID, actorID, images)
}

func (s *Server) modpackGalleryImage(w http.ResponseWriter, r *http.Request) {
	var objectKey, contentType string
	var anonymousAllowed bool
	err := s.db.QueryRow(r.Context(), `select file.object_key,file.content_type,
		coalesce(pack.review_status='approved' or pack.submitted_by=0,false)
		from modpack_gallery_images gallery
		join modpacks pack on pack.id=gallery.modpack_id and pack.slug=$1
		join oss_files file on file.id=gallery.oss_file_id and file.status='active'
		where gallery.public_id=$2 and (pack.review_status='approved' or pack.submitted_by=$3)`, normalizeModSiteID(r.PathValue("siteId")), strings.ToLower(r.PathValue("publicId")), currentClaims(r).Subject).Scan(&objectKey, &contentType, &anonymousAllowed)
	if err != nil {
		writeProjectReadError(w, err, "modpack gallery image")
		return
	}
	s.redirectCatalogOSSAsset(anonymousPublicRasterRedirect(w, anonymousAllowed), r, objectKey, contentType)
}

func (s *Server) modpackHistory(w http.ResponseWriter, r *http.Request) {
	siteID := normalizeModSiteID(r.PathValue("siteId"))
	page, err := parseContentHistoryPageRequest(r.URL.Query(), contentHistoryScope("modpack", siteID))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	parent := s.db.QueryRow(r.Context(), `select public_id,review_status,coalesce(submitted_by,0),published_revision_id from modpacks where slug=$1`, siteID)
	s.writeProjectHistory(w, r, parent, "modpack", "modpack", modpackAggregate, page)
}
