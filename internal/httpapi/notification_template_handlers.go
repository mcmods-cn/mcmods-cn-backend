package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"sync/atomic"

	"github.com/jackc/pgx/v5"
)

const (
	notificationTemplatesSettingKey = "notifications.templates"
)

type localizedNotificationTemplate struct {
	Title string `json:"title"`
	Body  string `json:"body"`
}

type notificationTemplateDefinition struct {
	repaired     bool
	Code         string                                   `json:"code"`
	Version      int                                      `json:"version"`
	Variables    []string                                 `json:"variables"`
	Translations map[string]localizedNotificationTemplate `json:"translations"`
}

type notificationTemplateConfig struct {
	byCode    map[string]notificationTemplateDefinition
	Templates []notificationTemplateDefinition `json:"templates"`
}

type renderedNotificationTemplate struct {
	Key     string
	Version int
	Locale  string
	Title   string
	Body    string
	Values  map[string]string
}

var notificationTemplateVariablePattern = regexp.MustCompile(`\{([a-z][a-zA-Z0-9_]*)\}`)

func mergeNotificationTemplates(config notificationTemplateConfig) notificationTemplateConfig {
	defaults := defaultNotificationTemplateConfig()
	byCode := make(map[string]notificationTemplateDefinition, len(defaults.Templates)+len(config.Templates))
	order := make([]string, 0, len(defaults.Templates)+len(config.Templates))
	for _, item := range defaults.Templates {
		byCode[item.Code] = item
		order = append(order, item.Code)
	}
	for _, item := range config.Templates {
		item.Code = strings.TrimSpace(item.Code)
		if item.Code == "" {
			continue
		}
		base, exists := byCode[item.Code]
		if !exists {
			order = append(order, item.Code)
			base = notificationTemplateDefinition{Code: item.Code, Version: 1}
		}
		if item.Version <= 0 {
			item.Version = base.Version
		}
		if len(item.Variables) == 0 {
			item.Variables = append([]string(nil), base.Variables...)
		}
		if item.Translations == nil {
			item.Translations = map[string]localizedNotificationTemplate{}
		}
		for locale, value := range base.Translations {
			if current, ok := item.Translations[locale]; !ok || strings.TrimSpace(current.Title) == "" || strings.TrimSpace(current.Body) == "" {
				item.Translations[locale] = value
			}
		}
		byCode[item.Code] = item
	}
	result := notificationTemplateConfig{Templates: make([]notificationTemplateDefinition, 0, len(order))}
	for _, code := range order {
		result.Templates = append(result.Templates, byCode[code])
	}
	return result
}

type notificationTemplateQuerier interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

func loadNotificationTemplateConfig(ctx context.Context, db notificationTemplateQuerier) (notificationTemplateConfig, error) {
	var raw []byte
	err := db.QueryRow(ctx, `select value from system_settings where key=$1`, notificationTemplatesSettingKey).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return defaultNotificationTemplateConfig(), nil
	}
	if err != nil {
		return notificationTemplateConfig{}, fmt.Errorf("load notification templates: %w", err)
	}
	return decodeTemplateConfig(raw)
}

func decodeTemplateConfig(raw []byte) (notificationTemplateConfig, error) {
	return decodeTemplateDocument(raw, nil, false)
}
func decodeTemplateDocument(raw []byte, repair *notificationTemplateConfig, delivery bool) (notificationTemplateConfig, error) {
	var document struct {
		notificationTemplateConfig
		LocaleFormat int `json:"localeFormat"`
	}
	if err := json.Unmarshal(raw, &document); err != nil || strings.TrimSpace(string(raw)) == "null" {
		return notificationTemplateConfig{}, errors.New("decode notification templates: invalid configuration")
	}
	config := document.notificationTemplateConfig
	if err := normalizeTemplateLocales(config, repair, delivery); err != nil {
		return notificationTemplateConfig{}, err
	}
	if document.LocaleFormat < 2 {
		for _, builtin := range defaultNotificationTemplateConfig().Templates {
			for _, item := range config.Templates {
				if item.Code != builtin.Code {
					continue
				}
				for locale, value := range item.Translations {
					if locale == "en-US" || locale == "zh-CN" {
						continue
					}
					source := "en-US"
					if locale == "zh-TW" {
						source = "zh-CN"
					}
					legacy, known := legacyNotificationSources[[2]string{item.Code, source}]
					if value == builtin.Translations[source] || (known && value == legacy) {
						delete(item.Translations, locale)
					}
				}
			}
		}
	}
	return mergeNotificationTemplates(config), nil
}

