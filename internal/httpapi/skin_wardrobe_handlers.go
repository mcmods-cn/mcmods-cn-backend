package httpapi

import (
	"errors"
	"github.com/jackc/pgx/v5"
	"net/http"
)

func (s *Server) skinWardrobe(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	claims := currentClaims(r)
	userID := claims.Subject
	if userID <= 0 {
		writeError(w, http.StatusUnauthorized, "authentication required")
		return
	}
	request, err := parseSkinWardrobePageRequest(r.URL.Query(), userID)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	pageSQL, arguments := skinWardrobePageSQL(request)
	rows, err := s.db.Query(r.Context(), pageSQL, arguments...)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load wardrobe")
		return
	}
	pageRows := make([]skinWardrobePageRow, 0, request.Limit+1)
	for rows.Next() {
		row, scanErr := scanSkinWardrobePageRow(rows)
		if scanErr != nil {
			rows.Close()
			writeError(w, http.StatusInternalServerError, "failed to read wardrobe")
			return
		}
		pageRows = append(pageRows, row)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		writeError(w, http.StatusInternalServerError, "failed to read wardrobe")
		return
	}
	rows.Close()
	hasMore := len(pageRows) > request.Limit
	if hasMore {
		pageRows = pageRows[:request.Limit]
	}
	items := make([]map[string]any, 0, len(pageRows))
	for _, row := range pageRows {
		items = append(items, skinAssetJSON(row.Asset, claims))
	}
	var total int64
	countSQL, countArguments := skinWardrobeCountSQL(request)
	if err = s.db.QueryRow(r.Context(), countSQL, countArguments...).Scan(&total); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to count wardrobe")
		return
	}
	nextCursor := ""
	if hasMore && len(pageRows) != 0 {
		nextCursor = skinWardrobeNextCursor(request, pageRows[len(pageRows)-1])
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"items": items, "total": total, "limit": request.Limit,
		"hasMore": hasMore, "nextCursor": nextCursor,
	})
}

func (s *Server) skinWardrobeItem(w http.ResponseWriter, r *http.Request) {
	userID := currentClaims(r).Subject
	if userID <= 0 {
		writeError(w, http.StatusUnauthorized, "authentication required")
		return
	}
	publicID := normalizedSkinPublicID(r.PathValue("publicId"))
	if publicID == "" {
		writeError(w, http.StatusNotFound, "skin asset was not found")
		return
	}
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to update wardrobe")
		return
	}
	defer tx.Rollback(r.Context())
	if !lockSkinAccount(w, r, tx, userID) {
		return
	}
	var assetID, ownerID int64
	var visibility, reviewStatus, status string
	err = tx.QueryRow(r.Context(), `select id,owner_id,visibility,review_status,status from skin_assets where public_id=$1 for update`, publicID).
		Scan(&assetID, &ownerID, &visibility, &reviewStatus, &status)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "skin asset was not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load skin asset")
		return
	}
	if _, ok := requireCurrentWriteActor(w, r, tx); !ok {
		return
	}
	if status != "active" || (ownerID != userID && (reviewStatus != "approved" || visibility == "private")) {
		writeError(w, http.StatusNotFound, "skin asset was not found")
		return
	}
	switch r.Method {
	case http.MethodPut:
		_, err = addSkinToWardrobeTx(r.Context(), tx, userID, assetID, ownerID)
		if errors.Is(err, errSkinWardrobeLimit) {
			writeError(w, http.StatusForbidden, errSkinWardrobeLimit.Error())
			return
		}
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to add wardrobe item")
			return
		}
	case http.MethodDelete:
		var equipped bool
		if err = tx.QueryRow(r.Context(), `select exists(select 1 from player_profile_textures texture
			join player_profiles profile on profile.id=texture.profile_id
			where texture.asset_id=$1 and profile.user_id=$2 and profile.status='active')`, assetID, userID).Scan(&equipped); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to inspect equipped wardrobe item")
			return
		}
		if equipped {
			writeError(w, http.StatusConflict, "skin asset is equipped by one of your player profiles")
			return
		}
		_, err = tx.Exec(r.Context(), `delete from skin_wardrobe where user_id=$1 and asset_id=$2`, userID, assetID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to remove wardrobe item")
			return
		}
	default:
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if err = enqueueRequestActivityTx(r, tx); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to persist skin library activity")
		return
	}
	if err = tx.Commit(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to update wardrobe")
		return
	}
	if r.Method == http.MethodPut {
		writeJSON(w, http.StatusOK, map[string]bool{"added": true})
	} else {
		writeJSON(w, http.StatusOK, map[string]bool{"removed": true})
	}
}
