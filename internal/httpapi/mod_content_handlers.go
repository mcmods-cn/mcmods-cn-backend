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

const (
	modContentAggregateVersion  = "mod_content_version"
	modContentAggregateTemplate = "mod_content_template"
	modContentAggregateSection  = "mod_content_section"
	modContentAggregateResource = "mod_content_resource"
)

type modContentVersionEdit struct {
	Label             string   `json:"label"`
	MinecraftVersions []string `json:"minecraftVersions"`
	Loaders           []string `json:"loaders"`
	ModVersion        string   `json:"modVersion"`
	Reason            string   `json:"reason"`
	BaseRevisionID    *string  `json:"baseRevisionId,omitempty"`
}

type modContentTemplateEdit struct {
	Code               string                    `json:"code"`
	DefaultLocale      string                    `json:"defaultLocale"`
	DefaultDisplayMode string                    `json:"defaultDisplayMode"`
	Definition         map[string]any            `json:"definition"`
	Localizations      []catalogLocalizationEdit `json:"localizations"`
	Reason             string                    `json:"reason"`
	BaseRevisionID     *string                   `json:"baseRevisionId,omitempty"`
}

type modContentSectionResourceEdit struct {
	VersionPublicID  string `json:"versionPublicId"`
	ResourcePublicID string `json:"resourcePublicId"`
	Ordinal          int    `json:"ordinal"`
}

type modContentSectionEdit struct {
	VersionPublicID  string                          `json:"versionPublicId"`
	TemplatePublicID string                          `json:"templatePublicId"`
	ParentPublicID   string                          `json:"parentPublicId"`
	DefaultLocale    string                          `json:"defaultLocale"`
	DisplayMode      string                          `json:"displayMode"`
	Ordinal          int                             `json:"ordinal"`
	Localizations    []catalogLocalizationEdit       `json:"localizations"`
	Resources        []modContentSectionResourceEdit `json:"resources"`
	Reason           string                          `json:"reason"`
	BaseRevisionID   *string                         `json:"baseRevisionId,omitempty"`
}

type modContentResourceEdit struct {
	BaseImportGeneration  string                    `json:"baseImportGeneration,omitempty"`
	ResourcePublicID      string                    `json:"resourcePublicId"`
	KindCode              string                    `json:"kindCode"`
	CanonicalID           string                    `json:"canonicalId"`
	VersionPublicID       string                    `json:"versionPublicId"`
	SectionPublicID       *string                   `json:"sectionPublicId,omitempty"`
	EntryTypeCode         string                    `json:"entryTypeCode"`
	DefaultLocale         string                    `json:"defaultLocale"`
	Definition            map[string]any            `json:"definition"`
	IconSmallFilePublicID *string                   `json:"iconSmallFilePublicId,omitempty"`
	IconFilePublicID      *string                   `json:"iconFilePublicId,omitempty"`
	RenderFilePublicID    *string                   `json:"renderFilePublicId,omitempty"`
	Localizations         []catalogLocalizationEdit `json:"localizations"`
	Reason                string                    `json:"reason"`
	BaseRevisionID        *string                   `json:"baseRevisionId,omitempty"`
}

type modContentResourceLocalizationState struct {
	Name            string
	Summary         string
	ContentMarkdown string
	Provenance      string
}

type modContentSnapshot struct {
	Kind            string                  `json:"kind"`
	Operation       string                  `json:"operation"`
	ModID           int64                   `json:"-"`
	ModPublicID     string                  `json:"modId"`
	ModSiteID       string                  `json:"modSiteId"`
	PublicID        string                  `json:"publicId"`
	Version         *modContentVersionEdit  `json:"version,omitempty"`
	Template        *modContentTemplateEdit `json:"template,omitempty"`
	Section         *modContentSectionEdit  `json:"section,omitempty"`
	Layout          *modContentLayoutEdit   `json:"layout,omitempty"`
	Resource        *modContentResourceEdit `json:"resource,omitempty"`
	CreatedBinding  bool                    `json:"createdBinding,omitempty"`
	CreatedIdentity bool                    `json:"createdIdentity,omitempty"`
}

type modContentMutationResult struct {
	PublicID        string `json:"publicId"`
	RevisionID      string `json:"revisionId"`
	ChangeRequestID string `json:"changeRequestId"`
	ReviewStatus    string `json:"reviewStatus"`
	ActivityEventID string `json:"activityEventId"`
}

