package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
)

func TestW10CanonicalFieldsSurviveAutoAndReviewedPublication(t *testing.T) {
	for _, test := range []struct {
		kind  string
		input any
	}{
		{"list", []any{" one ", "two", "one"}}, {"list", []any{}}, {"reference-list", []any{"test:a", "test:b"}}, {"range", []any{-2., 4.}},
	} {
		field := modContentEntryTypeField{Type: test.kind}
		first, present, err := normalizeModContentFieldValue(field, test.input)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(first)
		var reviewed any
		if err = json.Unmarshal(raw, &reviewed); err != nil {
			t.Fatal(err)
		}
		for _, value := range []any{first, reviewed} {
			got, exists, err := normalizeModContentFieldValue(field, value)
			if err != nil || !reflect.DeepEqual(first, got) || exists != present {
				t.Fatalf("%s: %+v != %+v (%v)", test.kind, got, first, err)
			}
		}
	}
	for _, v := range []any{nil, []float64{3, 1}, []float64{1}, []float64{1, 2, 3}} {
		if _, _, err := normalizeModContentFieldValue(modContentEntryTypeField{Type: "range"}, v); err == nil {
			t.Fatalf("bad range accepted %v", v)
		}
	}
}
func TestW10LayoutDeltaRetainsOnlyChangedEntries(t *testing.T) {
	before := modContentLayoutEdit{Categories: []modContentLayoutCategoryEdit{{PublicID: "keep"}, {PublicID: "remove"}}, Resources: make([]modContentLayoutResourceEdit, 20000)}
	for i := range before.Resources {
		before.Resources[i] = modContentLayoutResourceEdit{ResourcePublicID: fmt.Sprintf("r%08d", i), Ordinal: i}
	}
	after := before
	after.Categories = before.Categories[:1]
	after.Resources = append([]modContentLayoutResourceEdit(nil), before.Resources...)
	after.Resources[34].Advancement = &modContentAdvancementLayoutEdit{X: 9}
	delta := layoutDelta(before, after, 77)
	raw, _ := json.Marshal(delta)
	if len(raw) > 700 || len(delta.Categories) != 0 || len(delta.RemovedCategories) != 1 || len(delta.Resources) != 1 || delta.Resources[0].Advancement.X != 9 || *delta.Generation != 77 {
		t.Fatalf("unexpected delta %d bytes", len(raw))
	}
	for _, locale := range []string{"en-US", "zh-CN", "zh-TW", "ja-JP", "es-ES", "fr-FR", "de-DE", "ru-RU"} {
		if got := systemCategoryLocale(locale); got != "zh-TW" && got != "en-US" && got != "zh-CN" {
			t.Fatalf("missing default %q", got)
		}
	}
	if !validSectionSearch("铜") || !validSectionSearch("铁锭") || validSectionSearch("ab") {
		t.Fatal("short query guard")
	}
}
func TestW10ConsistentProjectInputs(t *testing.T) {
	snapshot := perf020ModpackSnapshot("current-pack", 1)
	raw, _ := json.Marshal(snapshot)
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		t.Fatal(err)
	}
	delete(obj, "siteId")
	raw, _ = json.Marshal(obj)
	got, err := decodeModpackEdit(raw, "current-pack")
	if err != nil || got.SiteID != "current-pack" {
		t.Fatalf("omission: %q %v", got.SiteID, err)
	}
	for _, v := range []any{nil, "", "  ", "!"} {
		obj["siteId"] = v
		raw, _ = json.Marshal(obj)
		if _, err := decodeModpackEdit(raw, "current-pack"); err == nil || !strings.Contains(err.Error(), "siteId") {
			t.Fatalf("bad slug %v: %v", v, err)
		}
	}
	rows := []modLoaderCompatibilityPayload{{Loader: "Forge", Versions: []string{"1", "2"}}, {Loader: " forge ", Versions: []string{"2", "3"}}, {}}
	pairs, err := normalizeProjectCompatibility(rows)
	if err != nil || len(pairs) != 1 || len(pairs[0].Versions) != 3 {
		t.Fatal(pairs, err)
	}
	for i := 0; i < 501; i++ {
		rows[0].Versions = append(rows[0].Versions, fmt.Sprintf("v%d", i))
	}
	if _, err = normalizeProjectCompatibility(rows); err == nil {
		t.Fatal("truncated oversized matrix")
	}
	links := []modLinkPayload{{Type: "wiki", URL: "https://EXAMPLE.org/p"}, {Type: "wiki", URL: " https://example.org/p "}}
	if got, err := normalizeProjectLinks(links); err != nil || len(got) != 1 {
		t.Fatal(got, err)
	}
	links[1].Note = "conflict"
	if _, err = normalizeProjectLinks(links); err == nil {
		t.Fatal("ambiguous duplicate")
	}
	pack := bug029ValidModpackRequest()
	pack.Mods = []modpackModPayload{{Provider: "modrinth", ProviderProjectID: "x", Identifier: "one"}, {Provider: "modrinth", ProviderProjectID: "x", Identifier: "two"}}
	if err = normalizeAndValidateModpackRequest(&pack); err == nil || !strings.Contains(err.Error(), "mods[1]") {
		t.Fatal("conflicting duplicate", err)
	}
	m := revisionOutcomeInput()
	m.RelationshipGroups = []modRelationshipGroupPayload{{Loader: "neoforge", MinecraftVersions: []string{"1.21.1"}, Relationships: []modRelationshipPayload{{Type: "dependency", RelatedModName: "name only"}}}}
	if err = normalizeAndValidateModRequest(&m); err == nil || !strings.Contains(err.Error(), "[0]") {
		t.Fatalf("name-only relationship: %v", err)
	}
	m = revisionOutcomeInput()
	m.Compatibilities = append(m.Compatibilities, modLoaderCompatibilityPayload{Loader: "Fabric", Versions: []string{"1.20.4"}})
	m.RelationshipGroups = []modRelationshipGroupPayload{{Loader: "fabric", MinecraftVersions: []string{"1.21.1"}, Relationships: []modRelationshipPayload{{Type: "dependency", RelatedModIdentifier: "pending_id"}}}}
	if err = normalizeAndValidateModRequest(&m); err == nil || !strings.Contains(err.Error(), "relationshipGroups[0].minecraftVersions[0]") {
		t.Fatalf("wrong pair: %v", err)
	}
	m.RelationshipGroups[0].MinecraftVersions = []string{"1.20.4"}
	if err = normalizeAndValidateModRequest(&m); err != nil {
		t.Fatal("valid pair", err)
	}
	probes := 0
	candidate, err := availableProjectSiteID(modSiteIDBase("测试模组"), errModSiteIDTaken, func(s string) error {
		probes++
		if probes < 3 {
			return errModSiteIDTaken
		}
		return nil
	})
	if err != nil || probes != 3 || !validModSiteID(candidate) {
		t.Fatalf("fallback %q probes=%d err=%v", candidate, probes, err)
	}
}
func TestW10StreamingIndexAndVersionSelection(t *testing.T) {
	for _, target := range []any{&modrinthPackIndex{}, &curseForgePackManifest{}} {
		index := "{\"files\":[" + strings.Repeat("{},", 2000) + "!garbage"
		if err := decodePackIndex(strings.NewReader(index), target); err == nil || !strings.Contains(err.Error(), "2000 files") {
			t.Fatalf("not stopped at member 2001: %v", err)
		}
	}
	for _, bad := range []string{`{"files":[]}{}`, `{"files":[],"files":[]}`, `{"files":[{"downloads":[` + strings.Repeat(`"a",`, 16) + `"a"]}]}`, `{"files":[{"path":"` + strings.Repeat("a", 1025) + `"}]}`} {
		if err := decodePackIndex(strings.NewReader(bad), &modrinthPackIndex{}); err == nil {
			t.Fatal("malformed index accepted")
		}
	}
	idx := modrinthPackIndex{Dependencies: map[string]string{"fabric-loader": "0.15", "minecraft": "1.21"}}
	l, v, err := modrinthPackCompatibility(modrinthVersion{}, idx)
	if err != nil || len(l) != 1 || l[0] != "Fabric" || len(v) != 1 {
		t.Fatal(l, v, err)
	}
	if _, _, err = modrinthPackCompatibility(modrinthVersion{Loaders: []string{"forge"}}, idx); err == nil {
		t.Fatal("contradictory metadata accepted")
	}
	file := validMRPackTestFile("good.jar")
	file.Hashes["sha1"] += " "
	if _, err = buildMRPack(mrpackBuildInput{Name: "Pack", VersionID: "v1", MinecraftVersion: "1.21", Loader: "fabric", LoaderVersion: "0.16", Files: []mrpackFile{file}}); err == nil || !strings.Contains(err.Error(), "SHA-1") {
		t.Fatalf("bad digest: %v", err)
	}
	if compareNumericVersion("1.09", "1.10") >= 0 || compareNumericVersion("1.000", "1") != 0 || compareNumericVersion("1."+strings.Repeat("9", 70), "1.0999") <= 0 {
		t.Fatal("numeric ordering")
	}
}
func TestW10DimensionDegreeAndDeduplication(t *testing.T) {
	e := newDimensionRelations()
	for i := 0; i <= maxModContentListEntries; i++ {
		data := []byte(fmt.Sprintf(`{"dimensionIds":["x:d","X:d"],"resolvedBiomeIds":["x:b%d","x:b%d"]}`, i, i))
		err := e.add("minecraft.natural_generation", "x:feature", data)
		if (err != nil) != (i == maxModContentListEntries) {
			t.Fatalf("edge %d: %v", i, err)
		}
	}
	if len(e.seen) != maxModContentListEntries || len(e.dimensions["x:b0"]) != 1 {
		t.Fatal("duplicate edges")
	}
}

