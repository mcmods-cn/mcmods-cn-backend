package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5"
)

func (s *Server) applyBackgroundTx(w http.ResponseWriter, r *http.Request, tx pgx.Tx, request shopUseRequest, userID int64) bool {
	file, resolveErr := resolveTrustedRasterOSSFilePublicID(r.Context(), tx, request.FileID, ossRasterBindingScope{UploaderID: userID})
	if resolveErr != nil {
		writeShopLookupError(w, resolveErr, true)
		return false
	}
	cfg, configErr := s.ossConfigFromSettingsStrictWithQueryer(r.Context(), tx)
	if configErr != nil {
		w.Header().Set("Retry-After", "15")
		writeAPIError(w, 503, OSSFailureState(configErr), "file operations temporarily unavailable", 0, nil)
		return false
	}
	backgroundURL := ossStoredObjectURL(cfg, file.ObjectKey)
	if _, err := tx.Exec(r.Context(), `update users set profile_background_file_id=$2,
			profile_background_url=$3,updated_at=now() where id=$1`, userID, file.ID, backgroundURL); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to update profile background")
		return false
	}
	return true
}
func applyHeatTx(w http.ResponseWriter, r *http.Request, tx pgx.Tx, request shopUseRequest, userID, itemID int64, itemType string, rawConfig []byte, effect map[string]any) bool {
	targetType := normalizeRatingTargetType(request.TargetType)
	if itemType == "server_heat_boost" && targetType != "minecraft_server" {
		writeError(w, http.StatusBadRequest, "server heat boosts can only target a Minecraft server")
		return false
	}
	if itemType == "project_heat_boost" && (targetType == "" || targetType == "minecraft_server") {
		writeError(w, http.StatusBadRequest, "project heat boosts cannot target a Minecraft server")
		return false
	}
	request.TargetID = strings.ToLower(strings.TrimSpace(request.TargetID))
	if !validCatalogPublicID(request.TargetID) {
		writeError(w, http.StatusBadRequest, "a collected project target is required")
		return false
	}
	target, resolveErr := resolveRateableTargetWithQueryer(r.Context(), tx, targetType, request.TargetID)
	if resolveErr != nil {
		writeShopLookupError(w, resolveErr, false)
		return false
	}
	routeID, internalID := target.RouteID, target.InternalID
	if allowed, lookupErr := canEditReviewTarget(r.Context(), tx, currentClaims(r), targetType, internalID, request.TargetID); lookupErr != nil {
		writeReviewLookupError(w, lookupErr)
		return false
	} else if !allowed {
		writeError(w, http.StatusForbidden, "only a project editor can apply a heat boost")
		return false
	}
	config, err := heatConfiguration(rawConfig)
	if err != nil {
		writeError(w, 500, "invalid stored promotion configuration")
		return false
	}
	sequenceNo, sequenceErr := nextHeatPromotionSequenceTx(r.Context(), tx, routeID)
	if sequenceErr != nil {
		writeError(w, http.StatusInternalServerError, "failed to reserve heat boost sequence")
		return false
	}
	effectivePower := effectivePromotionPower(config.Power, sequenceNo-1)
	promotionKind := "project"
	if itemType == "server_heat_boost" {
		promotionKind = "server"
	}
	if _, err := tx.Exec(r.Context(), `insert into content_heat_promotions(
			object_route_id,shop_item_id,applied_by,promotion_kind,base_power,effective_power,
			half_life_hours,sequence_no,expires_at
		) values($1,$2,$3,$4,$5,$6,$7,$8,now()+make_interval(hours=>$9))`,
		routeID, itemID, userID, promotionKind, config.Power, effectivePower,
		config.HalfLifeHours, sequenceNo, config.DurationHours); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to apply heat boost")
		return false
	}
	if _, err := tx.Exec(r.Context(), `select enqueue_content_stats_refresh($1,true,true)`, routeID); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to refresh project heat")
		return false
	}
	effect["sequence"] = sequenceNo
	effect["power"] = effectivePower
	return true
}

type heatConfig struct {
	Power         float64 `json:"power"`
	HalfLifeHours int     `json:"halfLifeHours"`
	DurationHours int     `json:"durationHours"`
}

func heatConfiguration(raw []byte) (heatConfig, error) {
	cfg := heatConfig{1, 72, 432}
	var fields map[string]json.RawMessage
	invalid := errors.New("invalid heat configuration")
	if json.Unmarshal(raw, &fields) != nil || fields == nil {
		return cfg, invalid
	}
	for name, value := range fields {
		if string(value) == "null" || (name != "power" && name != "halfLifeHours" && name != "durationHours") {
			return cfg, invalid
		}
	}
	if json.Unmarshal(raw, &cfg) != nil || cfg.Power <= 0 || cfg.Power > 100 || cfg.HalfLifeHours < 1 || cfg.HalfLifeHours > 8760 || cfg.DurationHours < 1 || cfg.DurationHours > 87600 {
		return cfg, invalid
	}
	return cfg, nil
}

func nextHeatPromotionSequenceTx(ctx context.Context, tx pgx.Tx, objectRouteID int64) (int64, error) {
	var sequence int64
	err := tx.QueryRow(ctx, `insert into content_heat_promotion_counters(object_route_id,last_sequence_no)
		values($1,1)
		on conflict(object_route_id) do update
		set last_sequence_no=content_heat_promotion_counters.last_sequence_no+1
		returning last_sequence_no`, objectRouteID).Scan(&sequence)
	return sequence, err
}

func effectivePromotionPower(basePower float64, previousUseCount int64) float64 {
	return basePower / (1 + float64(max(0, previousUseCount))*0.2)
}

func writeShopLookupError(w http.ResponseWriter, err error, background bool) {
	if errors.Is(err, pgx.ErrNoRows) || background && errors.Is(err, errOSSFileNotBindable) {
		if background {
			writeError(w, 400, "profile background file is required")
		} else {
			writeError(w, 404, "heat boost target was not found")
		}
		return
	}
	writeAPIError(w, 503, "SHOP_LOOKUP_UNAVAILABLE", "shop lookup temporarily unavailable", 5, nil)
}
