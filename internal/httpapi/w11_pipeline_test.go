package httpapi

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"
)

func TestW11InventoryAndConsumption(t *testing.T) {
	ctx := context.Background()
	var m modExportManifest
	m.Configuration.Namespaces = []string{"main", "other"}
	const good = `{"registry":"items","count":6,"entries":[{"id":"main:a"},{"id":"other:b"},{"id":"main:c"},{"id":"main:d"},{"id":"main:e"},{"id":"main:f"}]}`
	fixture := func(raw string) map[string]*zip.File {
		return testExportZIPFiles(t, map[string]string{"registries/items.json": raw})
	}
	inv, err := inspectExportInventory(ctx, m, fixture(good))
	if err != nil || inv.counts["main"] != 5 || inv.counts["other"] != 1 || inv.partial || len(inv.complete) != 1 || analyzeImportMODIDs([]string{"main"}, inv.counts).Required {
		t.Fatalf("skewed evidence %+v %v", inv, err)
	}
	for _, bad := range []string{strings.Replace(good, "6", "5", 1), strings.Replace(good, "main:c", "main:a", 1), strings.Replace(good, "main:c", "third:c", 1), strings.Replace(good, `"main:a"`, `"main:a","namespace":"other"`, 1), `{"registry":"items","count":0}`, `{"entries":[],"count":null}`, `{"entries":[{"id":"main:a","namespace":42}]}`, `{"entries":null}`, `{"entries":[],"entries":[]}`} {
		if _, err := inspectExportInventory(ctx, m, fixture(bad)); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
	for _, flag := range []string{`"normalization_status":" \u0050artial "`, `"definition_missing_count":1`, `"partial_count":2`, `"remote_server_data_complete":false`} {
		inv, err := inspectExportInventory(ctx, m, fixture("{"+flag+","+good[1:]))
		if err != nil || !inv.partial {
			t.Fatalf("partial inventory %s: %+v %v", flag, inv, err)
		}
	}
	if empty, err := inspectExportInventory(ctx, m, fixture(`{"registry":"items","entries":[],"count":0}`)); err != nil || len(empty.complete) > 0 || len(empty.counts) > 0 {
		t.Fatalf("empty inventory permitted mass archival: %+v %v", empty, err)
	}
	uncounted, err := inspectExportInventory(ctx, m, fixture(`{"entries":[{"id":"main:a","normalization_status":" Partial "}]}`))
	if err != nil || len(uncounted.complete) != 0 || !uncounted.partial {
		t.Fatalf("unsafe archive authority: %+v %v", uncounted, err)
	}
	if err = json.Unmarshal([]byte(`{"stages":[{"id":"registry_data","status":"complete","counts":{"items":6,"blocks":1}}]}`), &m); err != nil {
		t.Fatal(err)
	}
	if _, err = inspectExportInventory(ctx, m, fixture(good)); err == nil {
		t.Fatal("missing required registry")
	}
	rev := map[string]string{"items": "wrong", "main": "correct", "assets": "also-wrong"}
	for _, name := range []string{"icons/items/32/main/x.png", "assets/main/models/items/x.json", "ingredients/items/128/main/x.png", "entities/renders/32/main/x.png"} {
		if got := exportRevisionForPath(rev, name); got != "correct" {
			t.Errorf("owner for %s=%s", name, got)
		}
	}
	files := testExportZIPFiles(t, map[string]string{"recipes/recipes.json": "{}", "manifest.json": "{}", "assets/main/textures/a.png": "x", "compatibility/capabilities.json": "{}"})
	names := exportAssetFileNames([]string{"manifest.json", "recipes/recipes.json", "assets/main/textures/a.png", "compatibility/capabilities.json"}, files)
	if len(names) != 1 || !strings.HasSuffix(names[0], ".png") {
		t.Fatalf("unconsumed members %v", names)
	}
	files[names[0]].UncompressedSize64 = 17 << 20
	if _, err := readExportZIPFiles(ctx, files, names); err == nil {
		t.Fatal("oversized first member")
	}
	long := strings.Repeat("中", 1024)
	cursor := modExportPageCursor{RevisionID: "r", Scope: "assets", First: long}
	if next, err := decodeModExportPageCursor(encodeModExportPageCursor(cursor), "r", "assets"); err != nil || next.First != long {
		t.Fatal(err)
	}
}

func TestW11EmbeddedBatchesAndAliasBytes(t *testing.T) {
	var raw bytes.Buffer
	raw.WriteString("[")
	icon := embeddedIconTestPNG(t, 4, 4)
	for i := 0; i < embeddedIconImportBatch+1; i++ {
		if i > 0 {
			raw.WriteByte(',')
		}
		fmt.Fprintf(&raw, `{"registerName":"one:a%d","type":"item","smallIcon":"%s","name":"item.one.name"}`, i, icon)
	}
	raw.WriteString("]")
	reader := bytes.NewReader(raw.Bytes())
	idx, err := indexEmbeddedCatalog(context.Background(), reader, iconRendererImportSource)
	if err != nil || idx.format != "json-array" || len(idx.entries) != embeddedIconImportBatch+1 || idx.entries[0].SmallIcon != "" {
		t.Fatalf("retained input or lost format: %v", err)
	}
	batch, err := idx.batch(reader, 0)
	if err != nil || len(batch) != embeddedIconImportBatch || batch[0].SmallIcon != icon {
		t.Fatal("invalid first batch", err)
	}
	last, err := idx.batch(reader, len(batch))
	if err != nil || len(last) != 1 {
		t.Fatal(err)
	}
	for _, bad := range []string{strings.TrimSuffix(raw.String(), "]"), raw.String() + "[]", strings.Replace(raw.String(), ":a1\"", ":a0\"", 1)} {
		if _, err := indexEmbeddedCatalog(context.Background(), strings.NewReader(bad), iconRendererImportSource); err == nil {
			t.Fatal("invalid framed data")
		}
	}
	owner := catalogResourceNamespaceOwner{ProjectCode: "testowner", PrimaryIdentifier: "one"}
	alias := batch[0]
	alias.RegisterName = "two:a0"
	alias.SmallIcon = base64.StdEncoding.EncodeToString(auditGeometryPNG(t, 4, 4, color.NRGBA{R: 210, A: 255}))
	built, err := buildEmbeddedIconImports(context.Background(), ossConfigPayload{}, "testowner", iconRendererImportSource, catalogResourceIdentityResolver{"one": owner, "two": owner}, map[string]string{"one": "r1", "two": "r2"}, []embeddedIconCatalogEntry{batch[0], alias})
	if err != nil {
		t.Fatal(err)
	}
	if built[0].resource.TranslationKey != "item.one.name" || built[0].resource.IconPath != built[1].resource.IconPath || built[0].resource.RevisionID == built[1].resource.RevisionID {
		t.Fatal("lost revision, path or translation key")
	}
	for _, b := range built {
		for _, asset := range b.media {
			if sha256Hex(b.data[asset.AssetPath]) != asset.Digest {
				t.Fatal("alias byte substitution")
			}
		}
	}
	if built[0].media[0].Digest == built[1].media[0].Digest {
		t.Fatal("distinct alias images merged")
	}
}

func TestW11MediaIdentityBudgetAndCancellation(t *testing.T) {
	bundles, compressed, err := prepareExportLocaleBundles(ossConfigPayload{}, "testowner", map[string]string{"a": "a", "b": "b"}, preparedExportTranslation{Locale: "en-US", Values: map[string]string{"test": "hi"}})
	if err != nil || len(bundles) != 2 || bundles[0].ObjectKey != bundles[1].ObjectKey || bundles[0].RevisionID == bundles[1].RevisionID || bundles[1].Digest != sha256Hex(compressed) {
		t.Fatal("shared bundle", err)
	}
	seen := map[string]uploadIdentity{}
	var pending []modExportUploadAsset
	a := modExportUploadAsset{ObjectKey: "normalized", Digest: sha256Hex(compressed), ContentType: "application/gzip", ByteLength: int64(len(compressed))}
	for range 2 {
		if err := scheduleExportUpload(seen, &pending, a); err != nil {
			t.Fatal(err)
		}
	}
	a.ByteLength++
	if scheduleExportUpload(seen, &pending, a) == nil || len(pending) != 1 {
		t.Fatal("inconsistent duplicate")
	}
	for _, bad := range []io.Reader{bytes.NewReader(compressed[1:]), io.MultiReader(bytes.NewReader(compressed), strings.NewReader("x")), io.MultiReader(bytes.NewReader(compressed), w11ReadError{}), bytes.NewReader(make([]byte, len(compressed)))} {
		if _, err := readVerifiedExportMedia(bad, int64(len(compressed)), sha256Hex(compressed)); err == nil {
			t.Fatal("unchecked body")
		}
	}
	if _, err := readVerifiedExportMedia(bytes.NewReader(compressed), int64(len(compressed)), sha256Hex(compressed)); err != nil {
		t.Fatal(err)
	}
	pool := newModExportPNGUploadPool(context.Background(), nil, "")
	sentinel := errors.New("guard refused")
	calls := 0
	pool.uploadGuard = func(context.Context, string, func(context.Context) error) error { calls++; return sentinel }
	pool.submit("key", "image", "digest", nil)
	if err := pool.wait(); !errors.Is(err, sentinel) || !errors.Is(context.Cause(pool.ctx), sentinel) {
		t.Fatal(err)
	}
	pool.submit("second", "image", "digest", nil)
	if !errors.Is(pool.wait(), sentinel) || calls != 1 {
		t.Fatal("continued after failure")
	}
	if err := (&Server{}).decorateExportTranslationNames(context.Background(), "x", "en-US", []map[string]any{{"name": "no translation"}}); err != nil {
		t.Fatal(err)
	}
}

type w11ReadError struct{}

func (w11ReadError) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

func TestW11RecipeBoundsAndCoverage(t *testing.T) {
	batch := newModExportWriteBatch()
	batch.byteCount = maxExportWriteBatchBytes - 1
	calls := 0
	batch.drain = func() error { calls++; batch.byteCount = 0; return nil }
	group := newModExportWriteBatch()
	group.recipes = []recipeImportRecipeWrite{{}}
	if err := batch.appendRecipeGroup(group); err != nil || calls != 1 || batch.peakBytes > maxExportWriteBatchBytes {
		t.Fatal(err)
	}
	group.recipeCandidates = make([]recipeImportCandidateWrite, maxExportBulkWriteRows)
	if batch.appendRecipeGroup(group) == nil || len(batch.recipes) != 1 {
		t.Fatal("oversize recipe accepted")
	}
	key := exportScopedRecipeKey{"minecraft:x", "r"}
	scope := exportRecipeImportScope{indexed: map[exportScopedRecipeKey]exportJEIRecipeIndexRow{key: {LayoutAvailable: true, TemplateID: "t"}}, templates: map[exportScopedRecipeKey]string{{"minecraft:x", "t"}: "bg"}, seen: map[exportScopedRecipeKey]bool{}, owners: map[string]map[string]struct{}{"minecraft:x": {"one": {}, "two": {}}}, revisions: map[string]string{"one": "1", "two": "2"}}
	if scope.checkComplete(exportAssetPlan{"bg": exportAssetImage}) == nil {
		t.Fatal("accepted missing layout")
	}
	scope.seen[key] = true
	if scope.checkComplete(nil) == nil {
		t.Fatal("accepted missing background")
	}
	if err := scope.checkComplete(exportAssetPlan{"bg": exportAssetImage}); err != nil || len(scope.backgroundOwners()["bg"]) != 2 {
		t.Fatal(err)
	}
}

func TestW11MetadataAndTypedSources(t *testing.T) {
	for _, raw := range []string{"NOASSERTION", "MIT-like", "foo GPL-3.0", "LicenseRef-Paid"} {
		if normalizeExternalLicense(raw) != "Custom" || sourceStatusFromLicense(raw) != "unknown" || originalExternalLicense(raw) != raw {
			t.Fatal(raw)
		}
	}
	if normalizeExternalLicense("AGPL-3.0") == "GPL-3.0" || normalizeExternalLicense("GPL-3.0-only") != "GPL-3.0" {
		t.Fatal("inexact SPDX")
	}
	result := htmlToMarkdown(`<h2>Guide</h2><p><a href="https://example.org/a">Open</a> <img alt="x" src="https://example.org/i.png"></p><pre><code>cmd</code></pre><a href="javascript:alert(1)">text</a><script>hidden</script>`)
	for _, want := range []string{"## Guide", "[Open](https://example.org/a)", "![x](https://example.org/i.png)", "```\ncmd\n```"} {
		if !strings.Contains(result, want) {
			t.Errorf("missing %q in %q", want, result)
		}
	}
	if strings.Contains(result, "javascript") || strings.Contains(result, "hidden") {
		t.Fatal(result)
	}
	attempts := 0
	peer, other := net.Pipe()
	defer other.Close()
	conn, err := dialProviderAddresses(context.Background(), "tcp", "443", []netip.Addr{netip.MustParseAddr("2001:db8::1"), netip.MustParseAddr("192.0.2.1")}, time.Second, func(ctx context.Context, network, address string) (net.Conn, error) {
		attempts++
		if attempts == 1 {
			return nil, errors.New("first unreachable")
		}
		return peer, nil
	})
	if err != nil || attempts != 2 {
		t.Fatal(err)
	}
	conn.Close()
	data := map[string]any{}
	flat := exportResourceSourceMap(data)
	for _, kind := range []string{"item", "block"} {
		putExportSource(data, flat, kind, "one:x", map[string]any{"kind": kind})
	}
	if flat["one:x"] != nil || len(data["resourceSourcesByKind"].(exportSourcesByKind)) != 2 || localizedExportResourceNames(map[string]string{"zh-cn": "名称"}, "zh-CN")["zh-CN"] != "名称" {
		t.Fatal(data)
	}
}
func TestW11ProviderIndependentRequests(t *testing.T) {
	ready := make(chan struct{}, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/project/id" {
			io.WriteString(w, `{"id":"id","project_type":"mod","status":"approved","team":"team"}`)
			return
		}
		ready <- struct{}{}
		deadline := time.Now().Add(3 * time.Second)
		for len(ready) != 2 && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		if len(ready) != 2 {
			w.WriteHeader(503)
			return
		}
		io.WriteString(w, "[]")
	}))
	defer server.Close()
	var cfg modImportConfig
	cfg.Modrinth.BaseURL = server.URL
	if _, err := loadModrinthProviderSnapshot(context.Background(), server.Client(), cfg, "id"); err != nil {
		t.Fatal(err)
	}
}

