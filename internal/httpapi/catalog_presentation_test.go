package httpapi

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestCatalogCardLocaleOrder(t *testing.T) {
	for _, tc := range []struct{ query, cookie, header, want string }{
		{"?locale=ja-JP", "zh-TW", "en-US", "ja-JP"},
		{"", "zh-Hant", "fr-FR", "zh-TW"},
		{"", "unknown", "fr-FR,fr;q=0.8", "fr-FR"},
		{"", "", "it-IT,de-DE;q=0.2,es-ES;q=0.9", "es-ES"},
		{"", "", "ja;q=0, fr-CA;q=0.3", "fr-FR"},
		{"?locale=bad", "", "", ""},
		{"?locale=" + strings.Repeat("ja-", 24) + "JP", "", "", ""},
		{"", "", "", ""},
	} {
		req := httptest.NewRequest("GET", "/api/v1/mods"+tc.query, nil)
		if tc.cookie != "" {
			req.AddCookie(&http.Cookie{Name: "mcmods-ui-locale", Value: tc.cookie})
		}
		req.Header.Set("Accept-Language", tc.header)
		if got := catalogCardLocale(req); got != tc.want {
			t.Errorf("%+v returned %q", tc, got)
		}
	}
}
