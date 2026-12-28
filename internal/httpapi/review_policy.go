package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/jackc/pgx/v5"
	"log/slog"
	"net/http"
	"reflect"
	"strings"
)

const reviewConfigSettingKey = "review.config"

type reviewConfig struct {
	BlueprintCreate         bool `json:"blueprintCreate"`
	BlueprintEdit           bool `json:"blueprintEdit"`
	ServerCreate            bool `json:"serverCreate"`
	ModCreate               bool `json:"modCreate"`
	ModEdit                 bool `json:"modEdit"`
	ModpackCreate           bool `json:"modpackCreate"`
	ModpackEdit             bool `json:"modpackEdit"`
	PluginCreate            bool `json:"pluginCreate"`
	PluginEdit              bool `json:"pluginEdit"`
	MapCreate               bool `json:"mapCreate"`
	MapEdit                 bool `json:"mapEdit"`
	ResourcePackCreate      bool `json:"resourcePackCreate"`
	ResourcePackEdit        bool `json:"resourcePackEdit"`
	ShaderPackCreate        bool `json:"shaderPackCreate"`
	ShaderPackEdit          bool `json:"shaderPackEdit"`
	DatapackCreate          bool `json:"datapackCreate"`
	DatapackEdit            bool `json:"datapackEdit"`
	AddonCreate             bool `json:"addonCreate"`
	AddonEdit               bool `json:"addonEdit"`
	AuthorCreate            bool `json:"authorCreate"`
	AuthorEdit              bool `json:"authorEdit"`
	TeamCreate              bool `json:"teamCreate"`
	TeamEdit                bool `json:"teamEdit"`
	CatalogCreate           bool `json:"catalogCreate"`
	CatalogEdit             bool `json:"catalogEdit"`
	CatalogDelete           bool `json:"catalogDelete"`
	ModContentSectionCreate bool `json:"modContentSectionCreate"`
	AITranslation           bool `json:"aiTranslation"`
	TutorialCreate          bool `json:"tutorialCreate"`
	TutorialEdit            bool `json:"tutorialEdit"`
	IssueCreate             bool `json:"issueCreate"`
	IssueEdit               bool `json:"issueEdit"`
	NewsCreate              bool `json:"newsCreate"`
	NewsEdit                bool `json:"newsEdit"`
	DiscussionCreate        bool `json:"discussionCreate"`
	DiscussionEdit          bool `json:"discussionEdit"`
	ChangelogCreate         bool `json:"changelogCreate"`
	ChangelogEdit           bool `json:"changelogEdit"`
}

func (s *Server) getReviewConfig(w http.ResponseWriter, r *http.Request) {
	config := defaultReviewConfig()
	rev, err := readRevisionedSetting(r.Context(), s.db, reviewConfigSettingKey, &config)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "读取审核设置失败")
		return
	}
	writeJSON(w, 200, revisionedSetting(config, rev))
}

func (s *Server) updateReviewConfig(w http.ResponseWriter, r *http.Request) {
	var fields map[string]json.RawMessage
	var expected *int64
	if decodeJSON(r, &fields) != nil || json.Unmarshal(fields["expectedRevision"], &expected) != nil || expected == nil || *expected < 0 {
		writeError(w, 400, "expectedRevision is required")
		return
	}
	delete(fields, "expectedRevision")
	var request map[string]*bool
	if json.Unmarshal(catalogJSON(fields), &request) != nil || !completeReviewPolicy(request) {
		writeError(w, 400, "complete review settings required")
		return
	}
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, 503, "settings temporarily unavailable")
		return
	}
	defer tx.Rollback(r.Context())
	defaults := defaultReviewConfig()
	s.saveEditedSetting(w, r, tx, reviewConfigSettingKey, expected, request, &defaults)
}

func completeReviewPolicy(values map[string]*bool) bool {
	fields := reflect.TypeFor[reviewConfig]()
	if len(values) != fields.NumField() {
		return false
	}
	for field := range fields.Fields() {
		if values[field.Tag.Get("json")] == nil {
			return false
		}
	}
	return true
}

type reviewConfigQueryRower interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

func loadReviewConfig(ctx context.Context, db reviewConfigQueryRower) reviewConfig {
	config, err := readReviewConfig(ctx, db)
	if err == nil {
		return config
	}
	// Absence keeps the documented defaults. A failed/invalid read cannot prove
	// that an administrator disabled moderation. Never partially apply JSON.
	slog.Warn("review policy unavailable; moderation required", "error_class", fmt.Sprintf("%T", err))
	return requireAllContentReviews()
}

func readReviewConfig(ctx context.Context, db reviewConfigQueryRower) (reviewConfig, error) {
	var raw []byte
	config := defaultReviewConfig()
	err := db.QueryRow(ctx, `select value from system_settings where key=$1`, reviewConfigSettingKey).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return config, nil
	}
	if err != nil {
		return reviewConfig{}, err
	}
	if value := strings.TrimSpace(string(raw)); !strings.HasPrefix(value, "{") {
		return reviewConfig{}, errors.New("review configuration must be an object")
	}
	if err = json.Unmarshal(raw, &config); err != nil {
		return reviewConfig{}, err
	}
	return config, nil
}

func defaultReviewConfig() reviewConfig {
	cfg := requireAllContentReviews()
	cfg.BlueprintCreate, cfg.BlueprintEdit = false, false
	cfg.ModContentSectionCreate, cfg.AITranslation = false, false
	return cfg
}

func requireAllContentReviews() reviewConfig {
	var cfg reviewConfig
	fields := reflect.ValueOf(&cfg).Elem()
	for field := range fields.NumField() {
		fields.Field(field).SetBool(true)
	}
	return cfg
}

func simpleProjectReviewRequired(config reviewConfig, projectType, action string) bool {
	switch normalizeSimpleProjectType(projectType) + ":" + strings.ToLower(strings.TrimSpace(action)) {
	case "plugin:create":
		return config.PluginCreate
	case "plugin:edit":
		return config.PluginEdit
	case "map:create":
		return config.MapCreate
	case "map:edit":
		return config.MapEdit
	case "resource_pack:create":
		return config.ResourcePackCreate
	case "resource_pack:edit":
		return config.ResourcePackEdit
	case "shader_pack:create":
		return config.ShaderPackCreate
	case "shader_pack:edit":
		return config.ShaderPackEdit
	case "datapack:create":
		return config.DatapackCreate
	case "datapack:edit":
		return config.DatapackEdit
	case "addon:create":
		return config.AddonCreate
	case "addon:edit":
		return config.AddonEdit
	default:
		return true
	}
}

func creatorReviewRequired(config reviewConfig, kind, action string) bool {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "team":
		switch action {
		case "create":
			return config.TeamCreate
		case "edit":
			return config.TeamEdit
		}
	default:
		switch action {
		case "create":
			return config.AuthorCreate
		case "edit":
			return config.AuthorEdit
		}
	}
	return true
}
