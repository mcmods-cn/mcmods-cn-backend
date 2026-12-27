package httpapi

import (
	"bytes"
	"encoding/json"
	"maps"
	"net/http"
	"slices"
	"testing"

	"mcmods-cn-backend/internal/security"
)

func TestKnownSettingFieldsDistinguishNullFromAbsent(t *testing.T) {
	for _, tc := range []struct {
		name, raw string
		config    any
	}{
		{"profile", `{"signatureMaxBytes":null}`, &profileConfigPayload{SignatureMaxBytes: 256}},
		{"markdown", `{"CORE":null}`, &markdownConfigPayload{Core: true}},
		{"brand", `{"siteName":null}`, &siteGeneralConfig{SiteName: "MCMods"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := decodeOptionalSetting([]byte(tc.raw), nil, tc.name, tc.config); err == nil {
				t.Fatal("an explicit null was treated as a missing field")
			}
		})
	}
	value := defaultMarkdownConfig()
	if err := decodeOptionalSetting([]byte(`{"core":false,"futureOption":null}`), nil, markdownConfigSettingKey, &value); err != nil || value.Core || value.TabSize != defaultMarkdownConfig().TabSize {
		t.Fatalf("valid false, missing and unknown setting fields: core=%v tabSize=%d err=%v", value.Core, value.TabSize, err)
	}
	label := "saved"
	nullable := struct {
		Label *string `json:"label"`
	}{Label: &label}
	if err := decodeOptionalSetting([]byte(`{"label":null}`), nil, "optional", &nullable); err != nil || nullable.Label != nil {
		t.Fatalf("nullable setting field: %v", err)
	}
}

func TestGeneralSettingsSaveReceiptIntegration(t *testing.T) {
	f := newTEST013Fixture(t)
	grantTEST044Permissions(t, f.ctx, f.db, f.userIDs[f.editor], "admin.config.write")
	const write = "/api/v1/admin/config/general"
	read := func() siteGeneralConfig {
		t.Helper()
		return decodeTEST022Data[siteGeneralConfig](t, f.require(t, "", http.MethodGet, "/api/v1/site/config", nil, http.StatusOK))
	}
	// Exercise the wire format used by the browser, including the very first save.
	initial := read()
	if initial.Revision < 1 {
		t.Fatalf("missing initial revision: %+v", initial)
	}
	missing := f.require(t, f.editor, http.MethodPut, write, map[string]string{"siteName": "Unversioned", "logoUrl": ""}, http.StatusBadRequest)
	if !bytes.Contains(missing, []byte("SITE_REVISION_REQUIRED")) || read() != initial {
		t.Fatal("an unversioned write must be rejected without changing the site")
	}
	save := func(revision int64, name string) siteGeneralConfig {
		t.Helper()
		payload := map[string]any{"revision": revision, "siteName": "  " + name + "  ", "logoUrl": ""}
		saved := decodeTEST022Data[siteGeneralConfig](t, f.require(t, f.editor, http.MethodPut, write, payload, http.StatusOK))
		if saved.Revision != revision+1 || saved.SiteName != name || saved != read() {
			t.Fatalf("inconsistent site settings receipt for revision %d: %+v", revision, saved)
		}
		return saved
	}
	first := save(initial.Revision, "Maple")
	stale := f.require(t, f.editor, http.MethodPut, write, initial, http.StatusConflict)
	var conflict struct {
		Code    string            `json:"code"`
		Details siteGeneralConfig `json:"details"`
	}
	if err := json.Unmarshal(stale, &conflict); err != nil || conflict.Code != "SITE_GENERAL_CONFLICT" || conflict.Details != first || read() != first {
		t.Fatalf("stale editor cannot recover the current revision: %s", stale)
	}
	save(first.Revision, "Maple Library")
}

