package httpapi

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
)

func TestSiteFilingNormalization(t *testing.T) {
	legacy, err := decodeSiteGeneralSetting([]byte(`{"siteName":" Legacy ","revision":8}`), nil)
	if err != nil || legacy.forDisplay() != (siteGeneralConfig{Revision: 8, SiteName: "Legacy"}) {
		t.Fatalf("legacy settings: %+v %v", legacy, err)
	}
	c := siteGeneralConfig{SiteName: "Brand", ICPNumber: "  备案号  ", PublicSecurityNumber: "  " + strings.Repeat("备", 128)}
	if err := normalizeSiteGeneralConfig(&c); err != nil || c.ICPNumber != "备案号" || c.PublicSecurityNumber != strings.Repeat("备", 128) {
		t.Fatalf("filing normalization: %+v %v", c, err)
	}
	if c.forDisplay().ICPURL != "https://beian.miit.gov.cn/" || c.forDisplay().PublicSecurityURL != "https://beian.mps.gov.cn/" || c.ICPURL != "" || c.PublicSecurityURL != "" {
		t.Fatal("expected display-only filing defaults")
	}
	for _, good := range []string{"https://filing.example:8443/check?x=y#result", "https://[::1]/", "https://127.0.0.1/file"} {
		c.ICPURL = "  " + good + "  "
		if err := normalizeSiteGeneralConfig(&c); err != nil || c.ICPURL != good {
			t.Errorf("valid URL %q: %v", good, err)
		}
	}
	for _, bad := range []string{
		"javascript:alert(1)", "data:text/html,<svg>", "http://beian.example", "//example.com",
		"https:/relative", "https://", "https://:443", "https://bad..example", "https://-bad.example",
		"https://user:pass@site.example", "https://example.com:65536", "https://example.com:",
		"https://example.com\n", "https://example.com/\tpath", "https://example.com/%0d%0a",
		"https://example.com\\@evil.example", "https://example.com/unsafe path", "https://[bad]/",
		"https://999.999.999.999/", "https://a" + strings.Repeat("/x", 1020),
	} {
		c := siteGeneralConfig{SiteName: "Brand", PublicSecurityURL: bad}
		if !errors.Is(normalizeSiteGeneralConfig(&c), errInvalidFiling) {
			t.Errorf("unsafe link accepted: %.60q", bad)
		}
	}
	for _, field := range []string{"icpNumber", "publicSecurityNumber"} {
		raw, _ := json.Marshal(map[string]string{field: strings.Repeat("备", 129)})
		if _, err := decodeSiteGeneralSetting(raw, nil); !errors.Is(err, errSiteSettingsUnavailable) {
			t.Fatalf("oversized stored %s accepted: %v", field, err)
		}
	}
	if _, err := decodeSiteGeneralSetting([]byte(`{"icpUrl":"javascript:alert(1)"}`), nil); !errors.Is(err, errSiteSettingsUnavailable) {
		t.Fatalf("unsafe stored link: %v", err)
	}
}

func TestSiteFilingsRevisionIntegration(t *testing.T) {
	f := newTEST013Fixture(t)
	grantTEST044Permissions(t, f.ctx, f.db, f.userIDs[f.editor], "admin.config.write")
	const write = "/api/v1/admin/config/general"
	read := func() siteGeneralConfig {
		t.Helper()
		raw := f.require(t, "", http.MethodGet, "/api/v1/site/config", nil, 200)
		data := decodeTEST022Data[map[string]any](t, raw)
		for _, field := range []string{"icpNumber", "icpUrl", "publicSecurityNumber", "publicSecurityUrl"} {
			if _, ok := data[field].(string); !ok {
				t.Fatalf("missing string field %s: %s", field, raw)
			}
		}
		return decodeTEST022Data[siteGeneralConfig](t, raw)
	}
	current := read()
	if current != defaultSiteGeneralConfig() {
		t.Fatalf("first read %+v", current)
	}
	save := func(fields map[string]any, want siteGeneralConfig) {
		t.Helper()
		fields["siteName"], fields["revision"] = "Brand", current.Revision
		want.SiteName, want.Revision = "Brand", current.Revision+1
		saved := decodeTEST022Data[siteGeneralConfig](t, f.require(t, f.editor, http.MethodPut, write, fields, 200))
		if saved != want || read() != want {
			t.Fatalf("stored %+v, receipt %+v, want %+v", read(), saved, want)
		}
		current = saved
	}
	save(map[string]any{"icpNumber": "  京ICP备1号 "}, siteGeneralConfig{ICPNumber: "京ICP备1号", ICPURL: "https://beian.miit.gov.cn/"})
	var storedDefault bool
	if err := f.db.QueryRow(f.ctx, `select value->>'icpUrl'='' and value->>'publicSecurityNumber'='' and value->>'publicSecurityUrl'=''
		from system_settings where key='site.general'`).Scan(&storedDefault); err != nil || !storedDefault {
		t.Fatalf("display default overwrote unconfigured fields: %v", err)
	}
	stale := current
	want := siteGeneralConfig{ICPNumber: "京ICP备1号", ICPURL: "https://icp.example/check?id=1"}
	save(map[string]any{"icpUrl": " " + want.ICPURL + " "}, want)
	want.PublicSecurityNumber, want.PublicSecurityURL = "京公网安备2号", "https://beian.mps.gov.cn/"
	save(map[string]any{"publicSecurityNumber": " 京公网安备2号 "}, want)
	var conflict struct {
		Code    string            `json:"code"`
		Details siteGeneralConfig `json:"details"`
	}
	raw := f.require(t, f.editor, http.MethodPut, write, stale, 409)
	if json.Unmarshal(raw, &conflict) != nil || conflict.Code != "SITE_GENERAL_CONFLICT" || conflict.Details != current || read() != current {
		t.Fatalf("inconsistent conflict: %s", raw)
	}
	want.PublicSecurityURL = "https://police.example/2"
	save(map[string]any{"publicSecurityUrl": want.PublicSecurityURL}, want)
	save(map[string]any{"logoUrl": ""}, want) // Old form omits both filings.
	for _, bad := range []any{nil, 123, []string{"supplied"}} {
		f.require(t, f.editor, http.MethodPut, write, map[string]any{
			"revision": current.Revision, "siteName": "Rejected", "icpNumber": bad,
		}, 400)
		if read() != current {
			t.Fatal("invalid filing type changed settings")
		}
	}
	for _, field := range []string{"icpUrl", "publicSecurityUrl"} {
		for _, bad := range []string{" javascript:alert(1)", "data:text/plain,test", "https://bad.example/\n"} {
			raw := f.require(t, f.editor, http.MethodPut, write, map[string]any{
				"revision": current.Revision, "siteName": "Rejected", field: bad,
			}, 400)
			var failure apiResponse
			if json.Unmarshal(raw, &failure) != nil || failure.Code != "SITE_FILING_INVALID" || read() != current {
				t.Fatalf("invalid %s changed settings: %s", field, raw)
			}
		}
	}
	want.PublicSecurityNumber, want.PublicSecurityURL = "", ""
	save(map[string]any{"publicSecurityNumber": " ", "publicSecurityUrl": ""}, want)
	save(map[string]any{"icpNumber": ""}, siteGeneralConfig{})
}