func modContentAggregate(aggregateType string) bool {
	return aggregateType == modContentAggregateVersion || aggregateType == modContentAggregateTemplate || aggregateType == modContentAggregateSection || aggregateType == modContentAggregateResource
}

func normalizeModContentResourceEdit(edit *modContentResourceEdit) error {
	return normalizeModContentResourceEditWithPolicy(edit, false)
}

func normalizeModContentResourceUpdateEdit(edit *modContentResourceEdit) error {
	return normalizeModContentResourceEditWithPolicy(edit, true)
}

func normalizeModContentResourceEditWithPolicy(edit *modContentResourceEdit, allowImmutableNonEditableLocales bool) error {
	edit.ResourcePublicID = strings.ToLower(strings.TrimSpace(edit.ResourcePublicID))
	edit.KindCode = strings.ToLower(strings.TrimSpace(edit.KindCode))
	edit.CanonicalID = strings.ToLower(strings.TrimSpace(edit.CanonicalID))
	edit.VersionPublicID = strings.ToLower(strings.TrimSpace(edit.VersionPublicID))
	edit.EntryTypeCode = strings.ToLower(strings.TrimSpace(edit.EntryTypeCode))
	if edit.EntryTypeCode == "" {
		edit.EntryTypeCode = "default"
	}
	if edit.SectionPublicID != nil {
		value := strings.ToLower(strings.TrimSpace(*edit.SectionPublicID))
		edit.SectionPublicID = &value
	}
	for _, filePublicID := range []*string{edit.IconSmallFilePublicID, edit.IconFilePublicID, edit.RenderFilePublicID} {
		if filePublicID == nil {
			continue
		}
		*filePublicID = strings.ToLower(strings.TrimSpace(*filePublicID))
		if *filePublicID != "" && !validCatalogPublicID(*filePublicID) {
			return errCatalogEditorInvalid
		}
	}
	edit.Reason = strings.TrimSpace(edit.Reason)
	if len(edit.Reason) > 500 || edit.VersionPublicID == "" || !modContentTemplateCodePattern.MatchString(edit.EntryTypeCode) ||
		(edit.ResourcePublicID == "" && (edit.KindCode == "" || edit.CanonicalID == "")) {
		return errCatalogEditorInvalid
	}
	if edit.Definition == nil {
		edit.Definition = map[string]any{}
	}
	if encoded, err := json.Marshal(edit.Definition); err != nil || len(encoded) > 512*1024 {
		return errCatalogEditorInvalid
	}
	defaultLocale, localizations, err := normalizeModContentResourceLocalizations(edit.DefaultLocale, edit.Localizations, allowImmutableNonEditableLocales)
	if err != nil || requireCatalogCreateDefaultLocalization(defaultLocale, localizations) != nil {
		return errCatalogEditorInvalid
	}
	edit.DefaultLocale, edit.Localizations = defaultLocale, localizations
	return nil
}

func normalizeModContentResourceLocalizations(defaultLocale string, localizations []catalogLocalizationEdit, allowNonEditable bool) (string, []catalogLocalizationEdit, error) {
	if !allowNonEditable {
		return normalizeCatalogLocalizations(defaultLocale, localizations)
	}
	seen := make(map[string]struct{}, len(localizations))
	for index := range localizations {
		locale, err := normalizeCatalogLocale(localizations[index].Locale)
		if err != nil {
			return "", nil, fmt.Errorf("%w: invalid locale", errCatalogEditorInvalid)
		}
		if _, exists := seen[locale]; exists {
			return "", nil, fmt.Errorf("%w: duplicate locale", errCatalogEditorInvalid)
		}
		seen[locale] = struct{}{}
		localizations[index].Locale = locale
		if isEditableContentLocale(locale) {
			localizations[index].Name = strings.TrimSpace(localizations[index].Name)
			localizations[index].Summary = strings.TrimSpace(localizations[index].Summary)
			localizations[index].Provenance = "human"
			localizations[index].SourceLocale = ""
			editable := true
			localizations[index].Editable = &editable
			localizations[index].ReviewStatus = "approved"
		}
		if len(localizations[index].Name) > 512 || len(localizations[index].Summary) > 4096 || len(localizations[index].ContentMarkdown) > maxModExportEntryMarkdownBytes {
			return "", nil, fmt.Errorf("%w: localized content is too large", errCatalogEditorInvalid)
		}
	}
	if strings.TrimSpace(defaultLocale) == "" {
		defaultLocale = "en-US"
	}
	normalizedDefault, err := normalizeCatalogLocale(defaultLocale)
	if err != nil {
		return "", nil, fmt.Errorf("%w: invalid default locale", errCatalogEditorInvalid)
	}
	return normalizedDefault, localizations, nil
}

