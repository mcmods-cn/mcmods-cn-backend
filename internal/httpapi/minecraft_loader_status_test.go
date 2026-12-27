package httpapi

import (
	"net/http"
	"reflect"
	"testing"
)

func requireAutomaticLoaders(t *testing.T, cfg minecraftVersionConfig, want string) {
	t.Helper()
	sources := map[string]string{
		"Fabric": fabricGameVersionsURL, "Forge": forgeMavenMetadataURL,
		"NeoForge": neoForgeMavenMetadataURL, "LiteLoader": liteLoaderVersionsURL,
	}
	for _, status := range cfg.LoaderSyncs {
		url, ok := sources[status.Code]
		if !ok || status.SourceURL != url || status.Status != want {
			t.Fatalf("unexpected status for %q: %+v, want %s from %q", status.Code, status, want, url)
		}
		delete(sources, status.Code)
	}
	if len(sources) != 0 {
		t.Fatalf("missing automatic loaders: %v", sources)
	}
}

func TestMinecraftLoaderStatusFollowsConfiguredSources(t *testing.T) {
	cfg := defaultMinecraftVersionConfig()
	requireAutomaticLoaders(t, cfg, "pending")
	for _, status := range cfg.LoaderSyncs {
		if _, ok := pendingArtifactLoader(cfg, status); ok || status.LastSyncedAt != "" || status.VersionCount != 0 {
			t.Fatalf("unverified default selection: %+v", status)
		}
	}
	cfg.Loaders = []minecraftLoaderOption{{Code: " fABric "}, {Code: "neoforge"}, {Code: "LiteLoader", Versions: []string{"1.12.2"}}, {Code: "custom"}}
	cfg.LoaderSyncs = []minecraftLoaderSyncStatus{
		{Code: "FABRIC", Status: "synced"}, // Historical empty manual save.
		{Code: "fabric", Status: "failed"},
		{Code: "NeoForge", Status: "failed", Error: "offline", LastSyncedAt: "2026-12-01T12:00:00Z", SourceURLs: []string{neoForgeMavenMetadataURL, neoForgeLegacyMetadataURL}},
		{Code: "Forge", Status: "synced"}, {Code: "custom", Status: "synced"},
	}
	got, err := normalizeMinecraftVersionDocument(cfg)
	if err != nil || len(got.LoaderSyncs) != 3 {
		t.Fatalf("normalized statuses: %+v, %v", got.LoaderSyncs, err)
	}
	for _, status := range got.LoaderSyncs {
		switch status.Code {
		case "Fabric", "LiteLoader":
			if _, ok := pendingArtifactLoader(got, status); ok || status.Status != "pending" || status.SourceURL == "" {
				t.Fatalf("bad pending status: %+v", status)
			}
		case "NeoForge":
			if status.Status != "failed" || status.Error != "offline" || status.LastSyncedAt == "" || len(status.SourceURLs) != 2 {
				t.Fatalf("lost provider history: %+v", status)
			}
		default:
			t.Fatalf("manual or removed loader: %+v", status)
		}
	}
	if again, err := normalizeMinecraftVersionDocument(got); err != nil || !reflect.DeepEqual(again, got) {
		t.Fatalf("normalization not stable: %+v, %v", again, err)
	}
}

func TestAdminMinecraftLoaderStatusIntegration(t *testing.T) {
	f := newTEST013Fixture(t)
	grantTEST044Permissions(t, f.ctx, f.db, f.userIDs[f.reviewer], "admin.config.read", "admin.config.write")
	const path = "/api/v1/admin/config/minecraft-versions"
	read := func() minecraftVersionConfig {
		return decodeTEST022Data[minecraftVersionConfig](t, f.require(t, f.reviewer, "GET", path, nil, 200))
	}
	f.require(t, f.denied, "GET", path, nil, 403)
	fresh := read()
	requireAutomaticLoaders(t, fresh, "pending")
	if _, err := f.db.Exec(f.ctx, `insert into system_settings(key,value) values($1,
		'{"versions":[{"code":"1.20.1","type":"release"}],"loaders":[{"code":"fAbRiC","versions":["1.20.1"]},
		{"code":"Forge","versions":[]},{"code":"NeoForge","versions":[]},{"code":"LiteLoader","versions":[]},{"code":"Custom","versions":[]}]}')`, minecraftVersionsSettingKey); err != nil {
		t.Fatal(err)
	}
	legacy := read()
	requireAutomaticLoaders(t, legacy, "pending")
	legacy.LoaderSyncs = []minecraftLoaderSyncStatus{{Code: "Custom", Status: "synced"}, {Code: "Fabric", Status: "synced", VersionCount: 1}}
	saved := decodeTEST022Data[minecraftVersionConfig](t, f.require(t, f.reviewer, "PUT", path, legacy, 200))
	requireAutomaticLoaders(t, saved, "pending")
	requireAutomaticLoaders(t, read(), "pending")
	if len(saved.Loaders) != 5 || saved.Loaders[4].Code != "custom" {
		t.Fatalf("lost manual loader: %+v", saved.Loaders)
	}
	// A truly fresh installation must perform discovery, even with synthetic
	// pending statuses and no updated_at row for the scheduler to query.
	if _, err := f.db.Exec(f.ctx, `delete from system_settings where key=$1`, minecraftVersionsSettingKey); err != nil {
		t.Fatal(err)
	}
	previous := minecraftVersionHTTPClient
	resetMinecraftSourceCacheForTest()
	t.Cleanup(func() { minecraftVersionHTTPClient = previous; resetMinecraftSourceCacheForTest() })
	minecraftVersionHTTPClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return test033MinecraftSourceResponse(r), nil
	})}
	if _, err := runMinecraftCatalogSync(f.ctx, f.db, true); err != nil {
		t.Fatal(err)
	}
	synced := read()
	requireAutomaticLoaders(t, synced, "synced")
	synced.LoaderSyncs = nil
	requireAutomaticLoaders(t, decodeTEST022Data[minecraftVersionConfig](t, f.require(t, f.reviewer, "PUT", path, synced, 200)), "synced")
	for _, code := range []string{"LiteLoader", "Forge"} {
		i := findMinecraftLoader(synced.Loaders, code)
		synced.Loaders[i].Versions = append(synced.Loaders[i].Versions, "1.21.1")
	}
	f.require(t, f.reviewer, "PUT", path, synced, 200)
	changed := read()
	for _, code := range []string{"LiteLoader", "Forge"} {
		status := findTEST033LoaderSync(t, changed.LoaderSyncs, code)
		if _, queued := pendingArtifactLoader(changed, status); queued != isMRPackLoader(code) || status.Status != "pending" {
			t.Fatalf("changed %s selection: status=%+v queued=%t", code, status, queued)
		}
	}
	public := decodeTEST022Data[minecraftVersionConfig](t, f.require(t, "", "GET", "/api/v1/minecraft/versions", nil, 200))
	if public.LoaderSyncs != nil || public.SourceURL != "" || public.LastSyncedAt != "" {
		t.Fatal("public picker exposed admin metadata")
	}
}