func TestW11ModelPriorityAlphaAndSlotOverflow(t *testing.T) {
	const model = "assets/one/models/block/thing"
	files := testExportZIPFiles(t, map[string]string{model + ".obj": "", model + ".json": `{"parent":"one:block/thing"}`, model + ".mtl": ""})
	graph := newExportResourcePathIndex(files, map[string]string{"one": "revision"})
	if graph.models["revision"]["one:block/thing"] != model+".json" || graph.models["revision"]["one:block/thing.obj"] != model+".obj" {
		t.Fatal("ambiguous model references")
	}
	if err := graph.record(model+".json", []byte(`{"parent":"one:block/thing"}`)); err != nil {
		t.Fatal(err)
	}
	paths, _, err := graph.collect("revision", "one", model+".json")
	if err != nil || len(paths) != 1 {
		t.Fatal("cyclic model traversal", err)
	}
	const path = "icons/mob_effects/64/one/fx.png"
	candidates := collectExportIconCatalogCandidates([]modExportPNGMedia{{RevisionID: "revision", AssetPath: path}})
	if len(candidates) != 1 || candidates[0].IconPath != path || candidates[0].PreviewPath != path {
		t.Fatal("nonstandard icon not visible")
	}
	for name, img := range map[string]image.Image{
		"opaque":  image.NewGray(image.Rect(0, 0, 1, 1)),
		"alpha":   image.NewNRGBA(image.Rect(0, 0, 1, 1)),
		"palette": image.NewPaletted(image.Rect(0, 0, 1, 1), color.Palette{color.Transparent, color.White}),
	} {
		var buf bytes.Buffer
		if err = png.Encode(&buf, img); err != nil || pngHasAlpha(buf.Bytes()) != (name != "opaque") {
			t.Fatalf("alpha %s: %v", name, err)
		}
	}
	slots := []exportJEITemplateSlot{{SlotID: "a", Role: "input"}, {SlotID: "b", Role: "output"}, {SlotID: "c", Role: "input"}}
	rects, missing, err := importedSlotLayout(slots, exportJEICanvas{Width: 34, Height: 16})
	if err != nil || len(missing) != 1 || missing[0] != "c" || rects[0].X == rects[1].X || rects[2].Width != 0 {
		t.Fatalf("overlap: %v %v %v", rects, missing, err)
	}
	if err = (&Server{}).decorateExportTranslationNames(context.Background(), "unused", "en-US", []map[string]any{{"translationKey": " "}}); err != nil {
		t.Fatal("empty translation requested a bundle", err)
	}
}
