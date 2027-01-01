package httpapi

import (
	"context"
	"errors"
	"path"
	"strings"

	"github.com/jackc/pgx/v5"
)

// Re-walk projected model dependencies to repair historical model_paths
// arrays. Only rows belonging to this authorized revision are
// eligible. A reference is never an arbitrary HTTP or filesystem path.
func modelDependencyPath(source string, ref exportAssetReference) string {
	ns := exportAssetNamespace(source)
	for _, value := range exportResourceReferenceCandidates(ref.value, ns) {
		if strings.HasPrefix(value, "assets/") {
			return value
		}
		namespace, local, ok := strings.Cut(value, ":")
		if !ok || namespace == "" || local == "" {
			continue
		}
		dir, ext := "models", ".json"
		if ref.texture {
			dir, ext = "textures", ".png"
		}
		local = strings.TrimPrefix(local, dir+"/")
		if !strings.HasSuffix(local, ext) && !strings.HasSuffix(local, ".obj") && !strings.HasSuffix(local, ".mtl") {
			local += ext
		}
		return "assets/" + namespace + "/" + dir + "/" + local
	}
	return ""
}

func (s *Server) resolveEntryModels(ctx context.Context, resourceID int64, out *modExportEntryDetailResponse) (int64, error) {
	rev := out.RevisionID
	var block, item int64
	var blockID, state, itemModel string
	var models, textures []string
	err := s.db.QueryRow(ctx, `select b.block_resource_id,coalesce(b.item_resource_id,0),g.canonical_id,b.blockstate_path,b.item_model_path,b.model_paths,b.texture_paths
 from game_resource_asset_bindings b join resource_import_snapshots snap on snap.id=b.snapshot_id
 join game_resources g on g.entity_id=b.block_resource_id
 where snap.revision_id=$1 and (b.block_resource_id=$2 or b.item_resource_id=$2 or ($3='items' and g.canonical_id=$4))
 order by (b.block_resource_id=$2) desc,(b.item_resource_id=$2) desc nulls last,b.block_resource_id limit 1`, rev, resourceID, out.Registry, out.ObjectID).Scan(&block, &item, &blockID, &state, &itemModel, &models, &textures)
	if errors.Is(err, pgx.ErrNoRows) {
		blockID = out.ObjectID
		if out.Registry == "blocks" {
			block = resourceID
		}
	} else if err != nil {
		return 0, err
	}
	ns, id, _ := strings.Cut(blockID, ":")
	if state == "" {
		state = "assets/" + ns + "/blockstates/" + id + ".json"
	}
	if itemModel == "" {
		itemModel = exportItemModelPath(out.ObjectID)
	}
	roots := append([]string{state, itemModel}, models...)
	if block != 0 {
		out.BlockEntityModel, err = s.loadModExportBlockEntityModel(ctx, rev, block)
		if err != nil {
			return 0, err
		}
	}
	if m := out.BlockEntityModel; m != nil {
		for _, v := range m.Variants {
			roots = append(roots, v.OBJPath)
			for _, tex := range v.Textures {
				if p, ok := tex["path"].(string); ok {
					textures = append(textures, p)
				}
			}
		}
	}
	paths := map[string]struct{}{}
	raster := map[string]struct{}{}
	for _, p := range textures {
		if p != "" {
			raster[p] = struct{}{}
		}
	}
	index := exportResourcePathIndex{refs: map[string][]exportAssetReference{}}
	seen := map[string]bool{}
	budget := 32 << 20
	loader := ""
	for depth := 0; len(roots) > 0; depth++ {
		if depth >= 32 || len(roots) > 16384 || len(seen) > 4096 {
			return 0, errModelGraphLimit
		}
		batch := []string{}
		for _, p := range roots {
			if p == "" || seen[p] {
				continue
			}
			seen[p] = true
			switch registeredExportAssetPurpose(p) {
			case exportAssetModel, exportAssetBlockstate, exportAssetOBJ, exportAssetMTL:
				batch = append(batch, p)
			}
		}
		if len(batch) == 0 {
			break
		}
		roots = nil
		// Bound each document in SQL, and the whole graph while reading the rows.
		rows, e := s.db.Query(ctx, `select asset_path,case when octet_length(doc)<=$3 then doc end,coalesce(json_content->>'loader',''),
  coalesce(json_content ? 'elements' or json_content ? 'children' or json_content->>'parent' like '%block/cube%',false)
  from catalog_import_text_assets cross join lateral (select coalesce(nullif(json_content::text,'null'),text_content,'') doc) d
  where revision_id=$1 and asset_path=any($2) order by asset_path`, rev, batch, maxExportResponseBytes)
		if e != nil {
			return 0, e
		}
		for rows.Next() {
			var p, kind string
			var data []byte
			var geometry bool
			if e = rows.Scan(&p, &data, &kind, &geometry); e != nil {
				rows.Close()
				return 0, e
			}
			budget -= len(data)
			if budget < 0 || len(data) == 0 {
				rows.Close()
				return 0, errModelGraphLimit
			}
			if p == state {
				out.BlockstatePath = p
			}
			if kind == "mekanism:energy_cube" || kind == "mekanism:transmitter" {
				loader = kind
			}
			if geometry || path.Ext(p) == ".obj" {
				out.ModelAvailable = true
			}
			paths[p] = struct{}{}
			if e = index.record(p, data); e != nil {
				rows.Close()
				return 0, e
			}
			// Older exports stripped the data_based selectors but retained the
			// registered offline/unlit model documents.
			if kind == "mekanism:data_based" {
				for _, suffix := range []string{"_unlit.json", "_lit.json", "_offline.json"} {
					roots = append(roots, strings.TrimSuffix(p, ".json")+suffix)
				}
			}
			for _, ref := range index.refs[p] {
				next := modelDependencyPath(p, ref)
				if next == "" {
					continue
				}
				if ref.texture {
					raster[next] = struct{}{}
				} else if !seen[next] {
					roots = append(roots, next)
				}
			}
		}
		if e = finishRows(rows); e != nil {
			return 0, e
		}
	}
	if len(raster) > 4096 {
		return 0, errModelGraphLimit
	}
	if len(raster) > 0 {
		err = s.db.QueryRow(ctx, `select array(select ref.icon_path from unnest($2::text[]) refpath(path)
  cross join lateral(select $1::text revision_id,refpath.path icon_path) ref
  where `+registeredRasterSQL("ref", "icon_path")+`<>'' order by ref.icon_path)`, rev, sortedExportPaths(raster)).Scan(&out.TexturePaths)
		if err != nil {
			return 0, err
		}
		for _, p := range out.TexturePaths {
			paths[p] = struct{}{}
		}
	}
	if m := out.BlockEntityModel; m != nil {
		for _, v := range m.Variants {
			if v.MeshDigest != "" && v.MeshPath != "" {
				paths[v.MeshPath] = struct{}{}
				out.ModelAvailable = true
			}
		}
	}
	if !out.ModelAvailable && loader != "" && len(out.TexturePaths) > 0 && (out.BlockEntityModel == nil || len(out.BlockEntityModel.Variants) == 0) {
		attachMekanismGeometry(out, blockID, loader, paths)
	}
	out.ModelAssetPaths = sortedExportPaths(paths)
	return item, nil
}

var errModelGraphLimit = errors.New("model dependency graph exceeds delivery budget")