func TestAdminSettingsPanelsReadIndependentlyAndPreserveUnreadableSettingsIntegration(t *testing.T) {
	f := newTEST013Fixture(t)
	grantTEST044Permissions(t, f.ctx, f.db, f.userIDs[f.editor], "admin.config.read", "admin.config.write")
	const root = "/api/v1/admin/config"
	for _, panel := range []string{"/auth", "/mail", "/profile", "/markdown", "/features"} {
		f.require(t, f.denied, http.MethodGet, root+panel, nil, http.StatusForbidden)
		f.require(t, f.editor, http.MethodGet, root+panel, nil, http.StatusOK)
	}
	// Simulate two unreadable stored configurations in this fixture's own DB.
	// These failure responses must never supply fallbacks to an edit form.
	if _, err := f.db.Exec(f.ctx, `insert into system_settings(key,value) values
		('markdown.rendering','{"tabSize":"unavailable"}'),('profile.config','null')
		on conflict(key) do update set value=excluded.value`); err != nil {
		t.Fatal(err)
	}
	snapshot := func() string {
		t.Helper()
		var result string
		if err := f.db.QueryRow(f.ctx, `select jsonb_object_agg(key,value)::text from system_settings
			where key in ('markdown.rendering','profile.config')`).Scan(&result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	before := snapshot()
	for _, panel := range []struct {
		path string
		body any
	}{{"/markdown", defaultMarkdownConfig()}, {"/profile", profileSettingInput(t, f, defaultProfileConfig().SignatureMaxBytes)}} {
		f.require(t, f.editor, http.MethodGet, root+panel.path, nil, http.StatusServiceUnavailable)
		f.require(t, f.editor, http.MethodPut, root+panel.path, panel.body, http.StatusServiceUnavailable)
	}
	if after := snapshot(); after != before {
		t.Fatal("a failed read allowed default settings to replace the stored values")
	}
	assertUnavailableModules(t, f.require(t, f.editor, http.MethodGet, root, nil, 200), "markdown", "profile")
	f.require(t, f.editor, http.MethodGet, root+"/auth", nil, http.StatusOK)
	mail := f.require(t, f.editor, http.MethodGet, root+"/mail", nil, http.StatusOK)
	if bytes.Contains(mail, []byte(`"password":`)) {
		t.Fatal("mail form must receive only the redacted configuration")
	}
	f.require(t, f.editor, http.MethodGet, root+"/features", nil, http.StatusOK)
	f.require(t, "", http.MethodGet, "/api/v1/site/config", nil, http.StatusOK)
	if _, err := f.db.Exec(f.ctx, `insert into system_settings(key,value) values('site.general','null')
		on conflict(key) do update set value=excluded.value`); err != nil {
		t.Fatal(err)
	}
	f.require(t, "", http.MethodGet, "/api/v1/site/config", nil, http.StatusServiceUnavailable)
	f.require(t, f.editor, http.MethodPut, root+"/general", defaultSiteGeneralConfig(), http.StatusServiceUnavailable)
	f.require(t, f.editor, http.MethodGet, root+"/mail", nil, http.StatusOK)
	var unchanged bool
	if err := f.db.QueryRow(f.ctx, `select value='null'::jsonb from system_settings where key='site.general'`).Scan(&unchanged); err != nil || !unchanged {
		t.Fatalf("unreadable site settings were overwritten: %v", err)
	}
	for _, panel := range []struct {
		key, raw, read, write string
		replacement           any
	}{
		{profileConfigSettingKey, `{"signatureMaxBytes":null}`, root + "/profile", root + "/profile", profileSettingInput(t, f, defaultProfileConfig().SignatureMaxBytes)},
		{markdownConfigSettingKey, `{"core":null}`, root + "/markdown", root + "/markdown", defaultMarkdownConfig()},
		{siteGeneralSettingKey, `{"siteName":null}`, "/api/v1/site/config", root + "/general", defaultSiteGeneralConfig()},
	} {
		if _, err := f.db.Exec(f.ctx, `update system_settings set value=$2::jsonb where key=$1`, panel.key, panel.raw); err != nil {
			t.Fatal(err)
		}
		f.require(t, f.editor, http.MethodGet, panel.read, nil, http.StatusServiceUnavailable)
		f.require(t, f.editor, http.MethodPut, panel.write, panel.replacement, http.StatusServiceUnavailable)
		var preserved bool
		if err := f.db.QueryRow(f.ctx, `select value=$2::jsonb from system_settings where key=$1`, panel.key, panel.raw).Scan(&preserved); err != nil || !preserved {
			t.Fatalf("%s: unreadable field was overwritten: %v", panel.key, err)
		}
	}
	fallback := decodeTEST022Data[markdownConfigPayload](t, f.require(t, "", http.MethodGet, "/api/v1/markdown/config", nil, http.StatusOK))
	if fallback != defaultMarkdownConfig() {
		t.Fatal("public renderer lost its safe fallback")
	}
	if _, err := f.db.Exec(f.ctx, `update system_settings set value='{}'::jsonb
		where key in ('markdown.rendering','profile.config')`); err != nil {
		t.Fatal(err)
	}
	want := profileConfigPayload{SignatureMaxBytes: 160}
	f.require(t, f.editor, http.MethodPut, root+"/profile", profileSettingInput(t, f, want.SignatureMaxBytes), http.StatusOK)
	got := decodeTEST022Data[profileConfigPayload](t, f.require(t, f.editor, http.MethodGet, root+"/profile", nil, http.StatusOK))
	if got != want {
		t.Fatalf("recovered profile setting=%v want=%v", got, want)
	}
}

func TestServerSettingsDistinguishUnconfiguredFromUnreadableIntegration(t *testing.T) {
	f := newTEST013Fixture(t)
	grantTEST044Permissions(t, f.ctx, f.db, f.userIDs[f.editor], "admin.config.read", "admin.config.write")
	grantTEST044Permissions(t, f.ctx, f.db, f.userIDs[f.denied], "admin.config.read")
	const adminPath = "/api/v1/admin/server-settings"
	const publicPath = "/api/v1/servers/settings"
	defaults := defaultServerCatalogSettings()
	got := decodeTEST022Data[serverCatalogSettings](t, f.require(t, f.denied, http.MethodGet, adminPath, nil, http.StatusOK))
	if got != defaults {
		t.Fatalf("unconfigured settings = %+v, want %+v", got, defaults)
	}
	f.require(t, f.denied, http.MethodPut, adminPath, defaults, http.StatusForbidden)

	store := func(t *testing.T, raw string) {
		t.Helper()
		if _, err := f.db.Exec(f.ctx, `insert into system_settings(key,value) values($1,$2::jsonb)
			on conflict(key) do update set value=excluded.value`, serverSettingsKey, raw); err != nil {
			t.Fatal(err)
		}
	}
	store(t, `{"maxProofFiles":8,"historyDays":35}`)
	want := defaults
	want.MaxProofFiles = 8
	want.HistoryDays = 35
	got = decodeTEST022Data[serverCatalogSettings](t, f.require(t, f.editor, http.MethodGet, adminPath, nil, http.StatusOK))
	public := decodeTEST022Data[serverSubmissionSettings](t, f.require(t, "", http.MethodGet, publicPath, nil, http.StatusOK))
	if got != want || public.serverCatalogSettings != want {
		t.Fatalf("stored settings = %+v/%+v, want %+v", got, public.serverCatalogSettings, want)
	}

	for _, test := range []struct{ name, raw string }{
		{"wrong_type", `{"maxProofFiles":"unknown","historyDays":35}`},
		{"null_field", `{"historyDays":null}`},
		{"out_of_range", `{"historyDays":0}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			store(t, test.raw)
			f.require(t, f.editor, http.MethodGet, adminPath, nil, http.StatusServiceUnavailable)
			f.require(t, "", http.MethodGet, publicPath, nil, http.StatusServiceUnavailable)
			f.require(t, f.editor, http.MethodPut, adminPath, defaults, http.StatusServiceUnavailable)
			var preserved bool
			if err := f.db.QueryRow(f.ctx, `select value=$2::jsonb from system_settings where key=$1`,
				serverSettingsKey, test.raw).Scan(&preserved); err != nil || !preserved {
				t.Fatalf("unreadable server settings were overwritten: %v", err)
			}
		})
	}
	store(t, `{}`)
	f.require(t, f.editor, http.MethodPut, adminPath, want, http.StatusOK)
	got = decodeTEST022Data[serverCatalogSettings](t, f.require(t, f.editor, http.MethodGet, adminPath, nil, http.StatusOK))
	if got != want {
		t.Fatalf("recovered settings = %+v, want %+v", got, want)
	}
}

func TestAdminAggregateIncludesOnlyAuthorizedServiceConfigurationIntegration(t *testing.T) {
	f := newTEST013Fixture(t)
	const path = "/api/v1/admin/config"
	actor := f.userIDs[f.editor]
	grantTEST044Permissions(t, f.ctx, f.db, actor, "admin.config.read")
	check := func(wantAI, wantOSS bool) {
		t.Helper()
		data := decodeTEST022Data[map[string]json.RawMessage](t, f.require(t, f.editor, http.MethodGet, path, nil, http.StatusOK))
		_, ai := data["ai"]
		_, oss := data["oss"]
		if ai != wantAI || oss != wantOSS {
			t.Fatalf("configuration fields: ai=%v, oss=%v, want %v/%v", ai, oss, wantAI, wantOSS)
		}
		var auth struct {
			RequireEmailVerification bool
			PasswordMinLength        int
			ReservedUsernames        []string
		}
		if err := json.Unmarshal(data["auth"], &auth); err != nil || !auth.RequireEmailVerification || auth.PasswordMinLength != security.MinPasswordBytes || !slices.Equal(auth.ReservedUsernames, slices.Sorted(maps.Keys(reservedUsernames))) {
			t.Fatal("reported registration policy differs from registration validation", err)
		}
	}
	check(false, false)
	if _, err := f.db.Exec(f.ctx, "insert into system_settings(key,value) values('ai.config','null') on conflict(key) do update set value=excluded.value"); err != nil {
		t.Fatal(err)
	}
	check(false, false)
	grantTEST044Permissions(t, f.ctx, f.db, actor, "oss.read")
	check(false, true)
	grantTEST044Permissions(t, f.ctx, f.db, actor, "ai.read")
	assertUnavailableModules(t, f.require(t, f.editor, http.MethodGet, path, nil, 200), "ai")
	if _, err := f.db.Exec(f.ctx, "delete from system_settings where key='ai.config'"); err != nil {
		t.Fatal(err)
	}
	check(true, true)
}

func assertUnavailableModules(t *testing.T, raw []byte, modules ...string) {
	t.Helper()
	data := decodeTEST022Data[map[string]json.RawMessage](t, raw)
	var status map[string]string
	if json.Unmarshal(data["moduleStatus"], &status) != nil || data["auth"] == nil {
		t.Fatalf("missing module status or independent configuration")
	}
	for _, k := range modules {
		if status[k] != "unavailable" || data[k] != nil {
			t.Fatalf("unsafe fallback for %s", k)
		}
	}
}

func profileSettingInput(t *testing.T, f test013Fixture, size int) map[string]any {
	t.Helper()
	var rev int64
	if err := f.db.QueryRow(f.ctx, `select coalesce((select revision from system_settings where key=$1),0)`, profileConfigSettingKey).Scan(&rev); err != nil {
		t.Fatal(err)
	}
	return map[string]any{"expectedRevision": rev, "signatureMaxBytes": size}
}
