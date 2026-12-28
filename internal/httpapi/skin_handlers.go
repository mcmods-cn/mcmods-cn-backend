package httpapi

import (
	"encoding/json"
	"errors"

	"net/http"
	"regexp"
	"strings"
	"time"
)

const (
	maxSkinRequestBodyBytes       int64 = 64 << 10
	defaultPlayerProfileLimit           = 5
	maximumPlayerProfileLimit           = 100
	defaultSkinAssetLimit               = 500
	maximumSkinAssetLimit               = 5000
	maximumSkinAssetCreatesPerDay       = 100
	maximumSkinWardrobeItems            = 5000
)

var minecraftProfileNamePattern = regexp.MustCompile(`^[A-Za-z0-9_]{3,16}$`)
var errSkinWardrobeLimit = errors.New("skin wardrobe item limit reached")
var errPrivateSkinProfileConflict = errors.New("private skin assets require private player profiles")

type skinAssetRecord struct {
	ID            int64
	PublicID      string
	OwnerID       int64
	OwnerPublicID string
	OwnerName     string
	BlobHash      string
	Kind          string
	Model         string
	Name          string
	Description   string
	Tags          []string
	Visibility    string
	ReviewStatus  string
	Status        string
	Downloads     int64
	Width         int
	Height        int
	SizeBytes     int64
	CreatedAt     time.Time
	UpdatedAt     time.Time
	InWardrobe    bool
}

type skinAssetCreateRequest struct {
	LibraryOnly   bool                      `json:"libraryOnly,omitempty"`
	FileID        string                    `json:"fileId"`
	Kind          string                    `json:"kind"`
	Model         string                    `json:"model"`
	Name          string                    `json:"name"`
	Description   string                    `json:"description"`
	Tags          []string                  `json:"tags"`
	Visibility    string                    `json:"visibility"`
	DefaultLocale string                    `json:"defaultLocale"`
	Localizations []catalogLocalizationEdit `json:"localizations"`
}

type skinAssetUpdateRequest struct {
	Model         *string                   `json:"model,omitempty"`
	Name          *string                   `json:"name,omitempty"`
	Description   *string                   `json:"description,omitempty"`
	Tags          *[]string                 `json:"tags,omitempty"`
	Visibility    *string                   `json:"visibility,omitempty"`
	Reason        string                    `json:"reason,omitempty"`
	DefaultLocale string                    `json:"defaultLocale,omitempty"`
	Localizations []catalogLocalizationEdit `json:"localizations,omitempty"`
}

type skinAssetContentSnapshot struct {
	PublicID             string                    `json:"publicId"`
	Model                string                    `json:"model"`
	Name                 string                    `json:"name"`
	Description          string                    `json:"description"`
	Tags                 []string                  `json:"tags"`
	Visibility           string                    `json:"visibility"`
	DefaultLocale        string                    `json:"defaultLocale,omitempty"`
	Localizations        []catalogLocalizationEdit `json:"localizations,omitempty"`
	ReplaceLocalizations bool                      `json:"replaceLocalizations,omitempty"`
}

type createdSkinAsset struct {
	AssetID  int64
	PublicID string
	Revision createdContentRevision
}

type skinOwnerResponse struct {
	ID       string `json:"id"`
	Username string `json:"username"`
}

type playerProfileResponse struct {
	PublicID   string                 `json:"publicId"`
	UUID       string                 `json:"uuid"`
	Name       string                 `json:"name"`
	Bio        string                 `json:"bio"`
	Visibility string                 `json:"visibility"`
	IsDefault  bool                   `json:"isDefault"`
	Status     string                 `json:"status"`
	Skin       *playerTextureResponse `json:"skin"`
	Cape       *playerTextureResponse `json:"cape"`
	Owner      skinOwnerResponse      `json:"owner"`
	CreatedAt  time.Time              `json:"createdAt"`
	UpdatedAt  time.Time              `json:"updatedAt"`
}

