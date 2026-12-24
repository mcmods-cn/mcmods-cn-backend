package httpapi

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"strings"
)

func normalizeModContentVersionEdit(edit *modContentVersionEdit) error {
	edit.ModVersion = strings.TrimSpace(edit.ModVersion)
	edit.Reason = strings.TrimSpace(edit.Reason)
	if len(edit.ModVersion) > 160 || len(edit.Reason) > 500 {
		return errCatalogEditorInvalid
	}
	var err error
	if edit.MinecraftVersions, err = normalizeStringList(edit.MinecraftVersions, 100); err != nil || len(edit.MinecraftVersions) == 0 {
		return errCatalogEditorInvalid
	}
	if edit.Loaders, err = normalizeStringList(edit.Loaders, 30); err != nil || len(edit.Loaders) == 0 {
		return errCatalogEditorInvalid
	}
	edit.Label = strings.Join(edit.MinecraftVersions, ", ") + " / " + strings.Join(edit.Loaders, ", ")
	if len(edit.Label) > 160 {
		return errCatalogEditorInvalid
	}
	return nil
}

func modContentVersionSelectionSupported(edit modContentVersionEdit, compatibilities []modLoaderCompatibilityPayload) bool {
	allowed := make(map[string]map[string]struct{}, len(compatibilities))
	for _, compatibility := range compatibilities {
		loader := strings.ToLower(strings.TrimSpace(compatibility.Loader))
		if loader == "" {
			continue
		}
		if allowed[loader] == nil {
			allowed[loader] = make(map[string]struct{}, len(compatibility.Versions))
		}
		for _, version := range compatibility.Versions {
			allowed[loader][strings.ToLower(strings.TrimSpace(version))] = struct{}{}
		}
	}
	for _, loader := range edit.Loaders {
		versions := allowed[strings.ToLower(loader)]
		if len(versions) == 0 {
			return false
		}
		for _, version := range edit.MinecraftVersions {
			if _, ok := versions[strings.ToLower(version)]; !ok {
				return false
			}
		}
	}
	return true
}

func globalModContentCompatibilities(config minecraftVersionConfig) []modLoaderCompatibilityPayload {
	compatibilities := make([]modLoaderCompatibilityPayload, 0, len(config.Loaders))
	for _, loader := range config.Loaders {
		if code := strings.TrimSpace(loader.Code); code != "" {
			compatibilities = append(compatibilities, modLoaderCompatibilityPayload{Loader: code, Versions: append([]string{}, loader.Versions...)})
		}
	}
	return compatibilities
}

func (s *Server) validateModContentVersionSelection(ctx context.Context, modID int64, edit modContentVersionEdit) error {
	return validateVersionSelection(ctx, s.db, modID, edit)
}
func validateVersionSelection(ctx context.Context, db modContentQuerier, modID int64, edit modContentVersionEdit) error {
	rows, err := db.Query(ctx, `select loader,array_agg(minecraft_version order by minecraft_version desc)
		from mod_loader_compatibilities where mod_id=$1 group by loader order by loader`, modID)
	if err != nil {
		return err
	}
	defer rows.Close()
	compatibilities := make([]modLoaderCompatibilityPayload, 0)
	for rows.Next() {
		var compatibility modLoaderCompatibilityPayload
		if err = rows.Scan(&compatibility.Loader, &compatibility.Versions); err != nil {
			return err
		}
		compatibilities = append(compatibilities, compatibility)
	}
	if err = rows.Err(); err != nil {
		return err
	}
	if len(compatibilities) == 0 {
		versionConfig, loadErr := loadMinecraftVersionConfig(ctx, db)
		if loadErr != nil {
			return loadErr
		}
		compatibilities = globalModContentCompatibilities(versionConfig)
	}
	if !modContentVersionSelectionSupported(edit, compatibilities) {
		return errCatalogEditorInvalid
	}
	return nil
}

var modContentTemplateCodePattern = regexp.MustCompile(`^[a-z][a-z0-9_]{1,63}$`)

func (s *Server) modContentVersion(w http.ResponseWriter, r *http.Request) {
	identity, ok := s.requireEditableMod(w, r)
	if !ok {
		return
	}
	publicID := strings.ToLower(strings.TrimSpace(r.PathValue("versionId")))
	var status string
	var publishedRevisionID *int64
	if err := s.db.QueryRow(r.Context(), `select status,published_revision_id from mod_content_versions where mod_id=$1 and public_id=$2`, identity.ID, publicID).
		Scan(&status, &publishedRevisionID); err != nil {
		writeProjectReadError(w, err, "mod content version")
		return
	}
	if status != "active" {
		writeError(w, http.StatusConflict, "mod content version is not editable")
		return
	}
	if r.Method == http.MethodDelete {
		s.submitExistingModContentMutation(w, r, identity, modContentSnapshot{Kind: "version", Operation: "delete", ModID: identity.ID, ModSiteID: identity.SiteID, PublicID: publicID}, publishedRevisionID)
		return
	}
	var edit modContentVersionEdit
	if decodeJSON(r, &edit) != nil || normalizeModContentVersionEdit(&edit) != nil {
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
	requestedBaseRevisionID, baseErr := resolveRevisionPublicID(r.Context(), s.db, edit.BaseRevisionID)
	if baseErr != nil || !sameRevision(requestedBaseRevisionID, publishedRevisionID) {
		writeError(w, http.StatusConflict, "mod content version changed; reload the editor")
		return
	}
	s.submitExistingModContentMutation(w, r, identity, modContentSnapshot{Kind: "version", Operation: "edit", ModID: identity.ID, ModSiteID: identity.SiteID, PublicID: publicID, Version: &edit}, publishedRevisionID)
}

func (s *Server) submitNewModContentVersion(w http.ResponseWriter, r *http.Request, identity modIdentityRecord, edit modContentVersionEdit) {
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to start mod content revision")
		return
	}
	defer tx.Rollback(r.Context())
	var publicID string
	err = tx.QueryRow(r.Context(), `insert into mod_content_versions(mod_id,label,minecraft_versions,loaders,mod_version,status,created_by,updated_by)
		values($1,$2,$3,$4,$5,'pending',$6,$6) returning public_id`, identity.ID, edit.Label, edit.MinecraftVersions, edit.Loaders, edit.ModVersion, currentClaims(r).Subject).Scan(&publicID)
	if err != nil {
		writeError(w, http.StatusConflict, "failed to reserve mod content version")
		return
	}
	snapshot := modContentSnapshot{Kind: "version", Operation: "create", ModID: identity.ID, ModSiteID: identity.SiteID, PublicID: publicID, Version: &edit}
	result, err := s.createModContentRevisionTx(r, tx, identity, snapshot, nil)
	if err != nil {
		writeModContentSubmissionError(w, err)
		return
	}
	if tx.Commit(r.Context()) != nil {
		writeError(w, http.StatusInternalServerError, "failed to submit mod content version")
		return
	}
	writeJSON(w, http.StatusCreated, result)
}
