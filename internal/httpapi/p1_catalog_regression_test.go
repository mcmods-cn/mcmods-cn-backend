package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestModrinthAutomationMatchesActualProject(t *testing.T) {
	for _, tc := range []struct {
		target, declared, loader string
		want                     bool
	}{
		{"mod", "mod", "", true}, {"mod", "shader", "", false}, {"mod", "", "", false},
		{"modpack", "modpack", "", true}, {"plugin", "mod", "paper", true},
		{"plugin", "mod", "fabric", false}, {"datapack", "mod", "datapack", true},
		{"resource_pack", "shader", "", false}, {"shader_pack", "shader", "", true},
	} {
		if got := modrinthAutomationProjectMatches(tc.target, modrinthProject{ProjectType: tc.declared, Loaders: []string{tc.loader}}); got != tc.want {
			t.Errorf("%s mapped to %s with %s: %v", tc.declared, tc.target, tc.loader, got)
		}
	}
}

func TestModrinthAutomationChecksReleaseOnlyPluginLoaders(t *testing.T) {
	var versionProject = "target"
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/project/slug":
			_, _ = w.Write([]byte(`{"id":"target","project_type":"mod","status":"approved","loaders":["fabric"]}`))
		case "/project/target/version":
			_ = json.NewEncoder(w).Encode([]map[string]any{{"id": "pluginVersion", "project_id": versionProject, "status": "listed", "loaders": []string{"paper"}}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer provider.Close()
	cfg := defaultModImportConfig()
	cfg.Modrinth.BaseURL = provider.URL
	if id, err := verifiedModrinthAutomationID(t.Context(), cfg, "plugin", "slug"); id != "target" || err != nil {
		t.Fatalf("id=%q err=%v", id, err)
	}
	versionProject = "other"
	if _, err := verifiedModrinthAutomationID(t.Context(), cfg, "plugin", "slug"); !errors.Is(err, errInvalidAutomationSource) {
		t.Fatalf("foreign release accepted: %v", err)
	}
}

func TestTaskIntegersPreserveExactWireValues(t *testing.T) {
	const large = "9007199254740993"
	input := func(target, experience, currency string) error {
		var p taskPayload
		if err := json.Unmarshal([]byte(fmt.Sprintf(`{"condition":{"target":%s,"action":"create","objectType":"mod","metric":"count"},"rewards":{"experience":%s,"currencies":{"gold":%s}}}`, target, experience, currency)), &p); err != nil {
			return err
		}
		if err := validateTaskCondition(p.Condition); err != nil {
			return err
		}
		if _, err := normalizeTaskRewards(p.Rewards); err != nil {
			return err
		}
		raw, _ := json.Marshal(p.Condition)
		rewards, _ := json.Marshal(p.Rewards)
		condition, awards, err := decodeTaskConfigurationMaps(raw, rewards)
		if err != nil {
			return err
		}
		if fmt.Sprint(condition["target"]) != target || fmt.Sprint(awards["experience"]) != experience || fmt.Sprint(awards["currencies"].(map[string]any)["gold"]) != currency {
			t.Errorf("changed wire integers: %s %s", raw, rewards)
		}
		return nil
	}
	// Keep testing exact integers above 2^53 even when the policy must
	// subsequently refuse payouts of this size.
	var high taskPayload
	if err := json.Unmarshal([]byte(fmt.Sprintf(`{"rewards":{"experience":%s,"currencies":{"gold":%s}}}`, large, large)), &high); err != nil || fmt.Sprint(high.Rewards["experience"]) != large || fmt.Sprint(high.Rewards["currencies"].(map[string]any)["gold"]) != large {
		t.Fatal(high, err)
	}
	if input("1", large, "1") == nil || input("1", "1", large) == nil {
		t.Fatal("accepted unpayable rewards")
	}
	if err := input(large, "1000000000000", "100000000000000"); err != nil {
		t.Fatal(err)
	}
	for _, invalid := range []string{"1.9", "9223372036854775808", "null", `"8"`, "1e4"} {
		if input(invalid, "1", "1") == nil || input("1", invalid, "1") == nil || input("1", "1", invalid) == nil {
			t.Errorf("accepted %s in an integer field", invalid)
		}
	}
}

func TestNeoForgeExactPatchDoesNotClaimBaseGame(t *testing.T) {
	known := []string{"26.2", "26.2.1"}
	for artifact, want := range map[string]string{"26.2.0.5": "26.2", "26.2.1.14": "26.2.1", "26.2.2.1": ""} {
		if got := strings.Join(resolveNeoForgeMinecraftVersions([]string{artifact}, known), ","); got != want {
			t.Errorf("%s matched %q, want %q", artifact, got, want)
		}
	}
}

func TestEmbeddedIconCatalogStopsAtRawRowQuota(t *testing.T) {
	const entry = `{"registerName":"p1:duplicate","mod":"test","type":"entity"}`
	// All rows normalize to one IRR resource. The unparsed next row is invalid;
	// reaching the quota must win before decoding or adding another variant.
	for _, array := range []bool{false, true} {
		var input string
		if array {
			input = "[" + strings.Repeat(entry+",", maxExportFileCount) + "!]"
		} else {
			input = strings.Repeat(entry+"\n", maxExportFileCount) + "!"
		}
		if _, err := decodeEmbeddedIconCatalogForSource([]byte(input), irrImportSource); err == nil || !strings.Contains(err.Error(), "too many entries") {
			t.Fatalf("array=%t: %v", array, err)
		}
	}
	if _, err := decodeEmbeddedIconCatalogForSource([]byte("["+entry+"] null"), irrImportSource); err == nil {
		t.Fatal("array with trailing JSON accepted")
	}
	if _, err := decodeEmbeddedIconCatalogForSource([]byte("\n\n"+entry+"\n!"), irrImportSource); err == nil || !strings.Contains(err.Error(), "line 4") {
		t.Fatalf("incorrect physical line: %v", err)
	}
}

func TestSimpleProjectPublishedSnapshotRequiresSiteID(t *testing.T) {
	for _, id := range []string{"", " ", "-invalid"} {
		err := applySimpleProjectSnapshotTx(context.Background(), nil, 1, 1, 1, false, false, simpleProjectSnapshot{SiteID: id}, simpleProjectParentBatch{})
		if !errors.Is(err, errSimpleProjectRevisionSiteID) {
			t.Errorf("site ID %q: %v", id, err)
		}
	}
}

func TestProfileTextureVisibilityAndBlueprintCoverProvenance(t *testing.T) {
	for _, profile := range []string{"public", "unlisted", "private"} {
		for _, asset := range []string{"public", "unlisted", "private"} {
			if got := skinProfileAllowsTexture(profile, asset); got != (profile == "private" || asset != "private") {
				t.Errorf("profile=%s asset=%s: %v", profile, asset, got)
			}
		}
	}
	for _, tc := range []struct {
		source, key string
		want        bool
	}{
		{"blueprint_generated_cover", "blueprint/cover/job-7-cover.png", true},
		{"", "blueprint/cover/generated-legacy.png", true},
		{"blueprint_cover:example", "blueprint/cover/generated-manual.png", false},
		{"", "", false},
	} {
		if got := isGeneratedBlueprintCover(tc.source, tc.key); got != tc.want {
			t.Errorf("source=%q key=%q: %v", tc.source, tc.key, got)
		}
	}
}

func TestBlueprintOverlappingStatesHaveOneCoordinate(t *testing.T) {
	block := blueprintBlock{Position: [3]int{0, 0, 0}, State: blueprintBlockState{ID: "minecraft:stone"}}
	doc := blueprintDocument{SchemaVersion: blueprintSchemaVersion, Size: [3]int{1, 1, 1}, Blocks: []blueprintBlock{block, block}}
	raw, _ := json.Marshal(doc)
	norm, err := decodeBlueprint(raw, "json", "overlap")
	if err != nil || len(norm.Blocks) != 1 {
		t.Fatalf("identical overlap: %v, %v", norm, err)
	}
	materials, err := blueprintMaterials(norm)
	if err != nil || len(materials) != 1 || materials[0].Count != 1 {
		t.Fatalf("materials=%v err=%v", materials, err)
	}
	for _, format := range []string{"json", "schem", "litematic", "nbt"} {
		out, _, err := encodeBlueprint(doc, format)
		if err != nil {
			t.Fatal(err)
		}
		back, err := decodeBlueprint(out, format, "")
		if err != nil || len(back.Blocks) != 1 {
			t.Errorf("%s overlap round trip: %v, %v", format, back, err)
		}
	}
	doc.Blocks[1].State.Properties = map[string]string{"axis": "x"}
	raw, _ = json.Marshal(doc)
	if _, err := decodeBlueprint(raw, "json", "conflict"); err == nil {
		t.Fatal("conflicting overlap accepted")
	}
}

func TestLitematicRegionOverlap(t *testing.T) {
	region := func(block string) map[string]any {
		return map[string]any{"Position": map[string]any{"x": int32(0), "y": int32(0), "z": int32(0)}, "Size": map[string]any{"x": int32(1), "y": int32(1), "z": int32(1)},
			"BlockStatePalette": []map[string]any{{"Name": block}}, "BlockStates": []int64{0}}
	}
	for _, second := range []string{"minecraft:stone", "minecraft:dirt"} {
		raw, _, err := encodeGzipNBT(map[string]any{"Regions": map[string]any{"First": region("minecraft:stone"), "Second": region(second)}}, "Litematic")
		if err != nil {
			t.Fatal(err)
		}
		doc, err := decodeBlueprint(raw, "litematic", "overlap")
		if second == "minecraft:stone" && (err != nil || len(doc.Blocks) != 1) || second == "minecraft:dirt" && !errors.Is(err, errBlueprintCoordinateConflict) {
			t.Errorf("second=%s doc=%v err=%v", second, doc, err)
		}
	}
}

func TestBlueprintDetailReportsCoverSourceIntegration(t *testing.T) {
	f := newTEST013Fixture(t)
	var id string
	if err := f.db.QueryRow(f.ctx, `insert into blueprints(owner_id,title,source_format,status,review_status)
		values($1,'Cover test','nbt','ready','approved') returning public_id`, f.userIDs[f.editor]).Scan(&id); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		source, key string
		want        bool
	}{{"blueprint_generated_cover", "bp/cover/job-7-cover.png", true}, {"blueprint_cover:" + id, "bp/cover/manual.png", false}, {"", "bp/cover/generated-historical.png", true}} {
		var file *int64
		if tc.source != "" {
			var value int64
			if err := f.db.QueryRow(f.ctx, `insert into oss_files(source,object_key,original_name,content_type,size_bytes,uploader_id,status,scan_status)
				values($1,$2,'cover.png','image/png',4,$3,'active','clean') returning id`, tc.source, tc.key, f.userIDs[f.editor]).Scan(&value); err != nil {
				t.Fatal(err)
			}
			file = &value
		}
		if _, err := f.db.Exec(f.ctx, `update blueprints set cover_file_id=$2,cover_object_key=$3 where public_id=$1`, id, file, tc.key); err != nil {
			t.Fatal(err)
		}
		payload := f.require(t, "", http.MethodGet, "/api/v1/blueprints/"+id, nil, http.StatusOK)
		var got struct {
			Data struct {
				CoverGenerated *bool `json:"coverGenerated"`
			} `json:"data"`
		}
		if err := json.Unmarshal(payload, &got); err != nil || got.Data.CoverGenerated == nil || *got.Data.CoverGenerated != tc.want {
			t.Errorf("source=%s payload=%s err=%v", tc.source, payload, err)
		}
	}
}

func TestManagedChangelogMetadataOnlyAndLegacyUpgradeIntegration(t *testing.T) {
	f := newTEST017Fixture(t)
	id, worker, job, release := f.managed(t, false)
	var metadata map[string]any
	if err := f.db.QueryRow(f.ctx, `select metadata from external_release_bindings where changelog_public_id=$1`, id).Scan(&metadata); err != nil {
		t.Fatal(err)
	}
	legacy, _ := json.Marshal(map[string]any{"body": release.Body, "metadata": metadata})
	if _, err := f.db.Exec(f.ctx, `update external_release_bindings set external_body_hash=encode(sha256($2),'hex') where changelog_public_id=$1`, id, legacy); err != nil {
		t.Fatal(err)
	}
	sync := func(want string) {
		t.Helper()
		counts, err := worker.syncChangelogs(f.ctx, job, []projectAutomationRelease{release})
		if err != nil || counts[want] != 1 {
			t.Fatalf("expected %s: %v %v", want, counts, err)
		}
	}
	sync("unchanged")
	release.Version = "metadata-only"
	sync("updated")
	release.PublishedAt = release.PublishedAt.Add(time.Hour)
	sync("updated")
	release.URL += "/latest"
	sync("updated")
	sync("unchanged")
}

func TestModExportRecipeRoleWindowsIntegration(t *testing.T) {
	f, rev := newModExportPaginationFixture(t, "role-window")
	var resource, kind int64
	if err := f.db.QueryRow(f.ctx, `with e as (insert into catalog_entities(identity_key,entity_type) values('window-item','resource') returning id)
		insert into game_resources(entity_id,kind_code,canonical_id,namespace,resource_path) select id,'minecraft.item','window:item','window','item' from e returning entity_id`).Scan(&resource); err != nil {
		t.Fatal(err)
	}
	if err := f.db.QueryRow(f.ctx, `with e as (insert into catalog_entities(identity_key,entity_type) values('window-type','recipe_type') returning id)
		insert into recipe_types(entity_id,canonical_id) select id,'window:crafting' from e returning entity_id`).Scan(&kind); err != nil {
		t.Fatal(err)
	}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := f.db.Exec(f.ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`insert into recipe_type_import_snapshots(id,recipe_type_id,revision_id) values('window-type',$1,$2)`, kind, rev)
	exec(`insert into recipe_template_import_snapshots(id,recipe_type_snapshot_id,revision_id,recipe_type_id,source_template_id,schema_version,template_collection_path,background_path)
		values('window-template','window-type',$1,$2,'window-template','v1','','')`, rev, kind)
	exec(`insert into recipe_template_import_slots(id,template_id,source_slot_id,role,ordinal) values
		('window-out','window-template','out','output',0),('window-in','window-template','in','input',1)`)
	exec(`with e as (insert into catalog_entities(identity_key,entity_type)
		select 'window:'||i,'recipe' from generate_series(1,205) i order by i returning id,identity_key)
		insert into recipes(entity_id,recipe_type_id,canonical_source_id,semantic_fingerprint,identity_source)
		select id,$1,identity_key,identity_key,'minecraft_recipe' from e`, kind)
	exec(`insert into recipe_import_snapshots(id,recipe_id,revision_id,source_recipe_id,source_id_kind,source_recipe_key,recipe_collection_path,template_id)
		select canonical_source_id,entity_id,$1,canonical_source_id,'recipe',canonical_source_id,'','window-template' from recipes where recipe_type_id=$2`, rev, kind)
	exec(`insert into recipe_import_bindings(id,recipe_snapshot_id,template_slot_id,source_slot_id,ordinal,ingredient_present)
		select 'out'||i,'window:'||i,'window-out','out',0,true from generate_series(1,204) i
		union all select 'in'||i,'window:'||i,'window-in','in',1,true from unnest(array[1,205]) i`)
	exec(`insert into recipe_import_binding_candidates(binding_id,alternative_index,resource_id,raw_resource_id,ingredient_kind,ingredient_type)
		select id,0,$1,'window:item','item','item' from recipe_import_bindings where recipe_snapshot_id like 'window:%'`, resource)
	server := f.origin.Config.Handler.(*Server)
	page := exportRecipePage{limit: 100, produces: modExportPageCursor{RevisionID: rev, Scope: "recipes:window"}, uses: modExportPageCursor{RevisionID: rev, Scope: "uses:window"}}
	seen := map[string]bool{}
	for i, want := range []int{100, 100, 4} {
		output, input, err := server.readExportRecipePage(f.ctx, rev, resource, "en-US", page)
		if err != nil {
			t.Fatal(err)
		}
		more, next := page.trim(&output, page.produces)
		other, otherNext := page.trim(&input, page.uses)
		if more != (i < 2) || len(output) != want || len(input) != 2 || other || otherNext != "" {
			t.Fatalf("page %d got output=%d input=%d more=%v", i, len(output), len(input), more)
		}
		for _, raw := range output {
			row := raw.(map[string]any)
			id := row["entityId"].(string)
			if seen[id] || row["jeiLayout"] != nil || row["layout"] != nil {
				t.Fatalf("duplicate or hydrated summary: %v", row)
			}
			seen[id] = true
		}
		if !more {
			if next != "" || len(seen) != 204 {
				t.Fatal("lost recipes or dangling cursor")
			}
			break
		}
		if _, err = decodeModExportPageCursor(next, rev, page.uses.Scope); err == nil {
			t.Fatal("accepted opposite role cursor")
		}
		page.produces, err = decodeModExportPageCursor(next, rev, page.produces.Scope)
		if err != nil {
			t.Fatal(err)
		}
	}
	// Regression: a dual-role recipe needs one layout, and neither
	// lookahead needs a layout until its own page is selected.
	exec(`insert into recipe_import_binding_candidates(binding_id,alternative_index,resource_id,raw_resource_id,ingredient_kind,ingredient_type)
 select 'out1',n,$1,'window:item','item','item' from generate_series(1,5)n`, resource)
	for _, offset := range []int{0, 2, 4} {
		a, b, err := server.readExportRecipePage(f.ctx, rev, resource, "en-US", exportRecipePage{limit: 1, layouts: true, alternativeLimit: 2, alternativeOffset: offset})
		if err != nil || len(a) != 2 || len(b) != 2 {
			t.Fatal(len(a), len(b), err)
		}
		for _, list := range [][]any{a, b} {
			first := list[0].(map[string]any)
			if first["layout"] == nil || first["jeiLayout"] != nil || list[1].(map[string]any)["layout"] != nil {
				t.Fatal("layout duplicated or lookahead hydrated")
			}
			if strings.Contains(string(catalogJSON(first)), "nextAlternativeOffset") != (offset < 4) {
				t.Fatal("alternative continuation", offset, first)
			}
		}
	}
	for _, flipped := range []bool{false, true} {
		if flipped {
			exec(`update recipe_template_import_slots set role=case when role='input' then 'output' else 'input' end where template_id='window-template'`)
		}
		produces, uses, err := server.modExportRecipesForObject(f.ctx, rev, resource, "en-US")
		if flipped {
			produces, uses = uses, produces
		}
		if err != nil || len(produces) != 100 || len(uses) != 2 {
			t.Fatalf("flipped=%t produces=%d uses=%d err=%v", flipped, len(produces), len(uses), err)
		}
		for i, expected := range []string{"window:1", "window:205"} {
			if uses[i].(map[string]any)["recipeId"] != expected {
				t.Errorf("missing %s", expected)
			}
		}
	}
}
