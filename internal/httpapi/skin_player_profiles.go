package httpapi

import (
	"context"
	"errors"
	"github.com/jackc/pgx/v5"
	"net/http"
)

func authorizeProfileChange(w http.ResponseWriter, r *http.Request, tx pgx.Tx, ownerID int64) bool {
	claims, ok := requireCurrentWritePermission(w, r, tx, "skin.profile.write")
	if !ok {
		return false
	}
	if claims.Subject != ownerID {
		writeError(w, 403, "permission denied")
		return false
	}
	return true
}

// The account lock serializes changes to the single default. Keep it when
// clearing the flag on the sole remaining active profile.
func replaceDefaultProfile(ctx context.Context, tx pgx.Tx, ownerID, profileID int64) (bool, error) {
	var id int64
	err := tx.QueryRow(ctx, `select id from player_profiles where user_id=$1 and id<>$2 and status='active' order by created_at,id limit 1 for update`, ownerID, profileID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if _, err = tx.Exec(ctx, `update player_profiles set is_default=false,updated_at=now() where id=$1 and is_default`, profileID); err != nil {
		return false, err
	}
	_, err = tx.Exec(ctx, `update player_profiles set is_default=true,updated_at=now() where id=$1`, id)
	return err == nil, err
}
func (s *Server) myPlayerProfiles(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		s.listMyPlayerProfiles(w, r)
	case http.MethodPost:
		s.createPlayerProfile(w, r)
	default:
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func (s *Server) listMyPlayerProfiles(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	claims := currentClaims(r)
	if claims.Subject <= 0 {
		writeError(w, http.StatusUnauthorized, "authentication required")
		return
	}
	profiles, err := s.loadPlayerProfiles(r.Context(), claims.Subject, claims, true)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load player profiles")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": profiles, "limit": playerProfileLimit(claims.PermissionRules)})
}

func (s *Server) createPlayerProfile(w http.ResponseWriter, r *http.Request) {
	claims := currentClaims(r)
	if claims.Subject <= 0 {
		writeError(w, http.StatusUnauthorized, "authentication required")
		return
	}
	var request playerProfileCreateRequest
	if !decodeSkinJSON(w, r, &request) {
		return
	}
	if err := normalizePlayerProfileCreate(&request); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	profileUUID, err := newMinecraftUUID()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to generate player UUID")
		return
	}
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to create player profile")
		return
	}
	defer tx.Rollback(r.Context())
	if !lockSkinAccount(w, r, tx, claims.Subject) {
		return
	}
	claims, ok := requireCurrentWritePermission(w, r, tx, "skin.profile.create")
	if !ok {
		return
	}
	var count int
	if err = tx.QueryRow(r.Context(), `select count(*) from player_profiles where user_id=$1 and status='active'`, claims.Subject).Scan(&count); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to inspect player profile limit")
		return
	}
	if count >= playerProfileLimit(claims.PermissionRules) {
		writeError(w, http.StatusForbidden, "player profile limit reached")
		return
	}
	request.IsDefault = request.IsDefault || count == 0
	if request.IsDefault {
		if _, err = tx.Exec(r.Context(), `update player_profiles set is_default=false,updated_at=now() where user_id=$1 and status='active'`, claims.Subject); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to update default player profile")
			return
		}
	}
	var publicID string
	err = tx.QueryRow(r.Context(), `insert into player_profiles(user_id,uuid,name,bio,visibility,is_default)
		values($1,$2::uuid,$3,$4,$5,$6) returning public_id`, claims.Subject, profileUUID, request.Name,
		request.Bio, request.Visibility, request.IsDefault).Scan(&publicID)
	if isUniqueViolation(err) {
		writeError(w, http.StatusConflict, "player name is already in use")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to create player profile")
		return
	}
	if _, err = ensureYggdrasilAccountTx(r.Context(), tx, claims.Subject); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to create launcher account identity")
		return
	}
	if err = enqueueRequestActivityTx(r, tx); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to persist skin library activity")
		return
	}
	profile, err := loadPlayerProfileByPublicIDForViewer(r.Context(), tx, publicID, claims.Subject)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load created player profile")
		return
	}
	if err = tx.Commit(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to create player profile")
		return
	}
	writeJSON(w, http.StatusCreated, profile)
}

