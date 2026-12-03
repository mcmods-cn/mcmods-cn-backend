package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"mcmods-cn-backend/internal/antiabuse"
	"mcmods-cn-backend/internal/config"
	"mcmods-cn-backend/internal/querycache"
	"mcmods-cn-backend/internal/security"
)

func TestAdminTestMailRejectsInvalidRecipientBeforeSettingsRead(t *testing.T) {
	for _, to := range []string{"a@@example.test", "valid@example.test\r\n", "a@example.test, b@example.test"} {
		body, err := json.Marshal(testMailRequest{To: to})
		if err != nil {
			t.Fatal(err)
		}
		response := httptest.NewRecorder()
		(&Server{}).sendTestMail(response, httptest.NewRequest(http.MethodPost, "/api/v1/admin/mail/test", bytes.NewReader(body)))
		var result apiResponse
		if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil || response.Code != http.StatusBadRequest || result.Code != "HTTP_400" {
			t.Errorf("recipient %q: %d %s", to, response.Code, response.Body)
		}
	}
}

func TestBoundedPageLimitsRetainEndpointMultiplicity(t *testing.T) {
	for _, tc := range []struct {
		raw   string
		want  int
		valid bool
	}{
		{" \t", 50, true}, {"1", 1, true}, {" +010 ", 10, true}, {"100", 100, true}, {"101", 0, false}, {"-1", 0, false}, {"0", 0, false},
	} {
		got, valid := parsePageLimit(tc.raw, 50, 100)
		if got != tc.want || valid != tc.valid {
			t.Errorf("limit %q = %d, %t", tc.raw, got, valid)
		}
	}
	values := url.Values{"limit": {"7", "25"}}
	if _, err := parseProjectEditorApplicationPageRequest(values); err == nil {
		t.Fatal("editor applications accepted duplicate limit")
	}
	if page, err := parseNotificationPageRequest(values, 5); err != nil || page.Limit != 7 {
		t.Fatalf("notification limit=%d err=%v", page.Limit, err)
	}
}

func TestExpensiveReadScopesKeepCodesAndUserQuotas(t *testing.T) {
	s := &Server{antiAbuse: antiabuse.New(t.Context(), config.AntiAbuseConfig{Enabled: true}, nil, querycache.New(config.RedisConfig{}))}
	for _, tc := range []struct {
		scope, code string
		allow       func(http.ResponseWriter, *http.Request, string, int) bool
	}{
		{"mod-content", "MOD_CONTENT_READ_RATE_LIMIT", s.allowModContentRead},
		{"log-share", "LOG_SHARE_READ_RATE_LIMIT", s.allowLogShareRead},
	} {
		for _, user := range []int64{0, 42} {
			r := httptest.NewRequest(http.MethodGet, "/", nil)
			count := 1
			if user != 0 {
				r = r.WithContext(context.WithValue(r.Context(), claimsContextKey, security.Claims{Subject: user}))
				count = 2
			}
			for i := 0; i < count; i++ {
				if !tc.allow(httptest.NewRecorder(), r, tc.scope, 1) {
					t.Fatalf("%s user %d rejected attempt %d", tc.scope, user, i+1)
				}
			}
			w := httptest.NewRecorder()
			if tc.allow(w, r, tc.scope, 1) {
				t.Fatalf("%s exceeded quota", tc.scope)
			}
			var result apiResponse
			if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || w.Code != 429 || result.Code != tc.code || result.RetryAfter != 60 || w.Header().Get("Retry-After") != "60" {
				t.Fatalf("%s limit: %d %s", tc.scope, w.Code, w.Body)
			}
		}
	}
}
