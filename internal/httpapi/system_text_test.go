package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"

	"mcmods-cn-backend/internal/activitycatalog"
	"mcmods-cn-backend/internal/domain"
)

var systemLocales = []string{"zh-CN", "zh-TW", "en-US", "ja-JP", "fr-FR", "de-DE", "es-ES", "ru-RU"}

func TestSystemNotificationTranslationsAndParameters(t *testing.T) {
	config := defaultNotificationTemplateConfig()
	if err := validateNotificationTemplateConfig(config); err != nil {
		t.Fatal(err)
	}
	if len(config.Templates) != 31 {
		t.Fatalf("unexpected built-in template count %d", len(config.Templates))
	}
	placeholder := regexp.MustCompile(`\{[^{}]+\}`)
	tokens := func(text localizedNotificationTemplate) []string {
		matches := placeholder.FindAllString(text.Title+"\n"+text.Body, -1)
		slices.Sort(matches)
		return matches
	}
	for _, item := range config.Templates {
		if len(item.Translations) != len(systemLocales) {
			t.Fatalf("%s locale count %d", item.Code, len(item.Translations))
		}
		values := map[string]string{}
		for _, key := range item.Variables {
			values[key] = "VALUE_" + key
		}
		for _, locale := range systemLocales {
			text := item.Translations[locale]
			if locale != "en-US" && text == item.Translations["en-US"] {
				t.Errorf("%s %s repeats the English template", item.Code, locale)
			}
			// The two historic producer keys differ only for import status.
			source := "en-US"
			if strings.HasPrefix(locale, "zh-") {
				source = "zh-CN"
			}
			if !slices.Equal(tokens(text), tokens(item.Translations[source])) {
				t.Errorf("%s %s parameters %v want %v", item.Code, locale, tokens(text), tokens(item.Translations[source]))
			}
			got, err := renderNotificationTemplateForLocale(config, locale, item.Code, values)
			if err != nil || got.Locale != locale || got.Title == "" || got.Body == "" || strings.ContainsAny(got.Title+got.Body, "{}") {
				t.Fatalf("%s %s render %+v err=%v", item.Code, locale, got, err)
			}
			for _, token := range tokens(text) {
				key := strings.Trim(token, "{}")
				if !strings.Contains(got.Title+got.Body, values[key]) {
					t.Errorf("%s %s lost %s", item.Code, locale, key)
				}
			}
		}
	}
}

func TestSystemNotificationLegacyLocaleMergeAndFallback(t *testing.T) {
	defaults := defaultNotificationTemplateConfig()
	original := defaults.Templates[0]
	override := localizedNotificationTemplate{Title: "Personnalisé", Body: "Bonjour {name}"}
	original.Translations = map[string]localizedNotificationTemplate{
		"fr-FR": override, "ja-JP": original.Translations["en-US"], "zh-TW": original.Translations["zh-CN"],
	}
	raw, err := json.Marshal(notificationTemplateConfig{Templates: []notificationTemplateDefinition{original}})
	if err != nil {
		t.Fatal(err)
	}
	config, err := decodeTemplateConfig(raw)
	if err != nil {
		t.Fatal(err)
	}
	for _, locale := range systemLocales {
		_, selected, text, err := selectNotificationTemplateForLocale(config, locale, original.Code)
		want := defaults.Templates[0].Translations[locale]
		if locale == "fr-FR" {
			want = override
		}
		if err != nil || selected != locale || text != want {
			t.Fatalf("legacy merge %s = %+v %v", locale, text, err)
		}
	}
	// Continue to exercise fallback for sparse, administrator-defined templates.
	custom := notificationTemplateConfig{Templates: []notificationTemplateDefinition{{Code: "custom", Translations: map[string]localizedNotificationTemplate{
		"zh-CN": {Title: "通知", Body: "内容"}, "en-US": {Title: "Notice", Body: "Message"},
	}}}}
	for _, locale := range systemLocales {
		want := "en-US"
		if strings.HasPrefix(locale, "zh-") {
			want = "zh-CN"
		}
		_, selected, _, err := selectNotificationTemplateForLocale(custom, locale, "custom")
		if err != nil || selected != want {
			t.Fatalf("%s fallback %s err=%v", locale, selected, err)
		}
	}
}

