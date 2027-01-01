package httpapi

import (
	"archive/zip"
	"context"
	"encoding/json"
	"fmt"
	"path"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"
)

type modExportBlockBinding struct {
	RevisionID              string
	BlockID                 string
	ItemID                  string
	BlockResourceSnapshotID string
	ItemResourceSnapshotID  string
	Blockstate              string
	ItemModel               string
	ModelPaths              []string
	TexturePaths            []string
}

type exportRegistryLinkEntry struct {
	ID        string `json:"id"`
	Namespace string `json:"namespace"`
	Path      string `json:"path"`
	Item      string `json:"item"`
	Block     string `json:"block"`
}

type exportRegistryLinkDocument struct {
	Registry string                    `json:"registry"`
	Entries  []exportRegistryLinkEntry `json:"entries"`
}

// Models and textures have independent namespaces. The same resource
// location often names both a model JSON and its PNG.
type exportAssetReference struct {
	value   string
	texture bool
}

type exportResourcePathIndex struct {
	files    map[string]*zip.File
	models   map[string]map[string]string
	textures map[string]map[string]string
	refs     map[string][]exportAssetReference
	edges    int
	expanded int
}

func deriveModExportBlockBindings(files map[string]*zip.File, resolver catalogResourceIdentityResolver, revisions map[string]string, graphs ...*exportResourcePathIndex) ([]modExportBlockBinding, error) {
	blocks, err := readExportRegistryLinks(files["registries/blocks.json"])
	if err != nil {
		return nil, fmt.Errorf("derive block bindings: %w", err)
	}
	items, err := readExportRegistryLinks(files["registries/items.json"])
	if err != nil {
		return nil, fmt.Errorf("derive item bindings: %w", err)
	}
	itemsByBlock := make(map[string]string, len(items))
	for _, item := range items {
		if item.Block != "" {
			itemsByBlock[item.Block] = item.ID
		}
	}
	var index *exportResourcePathIndex
	if len(graphs) > 0 {
		index = graphs[0]
	} else {
		index = newExportResourcePathIndex(files, revisions)
	}
	result := make([]modExportBlockBinding, 0, len(blocks))
	for _, block := range blocks {
		revisionID, revisionErr := exportRevisionForNamespace(revisions, block.Namespace)
		if revisionErr != nil {
			return nil, fmt.Errorf("block binding %q: %w", block.ID, revisionErr)
		}
		itemID := strings.TrimSpace(block.Item)
		if itemID == "" {
			itemID = itemsByBlock[block.ID]
		}
		blockstate := exportBlockstatePath(block)
		if files[blockstate] == nil {
			blockstate = ""
		}
		itemModel := exportItemModelPath(defaultString(itemID, block.ID))
		if files[itemModel] == nil {
			itemModel = ""
		}
		modelPaths, texturePaths, collectErr := index.collect(revisionID, block.Namespace, blockstate, itemModel)
		if collectErr != nil {
			return nil, fmt.Errorf("derive block resources %s: %w", block.ID, collectErr)
		}
		blockResource := resolver.resolve("minecraft.block", block.ID)
		itemResourceSnapshotID := ""
		if itemID != "" {
			itemResource := resolver.resolve("minecraft.item", itemID)
			itemResourceSnapshotID = catalogSnapshotID("resource", revisionID, itemResource.ID, "")
		}
		result = append(result, modExportBlockBinding{
			RevisionID: revisionID, BlockID: block.ID, ItemID: itemID,
			BlockResourceSnapshotID: catalogSnapshotID("resource", revisionID, blockResource.ID, ""),
			ItemResourceSnapshotID:  itemResourceSnapshotID,
			Blockstate:              blockstate, ItemModel: itemModel,
			ModelPaths: modelPaths, TexturePaths: texturePaths,
		})
	}
	sort.Slice(result, func(left, right int) bool {
		if result[left].RevisionID == result[right].RevisionID {
			return result[left].BlockID < result[right].BlockID
		}
		return result[left].RevisionID < result[right].RevisionID
	})
	return result, nil
}

func readExportRegistryLinks(file *zip.File) ([]exportRegistryLinkEntry, error) {
	if file == nil {
		return nil, nil
	}
	raw, err := readExportZIPFile(file, maxExportSingleFileSize)
	if err != nil {
		return nil, err
	}
	var document exportRegistryLinkDocument
	if err = json.Unmarshal(raw, &document); err != nil {
		return nil, err
	}
	return document.Entries, nil
}

