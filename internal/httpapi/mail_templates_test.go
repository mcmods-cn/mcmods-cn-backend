package httpapi

import (
	"encoding/json"
	"html"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"mcmods-cn-backend/internal/mailer"
)

func TestMailLocaleNegotiation(t *testing.T) {
	for _, tc := range []struct{ header, payload, query, accept, want string }{
		{"", "", "", "", "zh-CN"},
		{"", "", "", "zh, en;q=0.7", "zh-CN"},
		{"", "", "", "zh-SG", "zh-CN"},
		{"", "", "", "ZH_hk", "zh-TW"},
		{"", "", "", "zh-MO", "zh-TW"},
		{"", "", "", "zh-Hant-HK", "zh-TW"},
		{"", "", "", "en-GB", "en-US"},
		{"", "", "", "ja-Jpan", "ja-JP"},
		{"", "", "", "de-AT", "de-DE"},
		{"", "", "", "es-419", "es-ES"},
		{"", "", "", "ru-KZ", "ru-RU"},
		{"", "", "", "it-IT, ja;q=0, *;q=1, fr-CA;q=0.8, zh;q=0.3", "fr-FR"},
		{"", "", "", "de;q=0.4, es;q=0.7, ru;q=0.7", "es-ES"},
		{"", "", "", "en;q=1.2, ja;q=bogus,ru;q=0", "zh-CN"},
		{"zh-HK", "ru", "en", "fr", "zh-TW"},
		{"invalid", "fr-CA", "ru", "es", "fr-FR"},
		{"", "", "de-CH", "es", "de-DE"},
		{"invalid", "english", "zz", "ja", "ja-JP"},
	} {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/email-code?locale="+tc.query, nil)
		req.Header.Set("X-MCMods-Locale", tc.header)
		req.Header.Set("Accept-Language", tc.accept)
		if got := mailLocale(req, tc.payload); got != tc.want {
			t.Errorf("%+v got %s", tc, got)
		}
	}
	for _, path := range []string{"/api/v1/admin/config/mail/test", "/api/v1/admin/mail/test", "/api/v1/auth/email-code", "/api/v1/auth/password/forgot"} {
		server := &Server{mux: http.NewServeMux()}
		server.routes()
		if _, pattern := server.mux.Handler(httptest.NewRequest(http.MethodPost, path, nil)); pattern == "" {
			t.Errorf("%s missing", path)
		}
	}
}

func sampleNotification(t *testing.T, locale string) notificationEvent {
	t.Helper()
	name := "Emerald Valley"
	if locale == "zh-CN" {
		name = "翡翠山谷"
	}
	values := map[string]string{"pack_name": name, "minecraft_version": "1.21.4", "loader": "Fabric 0.16.10", "exported": "42", "dependencies": "8", "skipped": "2"}
	rendered, err := renderNotificationTemplateForLocale(defaultNotificationTemplateConfig(), locale, "modpack_export_completed_with_skips", values)
	if err != nil {
		t.Fatal(err)
	}
	return notificationEvent{Kind: "system", TemplateKey: rendered.Key, TemplateValues: rendered.Values, Title: rendered.Title, Body: rendered.Body, Data: map[string]any{"url": "/user?section=favorites&exportTask=pack00241"}}
}