func preserveImmutableModContentResourceLocales(existingDefaultLocale string, existing map[string]modContentResourceLocalizationState, edit *modContentResourceEdit) error {
	existingDefaultLocale = normalizeContentLocale(existingDefaultLocale)
	if !isEditableContentLocale(existingDefaultLocale) && edit.DefaultLocale != existingDefaultLocale {
		return fmt.Errorf("%w: non-editable default locale cannot be changed", errCatalogEditorInvalid)
	}
	submitted := make(map[string]int, len(edit.Localizations))
	for index := range edit.Localizations {
		localization := &edit.Localizations[index]
		submitted[localization.Locale] = index
		if isEditableContentLocale(localization.Locale) {
			continue
		}
		current, exists := existing[localization.Locale]
		if !exists ||
			current.Name != localization.Name ||
			current.Summary != localization.Summary ||
			current.ContentMarkdown != localization.ContentMarkdown {
			return fmt.Errorf("%w: non-editable localization cannot be added or changed", errCatalogEditorInvalid)
		}
		localization.Provenance = current.Provenance
		localization.SourceLocale = ""
		editable := false
		localization.Editable = &editable
		localization.ReviewStatus = "approved"
	}
	for locale := range existing {
		if isEditableContentLocale(locale) {
			continue
		}
		if _, exists := submitted[locale]; !exists {
			return fmt.Errorf("%w: non-editable localization cannot be removed", errCatalogEditorInvalid)
		}
	}
	if !isEditableContentLocale(edit.DefaultLocale) && edit.DefaultLocale != existingDefaultLocale {
		return fmt.Errorf("%w: non-editable default locale cannot be selected", errCatalogEditorInvalid)
	}
	return nil
}

type modContentResourceStateQuerier interface {
	QueryRow(context.Context, string, ...any) pgx.Row
	Query(context.Context, string, ...any) (pgx.Rows, error)
}

func loadModContentResourceLocalizationState(ctx context.Context, query modContentResourceStateQuerier, resourceID, versionID int64, lock bool) (string, map[string]modContentResourceLocalizationState, error) {
	detailQuery := `select default_locale from mod_resource_version_details where resource_id=$1 and version_id=$2`
	localizationQuery := `select locale,name,summary,content_markdown,provenance
		from mod_resource_version_detail_localizations where resource_id=$1 and version_id=$2`
	if lock {
		detailQuery += ` for update`
		localizationQuery += ` for update`
	}
	var defaultLocale string
	if err := query.QueryRow(ctx, detailQuery, resourceID, versionID).Scan(&defaultLocale); err != nil {
		return "", nil, err
	}
	rows, err := query.Query(ctx, localizationQuery, resourceID, versionID)
	if err != nil {
		return "", nil, err
	}
	defer rows.Close()
	localizations := make(map[string]modContentResourceLocalizationState)
	for rows.Next() {
		var locale string
		var localization modContentResourceLocalizationState
		if err = rows.Scan(&locale, &localization.Name, &localization.Summary, &localization.ContentMarkdown, &localization.Provenance); err != nil {
			return "", nil, err
		}
		localizations[normalizeContentLocale(locale)] = localization
	}
	if err = rows.Err(); err != nil {
		return "", nil, err
	}
	return normalizeContentLocale(defaultLocale), localizations, nil
}