func TestW10MirrorVersionVerification(t *testing.T) {
	data := test039PNG(t, 4, 4, 1)
	var version, gets, heads atomic.Int32
	version.Store(1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("x-oss-version-id", fmt.Sprint(version.Load()))
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		w.Header().Set("Content-Type", "image/png")
		if r.Method == http.MethodHead {
			heads.Add(1)
			return
		}
		gets.Add(1)
		_, _ = w.Write(data)
	}))
	defer server.Close()
	cfg := ossConfigPayload{Bucket: "w10", Endpoint: server.URL, Region: "cn-test", AccessKeyID: "test", AccessKeySecret: "test"}
	client := newOSSClient(cfg, cfg.Endpoint, true)
	record := reusableExternalImageRecord{pending: true, size: int64(len(data)), contentType: "image/png", storedSHA256: sha256Hex(data)}
	verify := func() {
		t.Helper()
		if err := record.verify(t.Context(), client, cfg, "image.png"); err != nil {
			t.Fatal(err)
		}
	}
	verify()
	record.pending = false
	verify()
	if gets.Load() != 1 || heads.Load() != 1 || record.version != "1" {
		t.Fatal("immutable version was fetched twice", record.version, gets.Load(), heads.Load())
	}
	version.Store(2)
	verify()
	if gets.Load() != 2 || record.version != "2" {
		t.Fatal("version change skipped digest verification")
	}
	record.version = "null"
	verify()
	if gets.Load() != 3 {
		t.Fatal("unversioned object was trusted")
	}
}