func TestSystemMailAllLocales(t *testing.T) {
	// Optional, local-only snapshots of the production templates. No SMTP,
	// database or real recipient information is needed to inspect the layout.
	dir := os.Getenv("MCMODS_MAIL_PREVIEW_DIR")
	if dir != "" {
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
	}
	seen := make(map[string]string)
	when := time.Date(2026, 12, 29, 16, 15, 20, 0, time.FixedZone("CST", 8*3600))
	for _, locale := range systemLocales {
		for _, kind := range []string{"login", "register", "reset", "test", "notification"} {
			id := kind + "-" + locale
			var msg mailer.Message
			var err error
			switch kind {
			case "test":
				msg, err = smtpTestEmail(locale, "", "admin@example.test", when)
			case "notification":
				msg, err = notificationEmail(locale, "", "https://mcmods.cn", sampleNotification(t, locale))
			default:
				msg, err = verificationEmail(locale, "", kind, "028461")
			}
			if err != nil {
				t.Fatalf("%s: %v", id, err)
			}
			for _, field := range []string{msg.Subject, msg.TextBody, msg.HTMLBody} {
				if previous, ok := seen[field]; ok {
					t.Errorf("%s repeats a field from %s", id, previous)
				}
				seen[field] = id
				if !strings.Contains(field, "MCMods-cn") || strings.Contains(field, "%!") {
					t.Errorf("invalid %s field", id)
				}
			}
			if !strings.Contains(msg.HTMLBody, `<html lang="`+locale+`">`) || strings.Contains(msg.HTMLBody, "<img") || strings.Contains(msg.HTMLBody, "#ZgotmplZ") {
				t.Errorf("%s invalid markup", id)
			}
			check := func(values ...string) {
				t.Helper()
				for _, value := range values {
					if value == "" || !strings.Contains(msg.TextBody, value) || !strings.Contains(html.UnescapeString(msg.HTMLBody), value) {
						t.Errorf("%s missing content %q", id, value)
					}
				}
			}
			check(mailFooter.forLocale(locale))
			switch kind {
			case "test":
				check(mailTest.forLocale(locale), testMailHeading.forLocale(locale), testMailBody.forLocale(locale), mailSentAt.forLocale(locale), mailRecipient.forLocale(locale), "admin@example.test", "2026-12-29 08:15:20 UTC")
				if !strings.Contains(msg.Subject, testMailSubject.forLocale(locale)) {
					t.Errorf("%s bad subject", id)
				}
			case "notification":
				event := sampleNotification(t, locale)
				check(mailNotification.forLocale(locale), event.Title, mailAction.forLocale(locale), "https://mcmods.cn/user?section=favorites&exportTask=pack00241", "Fabric 0.16.10")
				check(strings.Split(event.Body, "\n")...)
				if !strings.Contains(msg.Subject, event.Title) || strings.Count(msg.HTMLBody, `href="https://mcmods.cn/user?section=favorites&amp;exportTask=pack00241"`) != 2 {
					t.Errorf("%s bad subject or links", id)
				}
			default:
				check(mailSecurity.forLocale(locale), verificationHeadings[kind].forLocale(locale), verificationInstructions[kind].forLocale(locale), verificationSafety.forLocale(locale), "028461", "10")
				if !strings.Contains(msg.Subject, verificationSubjects[kind].forLocale(locale)) || strings.Contains(msg.Subject, "028461") || strings.Count(msg.TextBody, "028461") != 1 || strings.Count(msg.HTMLBody, "028461") != 1 {
					t.Errorf("%s bad code or subject", id)
				}
			}
			if dir != "" {
				if kind == "login" {
					id = "verify-" + locale
				}
				if err := os.WriteFile(filepath.Join(dir, id+".html"), []byte(msg.HTMLBody), 0644); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
}

func TestAllNotificationTemplatesInMail(t *testing.T) {
	config := defaultNotificationTemplateConfig()
	for _, def := range config.Templates {
		values := map[string]string{}
		for _, key := range def.Variables {
			values[key] = "Sample & <" + key + ">"
		}
		for _, locale := range systemLocales {
			r, err := renderNotificationTemplateForLocale(config, locale, def.Code, values)
			if err != nil {
				t.Fatalf("%s %s: %v", def.Code, locale, err)
			}
			event := notificationEvent{TemplateKey: def.Code, TemplateValues: r.Values, Title: r.Title, Body: r.Body}
			msg, err := notificationEmail(locale, "Example", "https://site.test", event)
			if err != nil || r.Locale != locale || !strings.Contains(msg.Subject, r.Title) || strings.Contains(msg.HTMLBody, "Sample & <") {
				t.Errorf("%s %s failed to render: %v", def.Code, locale, err)
			}
			for _, content := range append(strings.Split(r.Body, "\n"), r.Title, mailAction.forLocale(locale)) {
				if !strings.Contains(msg.TextBody, content) || !strings.Contains(html.UnescapeString(msg.HTMLBody), content) {
					t.Errorf("%s %s missing %q", def.Code, locale, content)
				}
			}
		}
	}
}

func TestMailEscapingAndOriginBoundary(t *testing.T) {
	const attack = `<script>alert(1)</script><a href="javascript:alert(2)">go</a>`
	const origin = "https://example.test"
	event := notificationEvent{Title: attack, Body: "First\r\n\r\n" + attack + "\nLast", Data: map[string]any{"targetLabel": attack, "url": "/mods/42?q=one&mode=two", "privateNote": "internal-only"}}
	msg, err := notificationEmail("fr-CA", attack, origin, event)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(msg.HTMLBody, "<script") || strings.Contains(msg.HTMLBody, `href="javascript:`) || strings.Contains(msg.HTMLBody, "internal-only") || strings.Count(msg.HTMLBody, "&lt;script&gt;") < 5 || !strings.Contains(msg.HTMLBody, `lang="fr-FR"`) || !strings.Contains(msg.TextBody, "First\n\n"+attack+"\n\nLast") {
		t.Fatal("unescaped or lost user content")
	}
	for _, origin := range []string{"", "data:text/html,xx", "javascript:alert(1)", "//evil.test", "http:///x", "https://a@evil.test", "https://evil.test/redirect", "https://evil.test?next=x", "https://evil.test/#x", "https://evil.test\r\n"} {
		if got := notificationActionURL(origin, event); got != "" {
			t.Errorf("origin %q yielded %q", origin, got)
		}
	}
	for _, unsafe := range []string{"javascript:alert(1)", "JaVaScript:alert(1)", "file:///tmp/x", "data:text/html,<b>", "//evil.test/path", "https://evil.test", "https://example.test@evil.test", "/\\evil.test", "/%5cevil.test", "/%2Fevil.test", "/mods/a\r\nTo: x", "/mods/%0afoo", "http://example.test/other"} {
		event.Data["url"] = unsafe
		msg, err = notificationEmail("zh-CN", "Test", origin, event)
		if err != nil || strings.Contains(msg.HTMLBody, `href="`) || strings.Contains(msg.HTMLBody, "#ZgotmplZ") || strings.Contains(msg.TextBody, "前往查看") {
			t.Errorf("unsafe action %q, %v", unsafe, err)
		}
	}
	for _, tc := range []struct{ key, kind, path, want string }{
		{"", "", "", "/messages"},
		{"direct_message_email", "", "", "/messages?tab=chats"},
		{"new_follower", "new_follower", "", "/messages?kind=new_follower"},
		{"comment_reply", "reply_mention", "/comments/a", "/comments/a"},
		{"review_completed", "system", "http://localhost:3000/news/1#top", "/news/1#top"},
	} {
		const base = "http://localhost:3000"
		got := notificationActionURL(base+"/", notificationEvent{TemplateKey: tc.key, Kind: tc.kind, Data: map[string]any{"url": tc.path}})
		if got != base+tc.want {
			t.Errorf("target %+v -> %q", tc, got)
		}
	}
	for _, bad := range []string{"12345", "1234567", "<1234>", "１２３４５６"} {
		if _, err = verificationEmail("en-US", "Site", "login", bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	if _, err = verificationEmail("en-US", "Site", "bogus", "123456"); err == nil {
		t.Error("unknown purpose")
	}
}

func TestMailLegacyNotificationCopiesAndExplicitEdits(t *testing.T) {
	for key, text := range legacyNotificationSources {
		locale := "ja-JP"
		if key[1] == "zh-CN" {
			locale = "zh-TW"
		}
		template := notificationTemplateDefinition{Code: key[0], Translations: map[string]localizedNotificationTemplate{locale: text}}
		for _, format := range []int{1, 2} {
			raw, err := json.Marshal(map[string]any{"localeFormat": format, "templates": []notificationTemplateDefinition{template}})
			if err != nil {
				t.Fatal(err)
			}
			config, err := decodeTemplateConfig(raw)
			if err != nil {
				t.Fatal(err)
			}
			_, selected, got, err := selectNotificationTemplateForLocale(config, locale, key[0])
			if err != nil || selected != locale || (got == text) != (format == 2) {
				t.Errorf("legacy source %v format %d -> %s %+v err=%v", key, format, selected, got, err)
			}
		}
	}
}

func TestMailLocalizedAnnouncementAndReview(t *testing.T) {
	for _, locale := range systemLocales {
		const title, body = "Site maintenance", "A custom announcement."
		msg, err := notificationEmail(locale, "Example", "", notificationEvent{Title: title, Body: body})
		if err != nil || !strings.Contains(msg.Subject, mailNotification.forLocale(locale)+" · "+title) || !strings.Contains(msg.TextBody, body) || strings.Contains(msg.HTMLBody, "href=") {
			t.Errorf("%s announcement lost its title, original content or link boundary", locale)
		}
		for status, label := range mailReviewStates {
			event := notificationEvent{TemplateKey: "review_completed", Title: "Review", Body: "Example", Data: map[string]any{"reviewStatus": status}}
			msg, err = notificationEmail(locale, "Example", "https://example.test", event)
			if err != nil || !strings.Contains(msg.TextBody, mailReviewLabel.forLocale(locale)) || !strings.Contains(html.UnescapeString(msg.HTMLBody), label.forLocale(locale)) {
				t.Errorf("review state %s missing for %s", status, locale)
			}
		}
	}
}

func TestMailLocalizedFailureReasons(t *testing.T) {
	for _, tc := range []struct {
		code, field string
		reasons     map[string]systemText
	}{
		{"mod_import_failure", "error", importFailureReasons},
		{"blueprint_conversion_failure", "error", blueprintFailureReasons},
		{"modpack_export_failed", "reason", exportFailureReasons},
	} {
		for _, locale := range systemLocales {
			for key, text := range tc.reasons {
				values := map[string]string{tc.field: key, "stage": "processing"}
				localizeNotificationValues(tc.code, locale, values)
				got := values[tc.field]
				if got == "" || got != text.forLocale(locale) || (locale != "en-US" && got == text.enUS) {
					t.Errorf("%s %s failed to localize %q", tc.code, locale, key)
				}
				if tc.field == "reason" && (got == key || (locale != "en-US" && values["stage"] == "processing")) {
					t.Errorf("raw export diagnostic in %s: %v", locale, values)
				}
			}
		}
	}
	values := map[string]string{"reason": "TASK_LOAD_FAILED", "name": "{name}"}
	localizeNotificationValues("review_rejected", "ru-RU", values)
	if values["reason"] != "TASK_LOAD_FAILED" || values["name"] != "{name}" {
		t.Fatal("reviewer text was changed")
	}
}
