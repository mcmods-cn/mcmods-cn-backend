package httpapi

import (
	"encoding/json"
	"net/http"
	"strings"
)

func validateModContentTemplateDefinition(definition map[string]any) error {
	encoded, err := json.Marshal(definition)
	if err != nil || len(encoded) > 512*1024 || catalogJSONDepth(definition, 0) > 20 {
		return errCatalogEditorInvalid
	}
	var schema modContentTemplateDefinition
	if err = json.Unmarshal(encoded, &schema); err != nil {
		return errCatalogEditorInvalid
	}
	if len(schema.ResourceKinds) == 0 || len(schema.ResourceKinds) > 64 {
		return errCatalogEditorInvalid
	}
	seenResourceKinds := make(map[string]struct{}, len(schema.ResourceKinds))
	for _, kindCode := range schema.ResourceKinds {
		kindCode = strings.ToLower(strings.TrimSpace(kindCode))
		if !validModContentReferenceKind(kindCode) {
			return errCatalogEditorInvalid
		}
		if _, exists := seenResourceKinds[kindCode]; exists {
			return errCatalogEditorInvalid
		}
		seenResourceKinds[kindCode] = struct{}{}
	}
	seenTypes := make(map[string]struct{}, len(schema.EntryTypes))
	for _, entryType := range schema.EntryTypes {
		code := strings.ToLower(strings.TrimSpace(entryType.Code))
		if !modContentTemplateCodePattern.MatchString(code) {
			return errCatalogEditorInvalid
		}
		if _, exists := seenTypes[code]; exists {
			return errCatalogEditorInvalid
		}
		seenTypes[code] = struct{}{}
		if len(entryType.Names) == 0 || !validModContentSchemaNames(entryType.Names) || len(entryType.KindCodes) > 64 {
			return errCatalogEditorInvalid
		}
		seenKinds := make(map[string]struct{}, len(entryType.KindCodes))
		for _, kindCode := range entryType.KindCodes {
			kindCode = strings.ToLower(strings.TrimSpace(kindCode))
			if !validModContentReferenceKind(kindCode) {
				return errCatalogEditorInvalid
			}
			if _, exists := seenKinds[kindCode]; exists {
				return errCatalogEditorInvalid
			}
			seenKinds[kindCode] = struct{}{}
		}
		seenGroups := make(map[string]struct{}, len(entryType.Groups))
		seenFields := make(map[string]struct{})
		for _, group := range entryType.Groups {
			groupCode := strings.ToLower(strings.TrimSpace(group.Code))
			if !modContentTemplateCodePattern.MatchString(groupCode) {
				return errCatalogEditorInvalid
			}
			if _, exists := seenGroups[groupCode]; exists {
				return errCatalogEditorInvalid
			}
			seenGroups[groupCode] = struct{}{}
			if len(group.Names) == 0 || !validModContentSchemaNames(group.Names) || !validModContentSchemaNames(group.Descriptions) {
				return errCatalogEditorInvalid
			}
			for _, field := range group.Fields {
				fieldCode := strings.TrimSpace(field.Code)
				if fieldCode == "" || len(fieldCode) > 64 || !catalogStringIn(field.Type, "number", "range", "text", "boolean", "list", "reference", "reference-list", "json") ||
					len(field.Paths) == 0 || len(field.Paths) > 8 {
					return errCatalogEditorInvalid
				}
				if len(field.Names) == 0 || !validModContentSchemaNames(field.Names) || !validModContentFieldFormat(field) {
					return errCatalogEditorInvalid
				}
				if _, exists := seenFields[fieldCode]; exists {
					return errCatalogEditorInvalid
				}
				seenFields[fieldCode] = struct{}{}
				if (field.Type == "reference" || field.Type == "reference-list") && !validModContentReferenceKind(field.ReferenceKind) {
					return errCatalogEditorInvalid
				}
				if field.ReferenceRegistry != "" && (field.ReferenceKind != "tag" || len(field.ReferenceRegistry) > 128) {
					return errCatalogEditorInvalid
				}
				for _, path := range field.Paths {
					if len(path) == 0 || len(path) > 8 {
						return errCatalogEditorInvalid
					}
					for _, segment := range path {
						if strings.TrimSpace(segment) == "" || len(segment) > 80 {
							return errCatalogEditorInvalid
						}
					}
				}
			}
		}
	}
	return nil
}

func validModContentSchemaNames(names map[string]string) bool {
	if len(names) > 32 {
		return false
	}
	for locale, value := range names {
		if strings.TrimSpace(locale) == "" || len(locale) > 32 || len([]rune(strings.TrimSpace(value))) > 160 {
			return false
		}
	}
	return true
}

func validModContentFieldFormat(field modContentEntryTypeField) bool {
	format := strings.ToLower(strings.TrimSpace(field.Format))
	if format == "" {
		return true
	}
	switch field.Type {
	case "number":
		return catalogStringIn(format, "integer", "float", "health", "armor")
	case "range":
		return format == "range"
	case "text":
		return format == "text"
	case "boolean":
		return format == "boolean"
	case "list":
		return format == "text-list"
	case "reference", "reference-list":
		return catalogStringIn(format, "resource", "entity", "tag", "enchantment", "item")
	case "json":
		return format == "json"
	default:
		return false
	}
}

