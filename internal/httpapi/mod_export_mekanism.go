package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// The Mekanism runtime renderers are Java code, absent from a resource
// archive. Provide a static, explicitly identified approximation only when
// the registered loader has no captured mesh or renderable model of its own.
type mekanismGeometry struct {
	mesh, obj []byte
	quads     int
}

var mekanismGeometries = map[string]mekanismGeometry{
	"energy_cube": buildMekanismGeometry(false),
	"transmitter": buildMekanismGeometry(true),
}

func buildMekanismGeometry(transmitter bool) mekanismGeometry {
	type vec [3]float64
	var faces []any
	var obj strings.Builder
	// The axes for each face are ordered so U cross V is the outside normal.
	box := func(lo, hi vec) {
		directions := [6]string{"west", "east", "down", "up", "north", "south"}
		for face, dir := range directions {
			axis := face / 2
			u, v := (axis+1)%3, (axis+2)%3
			base := lo
			var normal vec
			if face%2 == 0 {
				u, v = v, u
				normal[axis] = -1
			} else {
				base[axis] = hi[axis]
				normal[axis] = 1
			}
			vertices := make([]any, 0, 4)
			first := 4*len(faces) + 1
			for _, uv := range [][2]int{{0, 0}, {1, 0}, {1, 1}, {0, 1}} {
				p := base
				if uv[0] == 1 {
					p[u] = hi[u]
				}
				if uv[1] == 1 {
					p[v] = hi[v]
				}
				for a := range p {
					p[a] /= 16
				}
				vertices = append(vertices, map[string]any{"position": p, "uv": uv, "normal": normal})
				fmt.Fprintf(&obj, "v %g %g %g\nvt %d %d\n", p[0], p[1], p[2], uv[0], uv[1])
			}
			fmt.Fprintf(&obj, "f %d/%d %d/%d %d/%d %d/%d\n", first, first, first+1, first+1, first+2, first+2, first+3, first+3)
			faces = append(faces, map[string]any{"index": len(faces), "direction": dir, "vertices": vertices, "uv_bounds": map[string]int{"u_min": 0, "v_min": 0, "u_max": 1, "v_max": 1}})
		}
	}
	if transmitter {
		box(vec{4, 4, 4}, vec{12, 12, 12})
		box(vec{5, 5, 0}, vec{11, 11, 4})
		box(vec{5, 5, 12}, vec{11, 11, 16})
	} else {
		box(vec{.5, .5, .5}, vec{15.5, 15.5, 15.5})
		for i := range 8 {
			var lo, hi vec
			for a := range lo {
				lo[a] = float64((i>>a)&1) * 13
				hi[a] = lo[a] + 3
			}
			box(lo, hi)
		}
		for axis := range 3 {
			for _, offset := range []float64{0, 15.5} {
				lo, hi := vec{4, 4, 4}, vec{12, 12, 12}
				lo[axis], hi[axis] = offset, offset+.5
				box(lo, hi)
			}
		}
	}
	raw, _ := json.Marshal(map[string]any{"schema_version": blockEntityMeshSchema, "coordinate_space": "block_units", "uv_origin": "bottom_left", "uv_space": "source_texture_normalized", "vertex_count": len(faces) * 4, "quad_count": len(faces), "trailing_vertex_count": 0, "faces": faces})
	return mekanismGeometry{raw, []byte(obj.String()), len(faces)}
}

func attachMekanismGeometry(out *modExportEntryDetailResponse, blockID, loader string, paths map[string]struct{}) {
	name := strings.TrimPrefix(loader, "mekanism:")
	geometry, ok := mekanismGeometries[name]
	if !ok {
		return
	}
	base := "compat/mekanism/" + name
	v := modExportBlockEntityVariantDetail{VariantID: "default", OBJPath: base + ".obj", MeshPath: base + ".mesh.json", VertexCount: geometry.quads * 4, QuadCount: geometry.quads, CoordinateSpace: "block_units", UVOrigin: "bottom_left", UVSpace: "source_texture_normalized", UVComplete: true, MeshDigest: sha256Hex(geometry.mesh), MeshBytes: int64(len(geometry.mesh))}
	v.MeshURL = "/api/v1/export-revisions/" + out.RevisionID + "/assets/content?path=" + url.QueryEscape(v.MeshPath)
	for _, p := range out.TexturePaths {
		tex := map[string]any{"path": p, "uv_transform_required": false}
		if strings.HasSuffix(p, "/models/energy_cube.png") {
			v.Textures = append([]map[string]any{tex}, v.Textures...)
		} else {
			v.Textures = append(v.Textures, tex)
		}
	}
	m := out.BlockEntityModel
	if m == nil {
		m = &modExportBlockEntityModelDetail{BlockID: blockID, BlockEntityType: blockID}
		out.BlockEntityModel = m
	}
	m.ModelSource = "mekanism_static_compat"
	m.Variants = []modExportBlockEntityVariantDetail{v}
	m.ModelAvailable = true
	out.ModelAvailable = true
	paths[v.MeshPath], paths[v.OBJPath] = struct{}{}, struct{}{}
}

// Fixed paths and bytes only. Authorization is the normal revision asset
// check, followed by evidence of the corresponding loader in this revision.
func (s *Server) serveMekanismGeometry(w http.ResponseWriter, r *http.Request, rev, p string) {
	for name, geometry := range mekanismGeometries {
		base := "compat/mekanism/" + name
		if p != base+".mesh.json" && p != base+".obj" {
			continue
		}
		var found bool
		if err := s.db.QueryRow(r.Context(), `select exists(select from catalog_import_text_assets where revision_id=$1 and asset_path like 'assets/%/models/%.json' and json_content->>'loader'=$2)`, rev, "mekanism:"+name).Scan(&found); err != nil {
			writeError(w, 500, "failed to read model loader")
			return
		}
		if !found {
			break
		}
		mime, data := "application/json", geometry.mesh
		if strings.HasSuffix(p, ".obj") {
			mime, data = "model/obj", geometry.obj
		}
		writeCheckedExportBytes(w, r, mime, sha256Hex(data), data)
		return
	}
	writeError(w, 404, "asset not found")
}