func newExportResourcePathIndex(files map[string]*zip.File, revisions map[string]string) *exportResourcePathIndex {
	index := &exportResourcePathIndex{
		files: files, models: make(map[string]map[string]string), textures: make(map[string]map[string]string),
		refs: map[string][]exportAssetReference{},
	}
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	// Later entries win the extensionless name. JSON precedes OBJ then MTL.
	priority := func(n string) int { return map[string]int{".json": 3, ".obj": 2, ".mtl": 1, ".png": 2}[path.Ext(n)] }
	sort.Slice(names, func(i, j int) bool {
		a, b := priority(names[i]), priority(names[j])
		if a == b {
			return names[i] < names[j]
		}
		return a < b
	})
	for _, assetPath := range names {
		revisionID := exportRevisionForPath(revisions, assetPath)
		if revisionID == "" {
			continue
		}
		if resourceID, aliases, ok := exportAssetResourceIDs(assetPath, "models"); ok {
			if index.models[revisionID] == nil {
				index.models[revisionID] = make(map[string]string)
			}
			index.models[revisionID][assetPath] = assetPath
			index.models[revisionID][resourceID] = assetPath
			for _, alias := range aliases {
				index.models[revisionID][alias] = assetPath
			}
		}
		if resourceID, aliases, ok := exportAssetResourceIDs(assetPath, "textures"); ok {
			if index.textures[revisionID] == nil {
				index.textures[revisionID] = make(map[string]string)
			}
			index.textures[revisionID][assetPath] = assetPath
			index.textures[revisionID][resourceID] = assetPath
			for _, alias := range aliases {
				index.textures[revisionID][alias] = assetPath
			}
		}
	}
	return index
}

func (index *exportResourcePathIndex) collect(revisionID, defaultNamespace string, roots ...string) ([]string, []string, error) {
	models := make(map[string]struct{})
	textures := make(map[string]struct{})
	visited := make(map[string]struct{})
	queue := make([]string, 0, len(roots)+8)
	for _, root := range roots {
		if root != "" {
			queue = append(queue, root)
		}
	}
	for len(queue) > 0 {
		assetPath := queue[0]
		queue = queue[1:]
		if _, exists := visited[assetPath]; exists {
			continue
		}
		visited[assetPath] = struct{}{}
		if strings.Contains(assetPath, "/models/") {
			models[assetPath] = struct{}{}
		}
		if ext := path.Ext(assetPath); ext != ".json" && ext != ".obj" && ext != ".mtl" {
			continue
		}
		refs, ok := index.refs[assetPath]
		if !ok {
			raw, err := readExportZIPFile(index.files[assetPath], exportMemberLimit(assetPath))
			if err != nil {
				return nil, nil, err
			}
			projected, err := projectExportAsset(assetPath, raw, registeredExportAssetPurpose(assetPath))
			if err != nil {
				return nil, nil, err
			}
			if err = index.record(assetPath, projected); err != nil {
				return nil, nil, err
			}
			refs = index.refs[assetPath]
		}
		index.expanded += len(refs)
		if len(visited) > 4096 || index.expanded > 2_000_000 {
			return nil, nil, fmt.Errorf("model reference budget exceeded")
		}
		ns := defaultString(exportAssetNamespace(assetPath), defaultNamespace)
		for _, ref := range refs {
			for _, candidate := range exportResourceReferenceCandidates(ref.value, ns) {
				if ref.texture {
					if p := index.textures[revisionID][candidate]; p != "" {
						textures[p] = struct{}{}
						break
					}
				} else if p := index.models[revisionID][candidate]; p != "" {
					queue = append(queue, p)
					break
				}
			}
		}
	}
	return sortedExportPaths(models), sortedExportPaths(textures), nil
}

func (index *exportResourcePathIndex) record(name string, raw []byte) error {
	seen := map[exportAssetReference]struct{}{}
	var data any
	if ext := path.Ext(name); ext == ".obj" || ext == ".mtl" {
		// Both the importer and the repair path walk only registered projection
		// output. Normalize relative references within the owning asset namespace.
		for line := range strings.SplitSeq(string(raw), "\n") {
			fields := strings.Fields(line)
			if len(fields) < 2 {
				continue
			}
			texture := ext == ".mtl" && (strings.HasPrefix(fields[0], "map_") || fields[0] == "bump" || fields[0] == "norm")
			suffix := ".mtl"
			if texture {
				suffix = ".png"
			} else if fields[0] != "mtllib" {
				continue
			}
			for _, file := range fields[1:] {
				if exportWavefrontReference(name, file, suffix) {
					seen[exportAssetReference{path.Join(path.Dir(name), file), texture}] = struct{}{}
				}
			}
		}
	} else if err := json.Unmarshal(raw, &data); err != nil {
		return err
	}
	var walk func(any, string)
	walk = func(v any, k string) {
		switch x := v.(type) {
		case map[string]any:
			for key, value := range x {
				if k == "children" || k == "perspectives" {
					if _, ok := value.(string); ok {
						key = "model"
					}
				}
				if k == "textures" {
					key = "texture"
				}
				walk(value, key)
			}
		case []any:
			for _, item := range x {
				walk(item, k)
			}
		case string:
			if k == "model" || k == "parent" || k == "texture" || k == "loader_model" || k == "no_data" || k == "emitting" || k == "mtl_override" || k == "base" {
				seen[exportAssetReference{value: x, texture: k == "texture"}] = struct{}{}
			}
		}
	}
	walk(data, "")
	index.edges += len(seen)
	if index.edges > 500000 || len(seen) > 4096 {
		return fmt.Errorf("model dependency graph exceeds budget")
	}
	refs := make([]exportAssetReference, 0, len(seen))
	for ref := range seen {
		refs = append(refs, ref)
	}
	sort.Slice(refs, func(i, j int) bool {
		if refs[i].value == refs[j].value {
			return !refs[i].texture && refs[j].texture
		}
		return refs[i].value < refs[j].value
	})
	index.refs[name] = refs
	return nil
}