type templateSnapshot struct {
	revision string
	config   notificationTemplateConfig
}

var notificationTemplatesCache atomic.Pointer[templateSnapshot]

func renderNotificationTemplate(ctx context.Context, db notificationTemplateQuerier, userID int64, code string, values map[string]string) (renderedNotificationTemplate, error) {
	// Read the recipient locale and setting identity in the same statement.
	// On a cache hit no template JSON crosses the connection.
	var requestedLocale, revision string
	var raw []byte
	cached := notificationTemplatesCache.Load()
	known := ""
	if cached != nil {
		known = cached.revision
	}
	err := db.QueryRow(ctx, `select coalesce(nullif(u.preferred_ui_language,''),'zh-CN'),coalesce(t.revision,'builtin'),
 case when t.revision<>$3 then t.value end from users u left join lateral
 (select value,current_database()||':'||tableoid::text||':'||xmin::text||':'||ctid::text revision from system_settings where key=$2)t on true
 where u.id=$1`, userID, notificationTemplatesSettingKey, known).Scan(&requestedLocale, &revision, &raw)
	if err != nil {
		return renderedNotificationTemplate{}, fmt.Errorf("load notification recipient %d locale: %w", userID, err)
	}
	var config notificationTemplateConfig
	if cached != nil && revision == known {
		config = cached.config
	} else {
		if revision == "builtin" {
			config = defaultNotificationTemplateConfig()
		} else {
			config, err = decodeTemplateDocument(raw, nil, true)
			if err != nil {
				return renderedNotificationTemplate{}, err
			}
		}
		config.byCode = make(map[string]notificationTemplateDefinition, len(config.Templates))
		for _, item := range config.Templates {
			config.byCode[item.Code] = item
		}
		notificationTemplatesCache.Store(&templateSnapshot{revision, config})
	}
	return renderNotificationTemplateForLocale(config, requestedLocale, code, values)
}

func renderNotificationTemplateForLocale(config notificationTemplateConfig, requestedLocale, code string, values map[string]string) (renderedNotificationTemplate, error) {
	definition, selectedLocale, selected, err := selectNotificationTemplateForLocale(config, requestedLocale, code)
	if err != nil {
		return renderedNotificationTemplate{}, err
	}
	valuesCopy := make(map[string]string, len(values))
	for key, value := range values {
		valuesCopy[key] = value
	}
	localizeNotificationValues(code, selectedLocale, valuesCopy)
	missing := make([]string, 0)
	for _, key := range unresolvedNotificationVariables(selected.Title + "\n" + selected.Body) {
		if _, exists := values[key]; !exists {
			missing = append(missing, key)
		}
	}
	if len(missing) > 0 {
		// An older server could store a built-in template with placeholders
		// that its producer never supplies. Preserve the saved customization
		// for administrators and use the built-in locale for this delivery.
		defaults := defaultNotificationTemplateConfig()
		for _, builtin := range defaults.Templates {
			if builtin.Code != code {
				continue
			}
			provided := stringSet(builtin.Variables...)
			for _, key := range missing {
				if !provided[key] {
					fallback, fallbackErr := renderNotificationTemplateForLocale(defaults, requestedLocale, code, values)
					fallback.Version = max(1, definition.Version)
					return fallback, fallbackErr
				}
			}
			break
		}
		return renderedNotificationTemplate{}, fmt.Errorf("notification template %q missing values: %s", code, strings.Join(missing, ","))
	}
	// Only the original template carries instructions. Values are ordinary user
	// data, even when a project name or rejection reason contains braces.
	render := func(template string) string {
		return notificationTemplateVariablePattern.ReplaceAllStringFunc(template, func(match string) string {
			return valuesCopy[match[1:len(match)-1]]
		})
	}
	selected.Title, selected.Body = render(selected.Title), render(selected.Body)
	return renderedNotificationTemplate{Key: code, Version: max(1, definition.Version), Locale: selectedLocale, Title: selected.Title, Body: selected.Body, Values: valuesCopy}, nil
}