func reserveModContentResourceDetailWithSubtypeTx(ctx context.Context, tx pgx.Tx, resourceID, versionID, modID int64, entryTypeCode, defaultLocale string, definition []byte, iconSmallFileID, iconFileID, renderFileID *int64, actorID int64) error {
	var reservedResourceID int64
	err := tx.QueryRow(ctx, `insert into mod_resource_version_details(resource_id,version_id,entry_type_code,default_locale,definition,icon_small_file_id,icon_file_id,render_file_id,status,created_by,updated_by)
		values($1,$2,$3,$4,$5::jsonb,$6,$7,$8,'pending',$9,$9)
		on conflict(resource_id,version_id) do update set
			default_locale=excluded.default_locale,
			entry_type_code=excluded.entry_type_code,
			definition=excluded.definition,
			icon_small_file_id=excluded.icon_small_file_id,
			icon_file_id=excluded.icon_file_id,
			render_file_id=excluded.render_file_id,
			projection_source='manual',
			import_source_namespace='',
			import_source_kind='',
			import_revision_id='',
			status='pending',
			published_revision_id=null,
			updated_by=excluded.updated_by,
			updated_at=now()
		where mod_resource_version_details.status='archived'
		  and exists(select 1 from mod_resource_bindings binding
			where binding.resource_id=excluded.resource_id and binding.mod_id=$10)
		returning resource_id`, resourceID, versionID, entryTypeCode, defaultLocale, string(definition), iconSmallFileID, iconFileID, renderFileID, actorID, modID).Scan(&reservedResourceID)
	if err != nil {
		return err
	}
	if reservedResourceID != resourceID {
		return errCatalogEditorInvalid
	}
	_, err = tx.Exec(ctx, `delete from mod_resource_version_detail_localizations where resource_id=$1 and version_id=$2`, resourceID, versionID)
	return err
}

type modContentImageQuerier interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

type modContentEntryTypeDefinition struct {
	Code      string                     `json:"code"`
	KindCodes []string                   `json:"kindCodes"`
	Names     map[string]string          `json:"names"`
	Groups    []modContentEntryTypeGroup `json:"groups"`
	Enabled   *bool                      `json:"enabled,omitempty"`
}

type modContentEntryTypeGroup struct {
	Code         string                     `json:"code"`
	Names        map[string]string          `json:"names"`
	Descriptions map[string]string          `json:"descriptions"`
	Fields       []modContentEntryTypeField `json:"fields"`
}

type modContentEntryTypeField struct {
	Code              string            `json:"code"`
	Type              string            `json:"type"`
	Format            string            `json:"format,omitempty"`
	Names             map[string]string `json:"names"`
	ReferenceKind     string            `json:"referenceKind"`
	ReferenceRegistry string            `json:"referenceRegistry"`
	Paths             [][]string        `json:"paths"`
	Enabled           *bool             `json:"enabled,omitempty"`
	Editable          *bool             `json:"editable,omitempty"`
}

type modContentTemplateDefinition struct {
	ResourceKinds []string                        `json:"resourceKinds"`
	EntryTypes    []modContentEntryTypeDefinition `json:"entryTypes"`
}

func modContentDefinitionValue(definition map[string]any, paths [][]string) (any, bool) {
	for _, path := range paths {
		var current any = definition
		found := true
		for _, segment := range path {
			object, ok := current.(map[string]any)
			if !ok {
				found = false
				break
			}
			current, ok = object[segment]
			if !ok {
				found = false
				break
			}
		}
		if found {
			return current, true
		}
	}
	return nil, false
}

func resolveModContentImageFileID(ctx context.Context, query modContentImageQuerier, filePublicID *string, actorID, resourceID, versionID int64, trustedSnapshot bool, kind, variant string) (*int64, error) {
	if filePublicID == nil || strings.TrimSpace(*filePublicID) == "" {
		return nil, nil
	}
	var fileID int64
	var source, site string
	var retained, owned bool
	if variant != modIconSmall && variant != modIconLarge && variant != modRender {
		return nil, errCatalogEditorReference
	}
	err := query.QueryRow(ctx, `select file.id,file.source,m.slug,coalesce(file.uploader_id=$2,false),
        exists(select from mod_resource_version_details detail where detail.resource_id=$3 and detail.version_id=$4
            and case $5::text when 'icon_32' then detail.icon_small_file_id when 'icon_128' then detail.icon_file_id when 'render' then detail.render_file_id end=file.id)
        from oss_files file join mod_content_versions v on v.id=$4 join mods m on m.id=v.mod_id
        where file.public_id=$1 and file.status='active' and file.scan_status in ('clean','trusted_generated') and lower(trim(split_part(file.content_type,';',1)))='image/png' for share of file`,
		*filePublicID, actorID, resourceID, versionID, variant).Scan(&fileID, &source, &site, &owned, &retained)
	if err == nil && !retained {
		parsed, ok := parseModResourceUploadSource(source)
		if !ok || parsed.site != site || !strings.EqualFold(parsed.kind, kind) || parsed.variant != variant || (!owned && !trustedSnapshot) {
			return nil, errCatalogEditorReference
		}
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errCatalogEditorReference
	}
	if err != nil {
		return nil, err
	}
	return &fileID, nil
}

