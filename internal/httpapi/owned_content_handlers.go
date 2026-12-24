package httpapi

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5"

	"mcmods-cn-backend/internal/security"
)

func canManageOwnedLocalization(kind string, ownerID int64, claims security.Claims) bool {
	switch kind {
	case "skin":
		return claims.Subject == ownerID || isSkinAdmin(claims)
	case "blueprint":
		return claims.Subject == ownerID || claimsAllow(claims, "admin.*")
	default:
		return false
	}
}

func (s *Server) ownedSkinContent(w http.ResponseWriter, r *http.Request) {
	publicID := normalizedSkinPublicID(r.PathValue("publicId"))
	claims := currentClaims(r)
	var ownerID int64
	err := s.db.QueryRow(r.Context(), `select owner_id from skin_assets where public_id=$1 and status='active'`, publicID).Scan(&ownerID)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "skin asset was not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load skin asset")
		return
	}
	if !canManageOwnedLocalization("skin", ownerID, claims) {
		writeError(w, http.StatusForbidden, "permission denied")
		return
	}
	r = r.WithContext(context.WithValue(r.Context(), ownedLocalizationRouteKey{}, "skin"))
	s.serveOwnedContent(w, r)
}

func (s *Server) ownedBlueprintContent(w http.ResponseWriter, r *http.Request) {
	publicID := strings.ToLower(strings.TrimSpace(r.PathValue("publicId")))
	claims := currentClaims(r)
	var ownerID int64
	err := s.db.QueryRow(r.Context(), `select owner_id from blueprints where public_id=$1 and status<>'deleted'`, publicID).Scan(&ownerID)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "blueprint was not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load blueprint")
		return
	}
	if !canManageOwnedLocalization("blueprint", ownerID, claims) {
		writeError(w, http.StatusForbidden, "permission denied")
		return
	}
	r = r.WithContext(context.WithValue(r.Context(), ownedLocalizationRouteKey{}, "blueprint"))
	s.serveOwnedContent(w, r)
}

func (s *Server) serveOwnedContent(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		s.catalogEntityContent(w, r)
	case http.MethodPut:
		s.updateCatalogEntityContent(w, r)
	default:
		w.Header().Set("Allow", "GET, HEAD, PUT")
		writeError(w, 405, "method not allowed")
	}
}