func (s *Server) myPlayerProfile(w http.ResponseWriter, r *http.Request) {
	publicID := normalizedSkinPublicID(r.PathValue("publicId"))
	if publicID == "" {
		writeError(w, http.StatusNotFound, "player profile was not found")
		return
	}
	switch r.Method {
	case http.MethodPut:
		s.updatePlayerProfile(w, r, publicID)
	case http.MethodDelete:
		s.deletePlayerProfile(w, r, publicID)
	default:
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func (s *Server) updatePlayerProfile(w http.ResponseWriter, r *http.Request, publicID string) {
	claims := currentClaims(r)
	var request playerProfileUpdateRequest
	if !decodeSkinJSON(w, r, &request) {
		return
	}
	if err := normalizePlayerProfileUpdate(&request); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to update player profile")
		return
	}
	defer tx.Rollback(r.Context())
	if !lockSkinAccount(w, r, tx, claims.Subject) {
		return
	}
	var profileID, ownerID int64
	var name, bio, visibility, status string
	var isDefault bool
	err = tx.QueryRow(r.Context(), `select id,user_id,name,bio,visibility,is_default,status from player_profiles
		where public_id=$1 for update`, publicID).Scan(&profileID, &ownerID, &name, &bio, &visibility, &isDefault, &status)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "player profile was not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load player profile")
		return
	}
	if status != "active" {
		writeError(w, http.StatusNotFound, "player profile was not found")
		return
	}
	if !authorizeProfileChange(w, r, tx, ownerID) {
		return
	}
	oldName := name
	if request.Name != nil {
		name = *request.Name
	}
	if request.Bio != nil {
		bio = *request.Bio
	}
	if request.Visibility != nil {
		visibility = *request.Visibility
	}
	if request.Visibility != nil && visibility != "private" {
		var hasPrivateTexture bool
		if err = tx.QueryRow(r.Context(), `select exists(select 1 from player_profile_textures texture
			join skin_assets asset on asset.id=texture.asset_id
			where texture.profile_id=$1 and asset.status='active' and asset.visibility='private')`, profileID).
			Scan(&hasPrivateTexture); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to validate player texture visibility")
			return
		}
		if hasPrivateTexture {
			writeError(w, http.StatusConflict, errPrivateSkinProfileConflict.Error())
			return
		}
	}
	if request.IsDefault != nil && *request.IsDefault {
		if _, err = tx.Exec(r.Context(), `update player_profiles set is_default=false,updated_at=now()
			where user_id=$1 and id<>$2 and status='active'`, ownerID, profileID); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to update default player profile")
			return
		}
		isDefault = true
	} else if request.IsDefault != nil && !*request.IsDefault && isDefault {
		changed, e := replaceDefaultProfile(r.Context(), tx, ownerID, profileID)
		if e != nil {
			writeError(w, 500, "failed to update default player profile")
			return
		}
		isDefault = !changed
	}
	_, err = tx.Exec(r.Context(), `update player_profiles set name=$2,bio=$3,visibility=$4,is_default=$5,updated_at=now()
		where id=$1`, profileID, name, bio, visibility, isDefault)
	if isUniqueViolation(err) {
		writeError(w, http.StatusConflict, "player name is already in use")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to update player profile")
		return
	}
	if name != oldName {
		if _, err = tx.Exec(r.Context(), `insert into player_profile_name_history(profile_id,old_name,new_name) values($1,$2,$3)`, profileID, oldName, name); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to record player name history")
			return
		}
		if _, err = tx.Exec(r.Context(), `update yggdrasil_tokens set status='stale' where player_profile_id=$1 and status='active'`, profileID); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to invalidate renamed player sessions")
			return
		}
	}
	if err = enqueueRequestActivityTx(r, tx); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to persist skin library activity")
		return
	}
	profile, err := loadPlayerProfileByPublicIDForViewer(r.Context(), tx, publicID, claims.Subject)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load updated player profile")
		return
	}
	if err = tx.Commit(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to update player profile")
		return
	}
	writeJSON(w, http.StatusOK, profile)
}

func (s *Server) deletePlayerProfile(w http.ResponseWriter, r *http.Request, publicID string) {
	claims := currentClaims(r)
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to delete player profile")
		return
	}
	defer tx.Rollback(r.Context())
	if !lockSkinAccount(w, r, tx, claims.Subject) {
		return
	}
	var profileID, ownerID int64
	var isDefault bool
	var status string
	err = tx.QueryRow(r.Context(), `select id,user_id,is_default,status from player_profiles where public_id=$1 for update`, publicID).
		Scan(&profileID, &ownerID, &isDefault, &status)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "player profile was not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load player profile")
		return
	}
	if status != "active" {
		writeError(w, http.StatusNotFound, "player profile was not found")
		return
	}
	if !authorizeProfileChange(w, r, tx, ownerID) {
		return
	}
	if _, err = tx.Exec(r.Context(), `delete from player_profile_textures where profile_id=$1`, profileID); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to clear player textures")
		return
	}
	if _, err = tx.Exec(r.Context(), `delete from yggdrasil_join_sessions where player_profile_id=$1`, profileID); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to clear player joins")
		return
	}
	if _, err = tx.Exec(r.Context(), `update yggdrasil_tokens set status='revoked',revoked_at=now()
		where player_profile_id=$1 and status<>'revoked'`, profileID); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to revoke player sessions")
		return
	}
	if _, err = tx.Exec(r.Context(), `update player_profiles set status='deleted',is_default=false,updated_at=now() where id=$1`, profileID); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to delete player profile")
		return
	}
	if isDefault {
		if _, err = replaceDefaultProfile(r.Context(), tx, ownerID, profileID); err != nil {
			writeError(w, 500, "failed to update default player profile")
			return
		}
	}
	if err = enqueueRequestActivityTx(r, tx); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to persist skin library activity")
		return
	}
	if err = tx.Commit(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to delete player profile")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"deleted": true})
}