func validModContentReferenceKind(value string) bool {
	value = strings.ToLower(strings.TrimSpace(value))
	if value == "tag" || value == "enchantment" {
		return true
	}
	if len(value) < 3 || len(value) > 128 {
		return false
	}
	for _, character := range value {
		if (character >= 'a' && character <= 'z') || (character >= '0' && character <= '9') || character == '.' || character == '_' || character == '-' {
			continue
		}
		return false
	}
	return true
}

func normalizeModContentTemplateEdit(edit *modContentTemplateEdit) error {
	edit.Code = strings.ToLower(strings.TrimSpace(edit.Code))
	edit.DefaultDisplayMode = strings.ToLower(strings.TrimSpace(edit.DefaultDisplayMode))
	edit.Reason = strings.TrimSpace(edit.Reason)
	if !modContentTemplateCodePattern.MatchString(edit.Code) || (edit.DefaultDisplayMode != "compact" && edit.DefaultDisplayMode != "large") || len(edit.Reason) > 500 {
		return errCatalogEditorInvalid
	}
	if edit.Definition == nil {
		edit.Definition = map[string]any{}
	}
	if err := validateModContentTemplateDefinition(edit.Definition); err != nil {
		return err
	}
	defaultLocale, localizations, err := normalizeCatalogLocalizations(edit.DefaultLocale, edit.Localizations)
	if err != nil || len(localizations) == 0 || defaultLocale == "" || requireCatalogCreateDefaultLocalization(defaultLocale, localizations) != nil {
		return errCatalogEditorInvalid
	}
	edit.Localizations = localizations
	edit.DefaultLocale = defaultLocale
	return nil
}

func (s *Server) submitNewModContentTemplate(w http.ResponseWriter, r *http.Request, identity modIdentityRecord, edit modContentTemplateEdit) {
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to start template revision")
		return
	}
	defer tx.Rollback(r.Context())
	definition, _ := json.Marshal(edit.Definition)
	var publicID string
	err = tx.QueryRow(r.Context(), `insert into mod_content_templates(owner_mod_id,code,builtin,default_locale,default_display_mode,definition,status,created_by)
		values($1,$2,false,$3,$4,$5::jsonb,'pending',$6) returning public_id`, identity.ID, edit.Code, edit.DefaultLocale, edit.DefaultDisplayMode, string(definition), currentClaims(r).Subject).Scan(&publicID)
	if err != nil {
		writeError(w, http.StatusConflict, "content template code already exists")
		return
	}
	snapshot := modContentSnapshot{Kind: "template", Operation: "create", ModID: identity.ID, ModSiteID: identity.SiteID, PublicID: publicID, Template: &edit}
	result, err := s.createModContentRevisionTx(r, tx, identity, snapshot, nil)
	if err != nil {
		writeModContentSubmissionError(w, err)
		return
	}
	if tx.Commit(r.Context()) != nil {
		writeError(w, http.StatusInternalServerError, "failed to submit content template")
		return
	}
	writeJSON(w, http.StatusCreated, result)
}

func (s *Server) modContentTemplate(w http.ResponseWriter, r *http.Request) {
	identity, ok := s.requireEditableMod(w, r)
	if !ok {
		return
	}
	publicID := strings.ToLower(strings.TrimSpace(r.PathValue("templateId")))
	var builtin bool
	var status string
	var publishedRevisionID *int64
	if err := s.db.QueryRow(r.Context(), `select builtin,status,published_revision_id from mod_content_templates
		where public_id=$1 and owner_mod_id=$2`, publicID, identity.ID).Scan(&builtin, &status, &publishedRevisionID); err != nil {
		writeProjectReadError(w, err, "custom content template")
		return
	}
	if builtin || status != "active" {
		writeError(w, http.StatusConflict, "content template is not editable")
		return
	}
	if r.Method == http.MethodDelete {
		s.submitExistingModContentMutation(w, r, identity, modContentSnapshot{Kind: "template", Operation: "delete", ModID: identity.ID, ModSiteID: identity.SiteID, PublicID: publicID}, publishedRevisionID)
		return
	}
	var edit modContentTemplateEdit
	if decodeJSON(r, &edit) != nil || normalizeModContentTemplateEdit(&edit) != nil {
		writeError(w, http.StatusUnprocessableEntity, "invalid content template")
		return
	}
	requestedBaseRevisionID, baseErr := resolveRevisionPublicID(r.Context(), s.db, edit.BaseRevisionID)
	if baseErr != nil || !sameRevision(requestedBaseRevisionID, publishedRevisionID) {
		writeError(w, http.StatusConflict, "content template changed; reload the editor")
		return
	}
	s.submitExistingModContentMutation(w, r, identity, modContentSnapshot{Kind: "template", Operation: "edit", ModID: identity.ID, ModSiteID: identity.SiteID, PublicID: publicID, Template: &edit}, publishedRevisionID)
}