func TestSystemActivityLabels(t *testing.T) {
	check := func(defs []activitycatalog.Entry, labels map[string]systemText) {
		t.Helper()
		if len(defs) != len(labels) {
			t.Fatal("activity dictionary coverage changed")
		}
		for _, entry := range defs {
			if labels[entry.Code].enUS != entry.Name {
				t.Fatalf("wrong activity code %s", entry.Code)
			}
			for _, locale := range systemLocales {
				if activityLabel(labels, entry.Code, entry.Name, locale) == "" || activityLabel(labels, entry.Code, "custom", locale) != "custom" {
					t.Errorf("missing %s activity label or changed override for %s", locale, entry.Code)
				}
			}
		}
	}
	check(activitycatalog.ActionDefinitions(), activityActions)
	check(activitycatalog.ObjectTypeDefinitions(), activityObjects)
}

func TestDefaultMailAndNotificationLabels(t *testing.T) {
	for _, locale := range systemLocales {
		req := httptest.NewRequest(http.MethodPost, "/", nil)
		req.Header.Set("Accept-Language", locale+", en;q=0.4")
		if got := mailLocale(req); got != locale {
			t.Errorf("%q selected %q", locale, got)
		}
		for _, text := range []systemText{verificationSubjects["login"], verificationSubjects["register"], verificationSubjects["reset"], testMailSubject, testMailBody, verificationBody} {
			s := text.forLocale(locale)
			if s == "" || (locale != "en-US" && s == text.enUS) {
				t.Errorf("missing mail text for %s: %q", locale, s)
			}
		}
		body := fmt.Sprintf(verificationBody.forLocale(locale), "002314")
		if strings.Count(body, "002314") != 1 || !strings.Contains(body, "10") || !strings.Contains(body, "\n\n") || strings.Contains(body, "%") {
			t.Errorf("mail code/expiry %s: %q", locale, body)
		}
		for key, label := range projectUpdateSectionTranslations {
			if label.forLocale(locale) == "" {
				t.Errorf("%s missing section %s", locale, key)
			}
		}
		if text := localizedProjectUpdateSectionText(locale, []string{"description", "bodyMarkdown", "unrecognized"}); !strings.Contains(text, projectUpdateSectionTranslations["project_details"].forLocale(locale)) || strings.Count(text, projectUpdateSectionTranslations["description"].forLocale(locale)) != 1 {
			t.Errorf("section aliases/fallback %s: %s", locale, text)
		}
		for _, state := range []string{"pending", "published", "rejected", "mixed", "none"} {
			zh, en := importReviewLabels(state)
			v := map[string]string{"stage": zh, "stageEn": en, "name": "{literal}"}
			got, err := renderNotificationTemplateForLocale(defaultNotificationTemplateConfig(), locale, "mod_import_review", v)
			stage := importStages[en].forLocale(locale)
			if err != nil || stage == "" || !strings.Contains(got.Body, stage) || !strings.Contains(got.Body, "{literal}") || v["stage"] != zh || v["stageEn"] != en {
				t.Errorf("import %s %s: %+v err=%v", state, locale, got, err)
			}
		}
	}
}

func TestRoleTemplateRetainsTranslationsIntegration(t *testing.T) {
	ctx := t.Context()
	pool := newTEST018IsolatedDatabase(t, ctx)
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	const code = "project_editor.translationfixture"
	if err = (&Server{db: pool}).ensureRoleForBinding(ctx, tx, code); err != nil {
		t.Fatal(err)
	}
	var template, bound, permission domain.LocalizedTexts
	if err = tx.QueryRow(ctx, `select
        (select translations from roles where code='project_editor.[ProjectID]'),
        (select translations from roles where code=$1),
        (select translations from permissions where code='project.edit.translationfixture')`, code).Scan(&template, &bound, &permission); err != nil {
		t.Fatal(err)
	}
	for _, locale := range systemLocales {
		original, role, node := template[locale], bound[locale], permission[locale]
		if original.Name == "" || role.Name != original.Name+" translationfixture" || role.Description != original.Description || node.Description == "" || node.Name != "project.edit.translationfixture" {
			t.Fatalf("incorrect expansion %s: template=%+v role=%+v node=%+v", locale, original, role, node)
		}
	}
}