func persistModExportBlockBindings(ctx context.Context, tx pgx.Tx, bindings []modExportBlockBinding) error {
	if len(bindings) == 0 {
		return nil
	}
	if _, err := tx.Exec(ctx, `create temp table import_block_links(revision text,block_id text,item_id text,state text,model text,models text[],textures text[]) on commit drop`); err != nil {
		return err
	}
	if err := copyImportRows(ctx, tx, "import_block_links", []string{"revision", "block_id", "item_id", "state", "model", "models", "textures"}, len(bindings), func(i int) ([]any, error) {
		b := bindings[i]
		return []any{b.RevisionID, b.BlockResourceSnapshotID, b.ItemResourceSnapshotID, b.Blockstate, b.ItemModel, b.ModelPaths, b.TexturePaths}, nil
	}); err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, `insert into game_resource_asset_bindings(snapshot_id,item_resource_id,block_resource_id,blockstate_path,item_model_path,model_paths,texture_paths)
 select b.id,i.resource_id,b.resource_id,l.state,l.model,l.models,l.textures from import_block_links l
 join resource_import_snapshots b on b.id=l.block_id and b.revision_id=l.revision
 left join resource_import_snapshots i on i.id=l.item_id and i.revision_id=l.revision
 on conflict(snapshot_id) do update set item_resource_id=excluded.item_resource_id,block_resource_id=excluded.block_resource_id,
 blockstate_path=excluded.blockstate_path,item_model_path=excluded.item_model_path,model_paths=excluded.model_paths,texture_paths=excluded.texture_paths`)
	if err == nil && tag.RowsAffected() != int64(len(bindings)) {
		return fmt.Errorf("missing block snapshot")
	}
	return err
}

func exportBlockstatePath(entry exportRegistryLinkEntry) string {
	if entry.Namespace == "" || entry.Path == "" {
		ns, local, ok := strings.Cut(entry.ID, ":")
		if !ok || !validExportResourceID(entry.ID) {
			return ""
		}
		entry.Namespace, entry.Path = ns, local
	}
	return "assets/" + strings.ToLower(entry.Namespace) + "/blockstates/" + entry.Path + ".json"
}

func exportItemModelPath(itemID string) string {
	namespace, objectPath, ok := strings.Cut(strings.TrimSpace(itemID), ":")
	if !ok || namespace == "" || objectPath == "" {
		return ""
	}
	return "assets/" + strings.ToLower(namespace) + "/models/item/" + objectPath + ".json"
}

func exportAssetResourceIDs(assetPath, directory string) (string, []string, bool) {
	parts := strings.Split(assetPath, "/")
	if len(parts) < 5 || parts[0] != "assets" || parts[2] != directory {
		return "", nil, false
	}
	namespace := strings.ToLower(parts[1])
	relative := strings.Join(parts[3:], "/")
	extension := path.Ext(relative)
	if extension == "" {
		return "", nil, false
	}
	withoutExtension := strings.TrimSuffix(relative, extension)
	resourceID := namespace + ":" + withoutExtension
	aliases := []string{namespace + ":" + directory + "/" + relative, namespace + ":" + relative}
	return resourceID, aliases, true
}

func exportAssetNamespace(assetPath string) string {
	parts := strings.Split(assetPath, "/")
	if len(parts) >= 3 && parts[0] == "assets" {
		return strings.ToLower(parts[1])
	}
	return ""
}

func exportResourceReferenceCandidates(value, defaultNamespace string) []string {
	value = strings.TrimSpace(strings.ReplaceAll(value, "\\", "/"))
	if value == "" || strings.HasPrefix(value, "#") || strings.ContainsAny(value, " \t\r\n") {
		return nil
	}
	if strings.HasPrefix(value, "assets/") {
		return []string{value}
	}
	if !strings.Contains(value, ":") {
		value = defaultNamespace + ":" + value
	}
	withoutExtension := strings.TrimSuffix(value, path.Ext(value))
	if withoutExtension == value {
		return []string{value}
	}
	return []string{value, withoutExtension}
}

func sortedExportPaths(values map[string]struct{}) []string {
	result := make([]string, 0, len(values))
	for value := range values {
		result = append(result, value)
	}
	sort.Strings(result)
	return result
}