func normalizeStringList(values []string, maximum int) ([]string, error) {
	if len(values) > maximum {
		return nil, errCatalogEditorInvalid
	}
	seen := make(map[string]struct{}, len(values))
	result := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" || len(value) > 80 {
			return nil, errCatalogEditorInvalid
		}
		key := strings.ToLower(value)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		result = append(result, value)
	}
	return result, nil
}

func normalizeModContentSectionEdit(edit *modContentSectionEdit) error {
	edit.VersionPublicID = strings.ToLower(strings.TrimSpace(edit.VersionPublicID))
	edit.TemplatePublicID = strings.ToLower(strings.TrimSpace(edit.TemplatePublicID))
	edit.ParentPublicID = strings.ToLower(strings.TrimSpace(edit.ParentPublicID))
	edit.DisplayMode = strings.ToLower(strings.TrimSpace(edit.DisplayMode))
	edit.Reason = strings.TrimSpace(edit.Reason)
	if edit.VersionPublicID == "" || edit.TemplatePublicID == "" || edit.ParentPublicID != "" || len(edit.Resources) != 0 ||
		(edit.DisplayMode != "compact" && edit.DisplayMode != "large") || edit.Ordinal < 0 || len(edit.Reason) > 500 {
		return errCatalogEditorInvalid
	}
	defaultLocale, localizations, err := normalizeCatalogLocalizations(edit.DefaultLocale, edit.Localizations)
	if err != nil || defaultLocale == "" || (len(localizations) > 0 && requireCatalogCreateDefaultLocalization(defaultLocale, localizations) != nil) {
		return errCatalogEditorInvalid
	}
	edit.Localizations = localizations
	edit.DefaultLocale = defaultLocale
	return nil
}

func lockedModContentDisplayMode(templateCode, defaultMode, requestedMode string) string {
	if templateCode == "advancement" {
		return defaultMode
	}
	return requestedMode
}

func (s *Server) enforceModContentSectionDisplayMode(ctx context.Context, modID int64, edit *modContentSectionEdit) error {
	var templateCode, defaultMode string
	if err := s.db.QueryRow(ctx, `select code,default_display_mode from mod_content_templates
		where public_id=$1 and status='active' and (builtin or owner_mod_id=$2)`, edit.TemplatePublicID, modID).
		Scan(&templateCode, &defaultMode); err != nil {
		return err
	}
	edit.DisplayMode = lockedModContentDisplayMode(templateCode, defaultMode, edit.DisplayMode)
	return nil
}

