package httpapi

import (
	"encoding/json"
	"image/color"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestWave1MekanismLoaders(t *testing.T) {
	for key, geometry := range mekanismGeometries {
		if _, mesh, err := projectExportBlockEntityMesh(key, geometry.mesh); err != nil || mesh.QuadCount != geometry.quads {
			t.Fatalf("mesh %s: %v", key, err)
		}
		if _, err := projectExportWavefront(key, geometry.obj, exportAssetOBJ); err != nil {
			t.Fatal(err)
		}
	}
	mtl, err := projectExportWavefront("assets/mekanism/models/entity/mekatool_left.mtl", []byte("newmtl 4\nmap_Kd mekanism:block/models/leds\nforge_TintIndex 1\nmap_Kd #side_glass\n"), exportAssetMTL)
	if err != nil || !strings.Contains(string(mtl), "../../textures/block/models/leds.png") {
		t.Fatal("Mekanism materials", err)
	}
	for _, bad := range []string{"map_Kd https://outside.invalid/m.png", "map_Kd ../../../escape.png", "map_Kd minecraft:block/unrelated"} {
		if _, err := projectExportWavefront("assets/mekanism/models/entity/a.mtl", []byte(bad), exportAssetMTL); err == nil {
			t.Fatal("unsafe texture reference")
		}
	}
	for _, loader := range []string{"forge", "neoforge"} {
		raw := []byte(`{"loader":"` + loader + `:composite","children":{"frame":{"parent":"mekanism:block/frame"},"obj":{"loader":"` + loader + `:obj","model":"mekanism:models/entity/mekatool_left.obj","flip_v":true}}}`)
		if _, err := projectExportAsset("assets/mekanism/models/block/frame.json", raw, exportAssetModel); err != nil {
			t.Fatal(err)
		}
	}
	for typ, want := range map[string]string{"mekanism.api.chemical.ChemicalStack": "chemical", "mekanism:chemical": "chemical", "mekanism:infuse_type": "infusion", "mekanism.api.chemical.slurry.SlurryStack": "slurry", "mekanism.api.chemical.pigment.PigmentStack": "pigment", "forge:fluid": "fluid", "neoforge:fluid": "fluid", "minecraft.fluid": "fluid"} {
		key := recipeRenderResourceKey(nil, nil, map[string]any{"ingredient_kind": "custom", "ingredient_type": typ})
		if key.Kind != want {
			t.Errorf("%s became %s", typ, key.Kind)
		}
	}
}

func wave1ReadBlock(t *testing.T, f auditFixGRFixture, rev, registry, id string) modExportEntryDetailResponse {
	t.Helper()
	base := "/api/v1/export-revisions/" + rev
	block := decodeTEST022Data[modExportEntryDetailResponse](t, f.require(t, "", "GET", base+"/entry-detail?registry="+registry+"&objectId="+url.QueryEscape(id), nil, 200))
	if !block.ModelAvailable || len(block.ModelAssetPaths) == 0 || len(block.TexturePaths) == 0 {
		t.Fatalf("%s unavailable: %+v %v", id, block.ModelAssetPaths, block.TexturePaths)
	}
	for _, p := range block.ModelAssetPaths {
		if len(f.require(t, "", "GET", base+"/assets/content?path="+url.QueryEscape(p), nil, 200)) == 0 {
			t.Fatal(p)
		}
	}
	if model := block.BlockEntityModel; model != nil {
		for _, v := range model.Variants {
			data := f.require(t, "", "GET", v.MeshURL, nil, 200)
			if sha256Hex(data) != v.MeshDigest || !slices.Contains(block.ModelAssetPaths, v.MeshPath) || !slices.Contains(block.ModelAssetPaths, v.OBJPath) {
				t.Fatal("variant asset mismatch")
			}
		}
	}
	return block
}

func TestWave1ModelGraphAndMesh(t *testing.T) {
	f := newAuditFixGRFixture(t)
	files := map[string]string{
		"registries/blocks.json":                             `{"registry":"blocks","entries":[{"id":"example:basic_energy_cube","namespace":"example","path":"basic_energy_cube","item":"example:audit_item"},{"id":"example:machine","namespace":"example","path":"machine"}]}`,
		"assets/example/blockstates/basic_energy_cube.json":  `{"variants":{"facing=up":{"model":"example:block/energy_cube/basic","x":-90},"facing=north":{"model":"example:block/energy_cube/basic"}}}`,
		"assets/example/models/item/audit_item.json":         `{"parent":"builtin/entity"}`,
		"assets/example/models/block/energy_cube/basic.json": `{"parent":"example:block/energy_cube/base","textures":{"corner":"example:block/models/energy_cube_basic_corner"}}`,
		"assets/example/models/block/energy_cube/base.json":  `{"loader":"mekanism:energy_cube","parent":"block/block","textures":{"1":"example:block/models/energy_cube","2":"example:block/models/ports"}}`,
		"assets/example/blockstates/machine.json":            `{"multipart":[{"apply":{"model":"example:block/machine"}}]}`,
		"assets/example/models/block/machine.json":           `{"loader":"neoforge:composite","children":{"cutout":{"parent":"example:block/child"},"translucent":{"loader":"neoforge:obj","model":"example:models/entity/mekatool_left.obj","flip_v":true}}}`,
		"assets/example/models/block/child.json":             `{"parent":"block/cube_all","textures":{"all":"example:block/models/ports"}}`,
		"assets/example/models/entity/mekatool_left.obj":     "mtllib mekatool_left.mtl\nv 0 0 0\nv 1 0 0\nv 1 1 0\nf 1 2 3\n",
		"assets/example/models/entity/mekatool_left.mtl":     "newmtl 4\nmap_Kd ../../textures/block/models/leds.png\n",
	}
	for i, name := range []string{"energy_cube", "energy_cube_basic_corner", "ports", "leds"} {
		files["assets/example/textures/block/models/"+name+".png"] = string(auditGeometryPNG(t, 16, 16, color.NRGBA{R: uint8(i * 30), A: 255}))
	}
	const model = "block_entities/models/example/machine/default"
	geometry := mekanismGeometries["transmitter"]
	files[model+".obj"], files[model+".mesh.json"] = string(geometry.obj), string(geometry.mesh)
	files["block_entities/index.json"] = `{"schema_version":"mcmods-block-entity-models/v1","coordinate_space":"block_units","uv_representation":"explicit_quad_vertices","count":2,"block_entities":[{"block_id":"example:basic_energy_cube","block_entity_type_id":"example:basic_energy_cube","model_source":"runtime_block_entity_renderer","variant_count":0,"model_available":false,"variants":[]},{"block_id":"example:machine","block_entity_type_id":"example:machine","model_source":"runtime_block_entity_renderer","model_available":true,"variant_count":1,"variants":[{"variant_id":"default","obj":"` + model + `.obj","mesh":"` + model + `.mesh.json","vertex_count":72,"quad_count":18,"uv_space":"source_texture_normalized","uv_complete":true,"texture_count":1,"textures":[{"path":"assets/example/textures/block/models/ports.png"}]}]}]}`
	_, rev := f.imported(t, auditFixGRZip(t, files))
	f.reviewGR(t, rev, "approved")
	if f.number(t, `select count(*) from game_resource_asset_bindings where 'assets/example/models/entity/mekatool_left.mtl'=any(model_paths) and 'assets/example/textures/block/models/leds.png'=any(texture_paths)`) != 1 {
		t.Fatal("wavefront edges not persisted")
	}
	if _, err := f.db.Exec(f.ctx, `update game_resource_asset_bindings set model_paths='{}',texture_paths='{}'`); err != nil {
		t.Fatal(err)
	}
	for _, v := range [][2]string{{"blocks", "example:basic_energy_cube"}, {"items", "example:audit_item"}, {"blocks", "example:machine"}} {
		b := wave1ReadBlock(t, f, rev, v[0], v[1])
		if b.BlockEntityModel == nil || len(b.BlockEntityModel.Variants) != 1 || !b.BlockEntityModel.ModelAvailable {
			t.Fatal("missing geometry", v)
		}
		if v[1] == "example:machine" && (!slices.Contains(b.ModelAssetPaths, "assets/example/models/entity/mekatool_left.mtl") || !slices.Contains(b.TexturePaths, "assets/example/textures/block/models/leds.png")) {
			t.Fatal("legacy graph not recovered")
		}
	}
}

func TestWave1ChemicalAndFluidSlots(t *testing.T) {
	f := newAuditFixGRFixture(t)
	files := auditRecipeGeometryAssetFiles(t)
	const path = "recipes/jei/recipes/example/pressing.json"
	for p, v := range files {
		if !strings.HasSuffix(p, ".json") {
			continue
		}
		files[p] = strings.NewReplacer("mekanism.api.chemical.gas.GasStack", "mekanism.api.chemical.ChemicalStack", "Synthetic geometry gas", "红石", "Synthetic geometry fluid", "盐水", "example:geometry_gas", "example:redstone", "example:geometry_fluid", "example:brine").Replace(v)
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(files[path]), &doc); err != nil {
		t.Fatal(err)
	}
	for _, r := range doc["recipes"].([]any) {
		recipe := r.(map[string]any)
		b := recipe["bindings"].([]any)[0].(map[string]any)
		delete(b, "placeholder_item")
		b["ingredient_present"], b["clickable"] = true, true
		name, typ := "example:redstone", "mekanism.api.chemical.ChemicalStack"
		if recipe["recipe_id"] == "example:redstone" {
			name, typ = "example:brine", "fluid_stack"
		}
		b["alternatives"] = []any{map[string]any{"type": typ, "resource_location": name, "amount": 10}}
	}
	raw, _ := json.Marshal(doc)
	files[path] = string(raw)
	_, rev := f.imported(t, auditFixGRZip(t, files))
	f.reviewGR(t, rev, "approved")
	// Historical workers stored the complete lower-cased Java class.
	if _, err := f.db.Exec(f.ctx, `update recipe_import_binding_candidates set ingredient_kind=lower(ingredient_type) where raw_resource_id='example:redstone'`); err != nil {
		t.Fatal(err)
	}
	observed := map[string]bool{}
	for _, id := range []string{"example:redstone", "example:brine"} {
		block := decodeTEST022Data[modExportEntryDetailResponse](t, f.require(t, "", "GET", "/api/v1/export-revisions/"+rev+"/entry-detail?registry=ingredients&objectId="+id+"&includeLayouts=1&locale=zh-CN", nil, 200))
		for _, r := range append(block.Recipes, block.Uses...) {
			recipe := r.(map[string]any)
			layout, ok := recipe["layout"].(map[string]any)
			if !ok {
				continue
			}
			for _, slot := range layout["slots"].([]any) {
				b := slot.(map[string]any)
				for _, v := range b["alternatives"].([]any) {
					x := v.(map[string]any)
					expected := map[string]string{"example:redstone": "红石", "example:brine": "盐水"}[x["id"].(string)]
					if expected == "" {
						continue
					}
					icon, _ := x["iconUrl"].(string)
					link, _ := x["detailUrl"].(string)
					wantAmount := float64(10)
					if b["role"] == "output" {
						wantAmount = 750
						if expected == "红石" {
							wantAmount = 1000
						}
					}
					if x["displayName"] != expected || x["resourcePublicId"] == nil || x["modSiteId"] == nil || !strings.Contains(link, "/resources/") || !strings.HasPrefix(icon, "/api/v1/") || x["amount"].(float64) != wantAmount || b["rect"] == nil || b["visual_rect"] == nil || x["unresolved"] != false || b["clickable"] != true {
						t.Fatalf("lost slot %+v %+v", x, b["role"])
					}
					f.require(t, "", "GET", icon, nil, 200)
					observed[b["role"].(string)+x["visualType"].(string)] = true
				}
			}
		}
	}
	for _, k := range []string{"inputchemical", "outputchemical", "inputfluid", "outputfluid"} {
		if !observed[k] {
			t.Fatalf("missing %s in %v", k, observed)
		}
	}
}

func TestWave1RealMekanism(t *testing.T) {
	p := os.Getenv("MCMODS_TEST_MEKANISM_ZIP")
	if p == "" {
		t.Skip("optional real Mekanism ZIP")
	}
	f := newAuditFixGRFixture(t, 8*time.Minute)
	src, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.db.Exec(f.ctx, `update mod_identifiers set identifier='mekanism' where mod_id=$1`, f.modID); err != nil {
		t.Fatal(err)
	}
	if _, err = f.db.Exec(f.ctx, `update mod_content_versions set minecraft_versions=array['1.21.1'],loaders=array['neoforge'] where id=$1`, f.versionID); err != nil {
		t.Fatal(err)
	}
	_, rev := f.imported(t, src)
	f.reviewGR(t, rev, "approved")
	cube := wave1ReadBlock(t, f, rev, "blocks", "mekanism:basic_energy_cube")
	if cube.BlockEntityModel == nil || len(cube.BlockEntityModel.Variants) != 1 || len(cube.TexturePaths) < 6 {
		t.Fatal("incomplete cube")
	}
	wave1ReadBlock(t, f, rev, "blocks", "mekanism:antiprotonic_nucleosynthesizer")
	wave1ReadBlock(t, f, rev, "blocks", "mekanism:basic_universal_cable")
	raw := f.require(t, "", "GET", "/api/v1/export-revisions/"+rev+"/entry-detail?registry=ingredients&objectId=mekanism:redstone&includeLayouts=1&locale=zh-CN", nil, 200)
	if !strings.Contains(string(raw), `"displayName":"红石"`) || !strings.Contains(string(raw), `"visualType":"chemical"`) {
		t.Fatal("missing localized redstone recipe")
	}
}
