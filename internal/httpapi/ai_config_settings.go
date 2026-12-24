package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"mcmods-cn-backend/internal/config"
	"mcmods-cn-backend/internal/queue"
	"net"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"mcmods-cn-backend/internal/security"
)

type aiConfigQueryer interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

type aiConfigSetting struct {
	config    aiConfigPayload
	encrypted []byte
}

type aiConfigView struct {
	aiConfigPayload
	Revision             string           `json:"revision"`
	QueueTimeoutSeconds  int              `json:"queueTimeoutSeconds,omitempty"`
	TypicalReservations  map[string]int64 `json:"typicalReservations,omitempty"`
	RoleDailyTokenLimits map[string]int64 `json:"roleDailyTokenLimits,omitempty"`
}

type aiConfigUpdate struct {
	// Derived view fields are accepted on round trips and always recomputed.
	QueueTimeoutSeconds  int              `json:"queueTimeoutSeconds,omitempty"`
	TypicalReservations  map[string]int64 `json:"typicalReservations,omitempty"`
	RoleDailyTokenLimits map[string]int64 `json:"roleDailyTokenLimits,omitempty"`
	aiConfigPayload
	Revision     string   `json:"revision"`
	ClearAPIKeys []string `json:"clearApiKeys,omitempty"`
}

func readAIConfigSetting(ctx context.Context, queryer aiConfigQueryer, encryptionKey string, previous ...string) (aiConfigSetting, error) {
	var raw []byte
	err := queryer.QueryRow(ctx, `select value from system_settings where key = 'ai.config'`).Scan(&raw)
	return decodeAISetting(raw, err, encryptionKey, previous...)
}
func decodeAISetting(encrypted []byte, err error, encryptionKey string, previous ...string) (aiConfigSetting, error) {
	setting := aiConfigSetting{config: defaultAIConfig(), encrypted: encrypted}
	if errors.Is(err, pgx.ErrNoRows) {
		return setting, nil
	}
	if err != nil {
		return aiConfigSetting{}, err
	}
	raw, err := security.DecryptSetting(encryptionKey, setting.encrypted, previous...)
	if err != nil {
		return aiConfigSetting{}, err
	}
	document, err := decodeStoredJSONObject(raw, "AI settings")
	if err != nil {
		return aiConfigSetting{}, err
	}
	if err = validateAIQuotaNumbers(document); err != nil {
		return aiConfigSetting{}, err
	}
	if err = json.Unmarshal(raw, &setting.config); err != nil {
		return aiConfigSetting{}, err
	}
	setting.config = normalizeAIConfig(setting.config)
	return setting, nil
}

func readAIConfigFromSettings(ctx context.Context, queryer aiConfigQueryer, encryptionKey string, previous ...string) (aiConfigPayload, error) {
	setting, err := readAIConfigSetting(ctx, queryer, encryptionKey, previous...)
	return setting.config, err
}

func aiConfigFromDatabase(ctx context.Context, queryer aiConfigQueryer, encryptionKey string, previous ...string) aiConfigPayload {
	payload, err := readAIConfigFromSettings(ctx, queryer, encryptionKey, previous...)
	if err != nil {
		// Execution paths fail closed with disabled providers. Admin reads and
		// writes must handle the error instead of displaying defaults.
		return defaultAIConfig()
	}
	return payload
}

func (s *Server) aiConfigFromSettings(ctx context.Context) aiConfigPayload {
	return aiConfigFromDatabase(ctx, s.db, s.cfg.SettingsEncryptionKey, s.cfg.SettingsEncryptionKeyPrevious)
}

func (setting aiConfigSetting) revision() string {
	return encryptedSettingRevision(setting.encrypted)
}

func (setting aiConfigSetting) view() aiConfigView {
	return aiConfigView{aiConfigPayload: redactAIConfig(setting.config), Revision: setting.revision()}
}

func (s *Server) getAIConfig(w http.ResponseWriter, r *http.Request) {
	setting, err := readAIConfigSetting(r.Context(), s.db, s.cfg.SettingsEncryptionKey, s.cfg.SettingsEncryptionKeyPrevious)
	if err != nil {
		writeAIConfigUnavailable(w)
		return
	}
	writeJSON(w, http.StatusOK, s.aiExecutionView(r.Context(), setting))
}

func writeAIConfigUnavailable(w http.ResponseWriter) {
	writeAPIError(w, http.StatusServiceUnavailable, "AI_SETTINGS_UNAVAILABLE", "AI settings are temporarily unavailable", 0, nil)
}