func selectNotificationTemplateForLocale(config notificationTemplateConfig, requestedLocale, code string) (notificationTemplateDefinition, string, localizedNotificationTemplate, error) {
	requestedLocale = defaultString(normalizeMailLocale(requestedLocale), "zh-CN")
	definition := config.byCode[code]
	if config.byCode == nil {
		for _, item := range config.Templates {
			if item.Code == code {
				definition = item
				break
			}
		}
	}
	if definition.Code == "" {
		return notificationTemplateDefinition{}, "", localizedNotificationTemplate{}, fmt.Errorf("notification template %q not found", code)
	}
	selectedLocale := requestedLocale
	selected := definition.Translations[selectedLocale]
	fallbacks := []string{"en-US", "zh-CN"}
	if strings.HasPrefix(requestedLocale, "zh") {
		fallbacks = []string{"zh-CN", "en-US"}
	}
	for _, fallback := range fallbacks {
		if strings.TrimSpace(selected.Title) != "" && strings.TrimSpace(selected.Body) != "" {
			break
		}
		selectedLocale = fallback
		selected = definition.Translations[fallback]
	}
	if strings.TrimSpace(selected.Title) == "" || strings.TrimSpace(selected.Body) == "" {
		return notificationTemplateDefinition{}, "", localizedNotificationTemplate{}, fmt.Errorf("notification template %q has no usable translation", code)
	}
	return definition, selectedLocale, selected, nil
}

func unresolvedNotificationVariables(value string) []string {
	found := notificationTemplateVariablePattern.FindAllStringSubmatch(value, -1)
	set := make(map[string]struct{}, len(found))
	for _, match := range found {
		set[match[1]] = struct{}{}
	}
	result := make([]string, 0, len(set))
	for key := range set {
		result = append(result, key)
	}
	sort.Strings(result)
	return result
}

func (s *Server) sendTemplatedNotification(ctx context.Context, userID int64, code string, values map[string]string, data map[string]any) error {
	if userID <= 0 {
		return errors.New("notification recipient is required")
	}
	if data == nil {
		data = map[string]any{}
	}
	err := s.enqueueNotificationTask(ctx, notificationEvent{
		Action: "direct", RecipientID: userID, Kind: "system", TemplateKey: code, TemplateValues: values, Data: data,
	})
	if err != nil {
		slog.Error("enqueue templated notification", "recipient_id", userID, "template_key", code, "error", err)
	}
	return err
}

func (s *Server) getNotificationTemplates(w http.ResponseWriter, r *http.Request) {
	config, err := loadNotificationTemplateConfig(r.Context(), s.db)
	if err != nil {
		writeTemplateLocaleError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, config)
}