func (s *Server) modContentVersions(w http.ResponseWriter, r *http.Request) {
	identity, ok := s.requireEditableMod(w, r)
	if !ok {
		return
	}
	if r.Method == http.MethodPost {
		var edit modContentVersionEdit
		if decodeJSON(r, &edit) != nil || edit.BaseRevisionID != nil || normalizeModContentVersionEdit(&edit) != nil {
			writeError(w, http.StatusUnprocessableEntity, "invalid mod content version")
			return
		}
		if err := s.validateModContentVersionSelection(r.Context(), identity.ID, edit); err != nil {
			if errors.Is(err, errCatalogEditorInvalid) {
				writeError(w, http.StatusUnprocessableEntity, "the selected Minecraft versions and loaders are not supported by this mod")
			} else {
				writeError(w, http.StatusInternalServerError, "failed to validate mod compatibility")
			}
			return
		}
		s.submitNewModContentVersion(w, r, identity, edit)
		return
	}
	includePending := canEditMod(currentClaims(r), identity) || claimsAllow(currentClaims(r), "content.review")
	rows, err := s.db.Query(r.Context(), `select public_id,label,minecraft_versions,loaders,mod_version,status,
		(select revision.public_id from content_revisions revision where revision.id=mod_content_versions.published_revision_id),
		created_at,updated_at from mod_content_versions where mod_id=$1 and ($2 or status='active')
		order by status='active' desc,updated_at desc,id desc`, identity.ID, includePending)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to read mod content versions")
		return
	}
	defer rows.Close()
	items := make([]map[string]any, 0)
	for rows.Next() {
		var publicID, label, modVersion, status string
		var minecraftVersions, loaders []string
		var publishedRevisionID *string
		var createdAt, updatedAt time.Time
		if err = rows.Scan(&publicID, &label, &minecraftVersions, &loaders, &modVersion, &status, &publishedRevisionID, &createdAt, &updatedAt); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to decode mod content versions")
			return
		}
		items = append(items, map[string]any{"publicId": publicID, "label": label, "minecraftVersions": minecraftVersions,
			"loaders": loaders, "modVersion": modVersion, "status": status,
			"publishedRevisionId": publishedRevisionID, "createdAt": createdAt, "updatedAt": updatedAt})
	}
	if err = finishRows(rows); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to read mod content versions")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (s *Server) requireEditableMod(w http.ResponseWriter, r *http.Request) (modIdentityRecord, bool) {
	var identity modIdentityRecord
	var err error
	if r.Method == http.MethodGet {
		identity, err = s.readableModIdentity(r.Context(), r.PathValue("siteId"), currentClaims(r), "content.review")
	} else {
		identity, err = s.modIdentity(r.Context(), r.PathValue("siteId"))
	}
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "mod not found")
		return identity, false
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to read mod")
		return identity, false
	}
	if !canEditMod(currentClaims(r), identity) && r.Method != http.MethodGet {
		writeError(w, http.StatusForbidden, "permission denied")
		return identity, false
	}
	if r.Method != http.MethodGet {
		var pending bool
		if err = s.db.QueryRow(r.Context(), `select exists(select 1 from change_requests
			where entity_type='mod' and entity_id=$1 and status='pending')`, identity.ID).Scan(&pending); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to inspect project review lock")
			return identity, false
		}
		if pending {
			writeError(w, http.StatusConflict, errReviewInProgress.Error())
			return identity, false
		}
	}
	return identity, true
}

func (s *Server) modContentTemplates(w http.ResponseWriter, r *http.Request) {
	identity, ok := s.requireEditableMod(w, r)
	if !ok {
		return
	}
	if r.Method == http.MethodPost {
		var edit modContentTemplateEdit
		if decodeJSON(r, &edit) != nil || edit.BaseRevisionID != nil || normalizeModContentTemplateEdit(&edit) != nil {
			writeError(w, http.StatusUnprocessableEntity, "invalid content template")
			return
		}
		s.submitNewModContentTemplate(w, r, identity, edit)
		return
	}
	rows, err := s.db.Query(r.Context(), `select template.public_id,template.code,template.builtin,template.i18n_key,template.default_locale,
		template.default_display_mode,template.definition,template.status,
		(select revision.public_id from content_revisions revision where revision.id=template.published_revision_id),
		coalesce((select jsonb_agg(jsonb_build_object('locale',localization.locale,'name',localization.name,'summary',localization.description,'contentMarkdown','') order by localization.locale)
		 from mod_content_template_localizations localization where localization.template_id=template.id),'[]'::jsonb)
		from mod_content_templates template where template.builtin or (template.owner_mod_id=$1 and template.status='active')
		order by template.builtin desc,template.code`, identity.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to read content templates")
		return
	}
	defer rows.Close()
	items := make([]map[string]any, 0)
	for rows.Next() {
		var publicID, code, i18nKey, defaultLocale, displayMode, status string
		var builtin bool
		var definition, localizations []byte
		var revisionID *string
		if err = rows.Scan(&publicID, &code, &builtin, &i18nKey, &defaultLocale, &displayMode, &definition, &status, &revisionID, &localizations); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to decode content templates")
			return
		}
		items = append(items, map[string]any{"publicId": publicID, "code": code, "builtin": builtin, "i18nKey": i18nKey, "defaultLocale": defaultLocale,
			"defaultDisplayMode": displayMode, "definition": json.RawMessage(definition), "status": status,
			"publishedRevisionId": revisionID, "localizations": json.RawMessage(localizations)})
	}
	if err = finishRows(rows); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to read content templates")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func writeModContentInputError(w http.ResponseWriter, err error, message string) {
	if errors.Is(err, pgx.ErrNoRows) || errors.Is(err, errCatalogEditorInvalid) || errors.Is(err, errCatalogEditorReference) {
		writeError(w, http.StatusUnprocessableEntity, message)
		return
	}
	writeError(w, http.StatusInternalServerError, "failed to read mod content")
}