func aiCredentialOrigin(endpoint string) string {
	parsed, err := url.Parse(endpoint)
	if err != nil {
		return ""
	}
	host := strings.ToLower(strings.TrimSuffix(parsed.Hostname(), "."))
	if host == "" {
		return ""
	}
	port := parsed.Port()
	if port == "" {
		switch parsed.Scheme {
		case "https":
			port = "443"
		case "http":
			port = "80"
		}
	}
	return parsed.Scheme + "://" + net.JoinHostPort(host, port)
}

func validateAIQuotaNumbers(document map[string]any) error {
	for field, value := range document {
		if !strings.EqualFold(field, "quotas") {
			continue
		}
		quotas, _ := value.([]any)
		for _, item := range quotas {
			if item == nil {
				return errors.New("AI quota entries must be objects")
			}
			quota, _ := item.(map[string]any)
			for key, limit := range quota {
				if limit != nil {
					continue
				}
				switch strings.ToLower(key) {
				case "requestlimit", "tokenlimit", "costlimitcny":
					return errors.New("AI quota limits must be numbers")
				}
			}
		}
	}
	return nil
}

func (s *Server) updateAIConfig(w http.ResponseWriter, r *http.Request) {
	var body json.RawMessage
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "请求格式不正确")
		return
	}
	document, err := decodeStoredJSONObject(body, "AI settings")
	if err != nil {
		writeError(w, http.StatusBadRequest, "请求格式不正确")
		return
	}
	if err = validateAIQuotaNumbers(document); err != nil {
		writeAPIError(w, http.StatusBadRequest, "AI_QUOTA_VALUE_INVALID", err.Error(), 0, nil)
		return
	}
	var update aiConfigUpdate
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err = decoder.Decode(&update); err != nil {
		writeError(w, http.StatusBadRequest, "请求格式不正确")
		return
	}
	if update.Revision == "" {
		writeAPIError(w, http.StatusPreconditionRequired, "AI_CONFIG_REVISION_REQUIRED", "read the latest AI configuration before saving", 0, nil)
		return
	}
	seenTasks := map[string]bool{}
	for i, b := range update.TaskModels {
		kind := normalizeAIToken(b.TaskType)
		if seenTasks[kind] || !registeredAIType(kind) || b.TimeoutSeconds < 0 {
			writeAPIError(w, 400, "AI_BINDING_INVALID", "invalid or duplicate binding", 0, map[string]string{"field": fmt.Sprintf("taskModels[%d]", i)})
			return
		}
		seenTasks[kind] = true
	}
	payload := normalizeAIConfig(update.aiConfigPayload)
	if len(payload.Translation.Glossary) > maxAIGlossaryBytes {
		writeError(w, http.StatusBadRequest, "AI glossary exceeds 1024 bytes")
		return
	}
	if err := validateAIQuotas(payload.Quotas); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	providers := make(map[string]int, len(payload.Providers))
	for index, provider := range payload.Providers {
		if _, exists := providers[provider.Code]; provider.Code == "" || exists {
			writeAPIError(w, http.StatusBadRequest, "AI_PROVIDER_CODE_INVALID", "provider codes must be nonempty and unique", 0, nil)
			return
		}
		providers[provider.Code] = index
		if err := validateAIProviderEndpoint(provider.BaseURL); err != nil && (provider.Enabled || provider.BaseURL != "") {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	clearKeys := make(map[string]bool, len(update.ClearAPIKeys))
	for _, code := range update.ClearAPIKeys {
		code = normalizeAIToken(code)
		index, found := providers[code]
		if !found || clearKeys[code] || payload.Providers[index].APIKey != "" {
			writeAPIError(w, http.StatusBadRequest, "AI_PROVIDER_KEY_UPDATE_INVALID", "choose one key action per configured provider", 0, nil)
			return
		}
		clearKeys[code] = true
	}
	for _, binding := range payload.TaskModels {
		if binding.ModelKey != "" && binding.TimeoutSeconds > 600 {
			writeError(w, http.StatusBadRequest, "AI task timeout cannot exceed 600 seconds")
			return
		}
	}

	ctx := r.Context()
	tx, err := s.db.Begin(ctx)
	if err != nil {
		writeAIConfigUnavailable(w)
		return
	}
	defer tx.Rollback(ctx)
	if _, err = tx.Exec(ctx, `select pg_advisory_xact_lock(hashtext('ai-config-settings-write'))`); err != nil {
		writeAIConfigUnavailable(w)
		return
	}
	current, err := readAIConfigSetting(ctx, tx, s.cfg.SettingsEncryptionKey, s.cfg.SettingsEncryptionKeyPrevious)
	if err != nil {
		writeAIConfigUnavailable(w)
		return
	}
	actor, ok := requireCurrentWriteActor(w, r, tx)
	if !ok {
		return
	}
	if !claimsAllow(actor, "ai.write") {
		writeError(w, http.StatusForbidden, "permission denied")
		return
	}
	if update.Revision != current.revision() {
		writeAPIError(w, http.StatusConflict, "AI_CONFIG_CONFLICT", "AI configuration changed since it was read", 0, nil)
		return
	}
	previousProviders := make(map[string]aiProviderConfig, len(current.config.Providers))
	for _, provider := range current.config.Providers {
		if _, found := previousProviders[provider.Code]; !found {
			previousProviders[provider.Code] = provider
		}
	}
	for index := range payload.Providers {
		provider := &payload.Providers[index]
		provider.HasAPIKey = false
		previous := previousProviders[provider.Code]
		if provider.APIKey != "" || clearKeys[provider.Code] || previous.APIKey == "" {
			continue
		}
		if aiCredentialOrigin(provider.BaseURL) != aiCredentialOrigin(previous.BaseURL) {
			writeAPIError(w, http.StatusBadRequest, "AI_PROVIDER_KEY_ACTION_REQUIRED", "replace or clear the key when changing its provider origin", 0,
				map[string]string{"provider": provider.Code})
			return
		}
		provider.APIKey = previous.APIKey
	}
	if fields, _ := validateAIExecution(payload, s.aiQueueTimeout()); len(fields) > 0 {
		writeAPIError(w, 400, "AI_BINDING_INVALID", "AI configuration cannot be executed", 0, fields)
		return
	}
	raw, err := s.sealSystemSetting(payload)
	if err != nil {
		writeAIConfigUnavailable(w)
		return
	}
	var committed aiConfigSetting
	err = tx.QueryRow(ctx, `insert into system_settings (key, value, updated_by, updated_at)
		values ('ai.config', $1::jsonb, $2, now())
		on conflict (key) do update
		set value = excluded.value, updated_by = excluded.updated_by, updated_at = now()
		returning value`, raw, actor.Subject).Scan(&committed.encrypted)
	if err == nil {
		err = recordAdminOperation(r, tx, "update_ai_config", "ai.config", 200, aiConfigChanges(current, payload, committed.revision()))
	}
	if err != nil || tx.Commit(ctx) != nil {
		writeError(w, 500, "保存 AI 配置失败")
		return
	}
	committed.config = payload
	writeJSON(w, http.StatusOK, s.aiExecutionView(ctx, committed))
}

func registeredAIType(kind string) bool {
	for _, d := range registeredAITaskDefinitions {
		if kind == d.TaskType {
			return true
		}
	}
	return false
}

func (s *Server) aiQueueTimeout() int {
	for _, tasks := range [][]config.NATSTaskConfig{s.natsStatus().Tasks, s.cfg.NATS.Tasks, queue.DefaultTaskConfigs()} {
		for _, t := range tasks {
			if t.Code == "ai" && t.TimeoutSeconds > 0 {
				return t.TimeoutSeconds
			}
		}
	}
	return 300
}

func (s *Server) aiExecutionView(ctx context.Context, setting aiConfigSetting) aiConfigView {
	timeout := s.aiQueueTimeout()
	_, typical := validateAIExecution(setting.config, timeout)
	v := setting.view()
	v.QueueTimeoutSeconds = timeout
	v.TypicalReservations = typical
	// Display direct active role grants alongside estimates. Actual eligibility
	// includes user overrides and inheritance and is checked again on admission.
	if len(typical) > 0 && s.db != nil {
		var limits map[string]int64
		if err := s.db.QueryRow(ctx, `select coalesce(jsonb_object_agg(code,tokens),'{}') from (
 select r.code,max(split_part(p.code,'.',4)::bigint) tokens from roles r join role_permissions rp on rp.role_id=r.id
 join permissions p on p.id=rp.permission_id where r.status='active' and rp.allow and (rp.expires_at is null or rp.expires_at>now())
 and p.code ~ '^user[.]ai[.]daily_token_limit[.][0-9]{1,18}$' group by r.code) limits`).Scan(&limits); err == nil {
			v.RoleDailyTokenLimits = limits
		} else {
			slog.Warn("AI role limit preview unavailable")
		}
	}
	return v
}

func validateAIExecution(c aiConfigPayload, timeout int) (map[string]string, map[string]int64) {
	fields, typical := map[string]string{}, map[string]int64{}
	keys := map[string]bool{}
	for i, m := range c.Models {
		key := m.Provider + "/" + m.Model
		if keys[key] || m.Enabled && (m.Provider == "" || m.Model == "") {
			fields[fmt.Sprintf("models[%d].model", i)] = "missing or duplicate provider/model"
		}
		keys[key] = true
	}
	for i, b := range c.TaskModels {
		if b.ModelKey == "" {
			continue
		}
		path := fmt.Sprintf("taskModels[%d].", i)
		p, m, ok := resolveAIModel(c, b.ModelKey)
		if !ok {
			fields[path+"modelKey"] = "enabled provider, credential and model required"
			continue
		}
		if b.TimeoutSeconds <= 0 || b.TimeoutSeconds > min(timeout-10, 600) {
			fields[path+"timeoutSeconds"] = "leave 10 seconds for admission and settlement"
		}
		if m.MaxOutputTokens <= 0 || m.MaxOutputTokens >= m.ContextTokens {
			fields[path+"modelKey"] = "invalid context/output limits"
			continue
		}
		sample := map[string]any{"sourceLocale": "en-US", "targetLocale": "zh-CN", "items": []map[string]string{{"key": "title", "text": "Hello", "name": "Hello", "description": "Example"}}}
		freezeTranslationGlossary(sample, c.Translation.Glossary)
		raw, _ := json.Marshal(sample)
		reserved, err := aiTranslationReservationForPayload(b.TaskType, b, m, raw)
		if err != nil {
			fields[path+"modelKey"] = err.Error()
			continue
		}
		typical[b.TaskType] = reserved
		estimate, err := priceAIRequest(preparedAITask{provider: p, model: m, reservationTokens: reserved})
		if err != nil {
			fields[path+"modelKey"] = err.Error()
			continue
		}
		for j, q := range c.Quotas {
			if q.Scope == "provider" && q.Subject != p.Code || q.Scope == "model" && q.Subject != b.ModelKey {
				continue
			}
			if q.CostLimitCNY > 0 && (m.InputPricePerMillion <= 0 || m.OutputPricePerMillion <= 0) {
				fields[path+"modelKey"] = "positive input and output prices required for cost quotas"
			}
			if q.TokenLimit > 0 && q.TokenLimit < reserved || q.CostLimitCNY > 0 && estimate.ReservedCostMicros > q.CostLimitCNY*1000000 {
				fields[fmt.Sprintf("quotas[%d]", j)] = "insufficient for a sample " + b.TaskType + " request"
			}
		}
	}
	return fields, typical
}

// Free text and credentials are never copied into the audit trail.
func aiConfigChanges(before aiConfigSetting, after aiConfigPayload, revision string) map[string]any {
	keys := map[string]string{}
	old := map[string]aiProviderConfig{}
	for _, p := range before.config.Providers {
		old[p.Code] = p
	}
	for _, p := range after.Providers {
		action := "keep"
		if p.APIKey != old[p.Code].APIKey {
			action = "replace"
			if p.APIKey == "" {
				action = "clear"
			}
		}
		keys[p.Code] = action
		delete(old, p.Code)
	}
	for k := range old {
		keys[k] = "removed"
	}
	project := func(c aiConfigPayload) map[string]any {
		models := slices.Clone(c.Models)
		for i := range models {
			models[i].DisplayName = ""
		}
		out := map[string]any{"quotas": c.Quotas, "models": models, "translation.enabled": c.Translation.Enabled, "translation.autoSubmit": c.Translation.AutoSubmit, "translation.sourceLocale": c.Translation.SourceLocale, "translation.targetLocales": c.Translation.TargetLocales, "translation.taskType": c.Translation.TaskType, "translation.glossary": c.Translation.Glossary}
		for _, p := range c.Providers {
			prefix := "providers." + p.Code + "."
			out[prefix+"enabled"] = p.Enabled
			out[prefix+"protocol"] = p.Protocol
			out[prefix+"endpoint"] = p.BaseURL
			out[prefix+"notes"] = p.Notes
			out[prefix+"name"] = p.Name
		}
		for _, b := range c.TaskModels {
			prefix := "bindings." + b.TaskType + "."
			out[prefix+"model"] = b.ModelKey
			out[prefix+"timeout"] = b.TimeoutSeconds
			out[prefix+"prompt"] = b.Prompt
		}
		return out
	}
	a, z := project(before.config), project(after)
	changed := map[string]any{}
	for k := range a {
		if _, ok := z[k]; !ok {
			changed[k] = "removed"
		}
	}
	for k, v := range z {
		if reflect.DeepEqual(a[k], v) {
			continue
		}
		changed[k] = "changed"
		switch v.(type) {
		case int, bool, []aiQuotaConfig, []aiModelConfig:
			changed[k] = []any{a[k], v}
		}
		if strings.HasSuffix(k, ".model") {
			changed[k] = []any{a[k], v}
		}
	}
	return map[string]any{"beforeRevision": before.revision(), "afterRevision": revision, "changes": changed, "keyActions": keys}
}