func (s *Server) updateNotificationTemplates(w http.ResponseWriter, r *http.Request) {
	var request notificationTemplateConfig
	if decodeJSON(r, &request) != nil {
		writeError(w, http.StatusBadRequest, "请求格式不正确")
		return
	}
	// Check the submitted list before merge collapses it into a map.
	if err := validateNotificationTemplateCodes(request); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := canonicalTemplateLocales(request); err != nil {
		writeTemplateLocaleError(w, err)
		return
	}
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "保存通知模板失败")
		return
	}
	defer tx.Rollback(r.Context())
	// Template versions are source identities for cached/generated translations.
	// Concurrent saves must observe the preceding committed version.
	if _, err = tx.Exec(r.Context(), `select pg_advisory_xact_lock(hashtextextended('settings:notifications.templates',0))`); err != nil {
		writeError(w, http.StatusServiceUnavailable, "保存通知模板失败")
		return
	}
	current, err := loadNotificationTemplateConfig(r.Context(), tx)
	var collision *localeCollision
	if errors.As(err, &collision) {
		var raw []byte
		if err = tx.QueryRow(r.Context(), `select value from system_settings where key=$1`, notificationTemplatesSettingKey).Scan(&raw); err == nil {
			current, err = decodeTemplateDocument(raw, &request, false)
		}
	}
	if err != nil {
		writeTemplateLocaleError(w, err)
		return
	}
	next, conflict := patchTemplates(current, request)
	if conflict != nil {
		writeAPIError(w, 409, "TEMPLATE_VERSION_CONFLICT", "通知模板已更新，请核对当前版本", 0, conflict)
		return
	}
	request = versionNotificationTemplateChanges(current, mergeNotificationTemplates(next))
	if err := validateNotificationTemplateConfig(request); err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	raw, _ := json.Marshal(struct {
		notificationTemplateConfig
		LocaleFormat int `json:"localeFormat"`
	}{request, 2})
	_, err = tx.Exec(r.Context(), `insert into system_settings(key,value,updated_by,updated_at)
		values($1,$2::jsonb,$3,now())
		on conflict(key) do update
		set value=excluded.value,updated_by=excluded.updated_by,updated_at=now()`,
		notificationTemplatesSettingKey, string(raw), currentClaims(r).Subject)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "保存通知模板失败")
		return
	}
	if err = tx.Commit(r.Context()); err != nil {
		writeError(w, http.StatusServiceUnavailable, "保存通知模板失败")
		return
	}
	writeJSON(w, http.StatusOK, request)
}

func validateNotificationTemplateCodes(config notificationTemplateConfig) error {
	seen := make(map[string]struct{}, len(config.Templates))
	for _, item := range config.Templates {
		code := strings.TrimSpace(item.Code)
		if code == "" || len(code) > 80 {
			return errors.New("通知模板 Key 不正确")
		}
		if _, exists := seen[code]; exists {
			return fmt.Errorf("通知模板 Key 重复：%s", code)
		}
		seen[code] = struct{}{}
	}
	return nil
}

func versionNotificationTemplateChanges(current, next notificationTemplateConfig) notificationTemplateConfig {
	versions := make(map[string]notificationTemplateDefinition, len(current.Templates))
	for _, item := range current.Templates {
		versions[item.Code] = item
	}
	for index := range next.Templates {
		previous, exists := versions[next.Templates[index].Code]
		if !exists {
			next.Templates[index].Version = 1
			continue
		}
		if !previous.repaired && reflect.DeepEqual(previous.Variables, next.Templates[index].Variables) && reflect.DeepEqual(previous.Translations, next.Templates[index].Translations) {
			next.Templates[index].Version = max(1, previous.Version)
		} else {
			next.Templates[index].Version = max(1, previous.Version) + 1
		}
	}
	return next
}

func validateNotificationTemplateConfig(config notificationTemplateConfig) error {
	seen := map[string]struct{}{}
	producerVariables := map[string]map[string]bool{}
	for _, definition := range defaultNotificationTemplateConfig().Templates {
		producerVariables[definition.Code] = stringSet(definition.Variables...)
	}
	for _, item := range config.Templates {
		if item.Code == "" || len(item.Code) > 80 {
			return errors.New("通知模板 Key 不正确")
		}
		if _, ok := seen[item.Code]; ok {
			return fmt.Errorf("通知模板 Key 重复：%s", item.Code)
		}
		seen[item.Code] = struct{}{}
		allowed := map[string]struct{}{}
		for _, variable := range item.Variables {
			if provided, builtIn := producerVariables[item.Code]; builtIn {
				if _, ok := provided[variable]; !ok {
					return fmt.Errorf("模板 %s 的生产方不提供变量 %s", item.Code, variable)
				}
			}
			allowed[variable] = struct{}{}
		}
		if _, zh := item.Translations["zh-CN"]; !zh {
			if _, en := item.Translations["en-US"]; !en {
				return fmt.Errorf("模板 %s 缺少回退语言", item.Code)
			}
		}
		for locale, value := range item.Translations {
			if !isEditableContentLocale(locale) || strings.TrimSpace(value.Title) == "" || strings.TrimSpace(value.Body) == "" {
				return fmt.Errorf("模板 %s 缺少 %s 文案", item.Code, locale)
			}
			for _, variable := range unresolvedNotificationVariables(value.Title + "\n" + value.Body) {
				if _, ok := allowed[variable]; !ok {
					return fmt.Errorf("模板 %s 使用了未声明变量 %s", item.Code, variable)
				}
			}
		}
	}
	return nil
}