type playerTextureResponse struct {
	OwnerInternalID int64             `json:"-"`
	PublicID        string            `json:"publicId"`
	Kind            string            `json:"kind"`
	Model           string            `json:"model"`
	Name            string            `json:"name"`
	Description     string            `json:"description"`
	Tags            []string          `json:"tags"`
	Visibility      string            `json:"visibility"`
	ReviewStatus    string            `json:"reviewStatus"`
	TextureHash     string            `json:"textureHash"`
	TextureURL      string            `json:"textureUrl"`
	Owner           skinOwnerResponse `json:"owner"`
	Downloads       int64             `json:"downloads"`
	CanEdit         bool              `json:"canEdit"`
	CanUse          bool              `json:"canUse"`
	InWardrobe      bool              `json:"inWardrobe"`
	CreatedAt       time.Time         `json:"createdAt"`
	UpdatedAt       time.Time         `json:"updatedAt"`
}

type playerProfileCreateRequest struct {
	Name       string `json:"name"`
	Bio        string `json:"bio"`
	Visibility string `json:"visibility"`
	IsDefault  bool   `json:"isDefault"`
}

type playerProfileUpdateRequest struct {
	Name       *string `json:"name,omitempty"`
	Bio        *string `json:"bio,omitempty"`
	Visibility *string `json:"visibility,omitempty"`
	IsDefault  *bool   `json:"isDefault,omitempty"`
}

type playerTextureRequest struct {
	SkinPublicID json.RawMessage `json:"skinPublicId"`
	CapePublicID json.RawMessage `json:"capePublicId"`
}

type playerTextureUpdate struct {
	OwnerID       int64
	Kind          string
	AssetPublicID string
	AssetID       int64
	Model         string
	Visibility    string
}

type launcherCredentialRequest struct {
	Password string `json:"password"`
}

type skinRowScanner interface {
	Scan(dest ...any) error
}

func (s *Server) skinService(w http.ResponseWriter, r *http.Request) {
	claims := currentClaims(r)
	w.Header().Set("Cache-Control", "private, no-store")
	runtime, err := s.readYggdrasilRuntime(r.Context(), s.db)
	if err != nil {
		writeYggdrasilSettingsUnavailable(w)
		return
	}
	yggdrasilConfig, service := runtime.config, runtime.service
	serviceEnabled := service != nil && service.privateKey != nil && service.disabledReason == nil
	serverName := strings.TrimSpace(yggdrasilConfig.ServerName)
	if serverName == "" {
		serverName = "Mcmods-cn"
	}
	apiRoot := strings.TrimSpace(yggdrasilConfig.PublicBaseURL)
	if apiRoot != "" {
		apiRoot = strings.TrimRight(apiRoot, "/") + "/"
	}
	textureBaseURL := strings.TrimSpace(yggdrasilConfig.TextureBaseURL)
	if textureBaseURL != "" {
		textureBaseURL = strings.TrimRight(textureBaseURL, "/") + "/"
	}
	if !serviceEnabled {
		apiRoot = ""
		textureBaseURL = ""
	}
	launcherEnabled := false
	accountUUID := ""
	profileCount := int64(0)
	assetCount := int64(0)
	var recent int64
	var wardrobeCount int
	if claims.Subject > 0 {
		err = s.db.QueryRow(r.Context(), `select coalesce(a.enabled,false),coalesce(a.account_uuid::text,''),
 (select count(*) from player_profiles where user_id=$1 and status='active'),
 (select count(*) from skin_assets where owner_id=$1 and status='active'),
 (select count(*) from skin_wardrobe where user_id=$1),
 (select count(*) from skin_assets where owner_id=$1 and created_at>=now()-interval '24 hours')
 from (values(1)) u(n) left join yggdrasil_accounts a on a.user_id=$1`, claims.Subject).Scan(&launcherEnabled, &accountUUID, &profileCount, &assetCount, &wardrobeCount, &recent)
		if err != nil {
			writeError(w, 503, "skin usage unavailable")
			return
		}
		_, claims.PermissionRules, err = s.resolveUserRootPermissions(r.Context(), claims.Subject)
		if err != nil {
			writeError(w, 503, "launcher permissions unavailable")
			return
		}
		launcherEnabled = launcherEnabled && launcherRulesAllow(claims.PermissionRules)
	}
	assetLimit := skinAssetLimit(claims.PermissionRules)
	storage, storageErr := s.ossConfigFromSettingsStrictWithQueryer(r.Context(), s.db)
	available := serviceEnabled && claims.Subject > 0 && claimsAllow(claims, "skin.library.upload") && !claimsExplicitlyAllow(claims, "account.banned") &&
		storageErr == nil && storage.Enabled && assetCount < int64(assetLimit) && recent < maximumSkinAssetCreatesPerDay
	writeJSON(w, http.StatusOK, map[string]any{
		"enabled":              serviceEnabled,
		"name":                 serverName,
		"yggdrasilApiRoot":     apiRoot,
		"textureBaseUrl":       textureBaseURL,
		"textureUploadEnabled": available, "textureUploadSupported": true,
		"registrationEnabled": true,
		"textureKinds":        []string{"skin", "cape"},
		"skinModels":          []string{"default", "slim"},
		"maxUploadBytes":      maxMinecraftTextureUploadBytes,
		"maxPixels":           maxMinecraftTexturePixels,
		"profileNamePattern":  minecraftProfileNamePattern.String(),
		"profileLimit":        playerProfileLimit(claims.PermissionRules),
		"profileCount":        profileCount,
		"wardrobeCount":       wardrobeCount, "wardrobeLimit": maximumSkinWardrobeItems,
		"assetLimit": assetLimit,
		"assetCount": assetCount,
		"launcher":   map[string]any{"enabled": launcherEnabled, "accountUuid": accountUUID},
	})
}

