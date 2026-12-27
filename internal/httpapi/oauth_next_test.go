package httpapi

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestNormalizeOAuthNext(t *testing.T) {
	t.Parallel()
	valid := []string{"", "/", "/skins", "/skins/upload?kind=skin#editor", "/zh-CN/users/me"}
	for _, value := range valid {
		value := value
		t.Run("valid_"+value, func(t *testing.T) {
			got, ok := normalizeOAuthNext(value)
			if !ok || got != value {
				t.Fatalf("normalizeOAuthNext(%q) = %q, %v", value, got, ok)
			}
		})
	}
	invalid := []string{"https://evil.example", "//evil.example", `\\evil.example`, `/\\evil.example`, "/%5cevil.example", "skins"}
	for _, value := range invalid {
		value := value
		t.Run("invalid_"+value, func(t *testing.T) {
			if got, ok := normalizeOAuthNext(value); ok || got != "" {
				t.Fatalf("normalizeOAuthNext(%q) = %q, %v", value, got, ok)
			}
		})
	}
}

func TestOAuthNextFromRequest(t *testing.T) {
	f := newTEST013Fixture(t)
	s := f.origin.Config.Handler.(*Server)
	request := httptest.NewRequestWithContext(f.ctx, http.MethodGet, "/callback", nil)
	next := "/skins/upload?kind=cape"
	state, err := randomState()
	if err != nil {
		t.Fatal(err)
	}
	cfg := oauthProviderConfig{ClientID: "first"}
	out := httptest.NewRecorder()
	if !s.saveOAuthFlow(out, request, "github", cfg, state, oauthFlow{next: next}) {
		t.Fatal(out.Body)
	}
	request.AddCookie(out.Result().Cookies()[0])
	if got, e := s.takeOAuthFlow(httptest.NewRecorder(), request, "github", cfg, state, false); e != nil || got.next != next || got.bind != nil || got.choice != nil {
		t.Fatalf("next=%q err=%v", got.next, e)
	}
}