// Version is the client's expected baseline. Omitted templates and languages
// retain their latest values. A stale patch cannot overwrite newer work.
func patchTemplates(current, request notificationTemplateConfig) (notificationTemplateConfig, *notificationTemplateDefinition) {
	next := notificationTemplateConfig{Templates: append([]notificationTemplateDefinition(nil), current.Templates...)}
	pos := map[string]int{}
	for i, v := range current.Templates {
		pos[v.Code] = i
	}
	for _, change := range request.Templates {
		change.Code = strings.TrimSpace(change.Code)
		i, exists := pos[change.Code]
		if !exists {
			if change.Version > 1 {
				return notificationTemplateConfig{}, &notificationTemplateDefinition{Code: change.Code}
			}
			next.Templates = append(next.Templates, change)
			continue
		}
		prior := current.Templates[i]
		if prior.Version != change.Version {
			return notificationTemplateConfig{}, &prior
		}
		if change.Variables != nil {
			next.Templates[i].Variables = change.Variables
		}
		translations := make(map[string]localizedNotificationTemplate, len(prior.Translations))
		for locale, value := range prior.Translations {
			translations[locale] = value
		}
		for locale, value := range change.Translations {
			translations[locale] = value
		}
		next.Templates[i].Translations = translations
	}
	return next, nil
}

type localeCollision struct {
	Code         string                                   `json:"code"`
	Locale       string                                   `json:"locale"`
	Version      int                                      `json:"version"`
	Translations map[string]localizedNotificationTemplate `json:"translations"`
}

func (c *localeCollision) Error() string {
	return "conflicting notification locales for " + c.Code + " / " + c.Locale
}

func writeTemplateLocaleError(w http.ResponseWriter, err error) {
	var collision *localeCollision
	if errors.As(err, &collision) {
		writeAPIError(w, 409, "TEMPLATE_LOCALE_CONFLICT", err.Error(), 0, collision)
		return
	}
	writeError(w, 500, "读取通知模板失败")
}

func canonicalTemplateLocales(config notificationTemplateConfig) error {
	return normalizeTemplateLocales(config, nil, false)
}
func normalizeTemplateLocales(config notificationTemplateConfig, repair *notificationTemplateConfig, delivery bool) error {
	for i, t := range config.Templates {
		keys := make([]string, 0, len(t.Translations))
		for key := range t.Translations {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		locales := make(map[string]localizedNotificationTemplate, len(keys))
		for _, key := range keys {
			locale := normalizeContentLocale(key)
			if _, exists := locales[locale]; exists {
				// Delivery preserves the former canonical value until a versioned
				// edit explicitly resolves the collision. Never let an unrelated
				// patch silently discard an administrator's alternative translation.
				if delivery {
					if selected, ok := t.Translations[locale]; ok {
						locales[locale] = selected
					}
					continue
				}
				resolved := false
				if repair != nil {
					for _, change := range repair.Templates {
						if strings.TrimSpace(change.Code) == t.Code && change.Version == max(1, t.Version) {
							if _, ok := change.Translations[locale]; ok {
								resolved = true
								break
							}
						}
					}
				}
				if !resolved {
					return &localeCollision{t.Code, locale, max(1, t.Version), t.Translations}
				}
				// An empty prior value ensures the corrected template advances once.
				config.Templates[i].repaired = true
				locales[locale] = localizedNotificationTemplate{}
				continue
			}
			locales[locale] = t.Translations[key]
		}
		config.Templates[i].Translations = locales
	}
	return nil
}