func (s *Server) skins(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		s.listPublicSkins(w, r)
	case http.MethodPost:
		s.createSkin(w, r)
	default:
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func (s *Server) listPublicSkins(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	request, err := parseSkinCatalogPageRequest(r.URL.Query())
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	pageSQL, arguments := skinCatalogPageSQL(request)
	rows, err := s.db.Query(r.Context(), pageSQL, arguments...)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load skin library")
		return
	}
	pageRows := make([]skinCatalogPageRow, 0, request.Limit+1)
	for rows.Next() {
		var row skinCatalogPageRow
		if err = rows.Scan(&row.AssetID, &row.SortName, &row.CreatedAt, &row.UpdatedAt,
			&row.Heat, &row.Downloads, &row.Favorites, &row.Rating, &row.RatingCount,
			&row.Views, &row.Comments); err != nil {
			rows.Close()
			writeError(w, http.StatusInternalServerError, "failed to read skin library")
			return
		}
		pageRows = append(pageRows, row)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		writeError(w, http.StatusInternalServerError, "failed to read skin library")
		return
	}
	rows.Close()
	hasMore := len(pageRows) > request.Limit
	if hasMore {
		pageRows = pageRows[:request.Limit]
	}
	assetIDs := make([]int64, len(pageRows))
	for index, row := range pageRows {
		assetIDs[index] = row.AssetID
	}
	claims := currentClaims(r)
	viewerID := claims.Subject
	recordsByID := make(map[int64]skinAssetRecord, len(assetIDs))
	if len(assetIDs) != 0 {
		rows, err = s.db.Query(r.Context(), skinAssetSelectSQL+`
			where asset.id=any($2::bigint[]) and asset.status='active'
				and asset.review_status='approved' and asset.visibility='public'`, viewerID, assetIDs)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to load skin library")
			return
		}
		for rows.Next() {
			record, scanErr := scanSkinAsset(rows)
			if scanErr != nil {
				rows.Close()
				writeError(w, http.StatusInternalServerError, "failed to read skin library")
				return
			}
			recordsByID[record.ID] = record
		}
		if err = rows.Err(); err != nil {
			rows.Close()
			writeError(w, http.StatusInternalServerError, "failed to read skin library")
			return
		}
		rows.Close()
	}
	items := make([]map[string]any, 0, len(pageRows))
	for _, row := range pageRows {
		if record, exists := recordsByID[row.AssetID]; exists {
			items = append(items, skinAssetJSON(record, claims))
		}
	}
	nextCursor := ""
	if hasMore && len(pageRows) != 0 {
		nextCursor = skinCatalogNextCursor(request, pageRows[len(pageRows)-1])
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"items": items, "limit": request.Limit, "hasMore": hasMore, "nextCursor": nextCursor,
	})
}
