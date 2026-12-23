package httpapi

import (
	"archive/zip"
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
)

const (
	modExportBlockEntityIndexPath = "block_entities/index.json"
	blockEntityIndexSchema        = "mcmods-block-entity-models/v1"
	blockEntityMeshSchema         = "mcmods-uv-quad-mesh/v1"
)

type exportBlockEntityIndex struct {
	SchemaVersion   string            `json:"schema_version"`
	CoordinateSpace string            `json:"coordinate_space"`
	Count           int               `json:"count"`
	BlockEntities   []json.RawMessage `json:"block_entities"`
}

type exportBlockEntityModel struct {
	BlockID         string            `json:"block_id"`
	BlockEntityType string            `json:"block_entity_type_id"`
	ModelSource     string            `json:"model_source"`
	VariantCount    int               `json:"variant_count"`
	ModelAvailable  bool              `json:"model_available"`
	Variants        []json.RawMessage `json:"variants"`
}

type exportBlockEntityVariant struct {
	VariantID    string          `json:"variant_id"`
	OBJPath      string          `json:"obj"`
	MeshPath     string          `json:"mesh"`
	VertexCount  int             `json:"vertex_count"`
	QuadCount    int             `json:"quad_count"`
	UVSpace      string          `json:"uv_space"`
	UVComplete   bool            `json:"uv_complete"`
	TextureCount int             `json:"texture_count"`
	Textures     json.RawMessage `json:"textures"`
}

type exportBlockEntityTexture struct {
	Path string `json:"path"`
}

type exportUVQuadMesh struct {
	CoordinateSpace string
	UVSpace         string
	UVOrigin        string
	VertexCount     int
	QuadCount       int
}

type modExportBlockEntityModelRow struct {
	ID                 string
	ResourceSnapshotID string
	RevisionID         string
	BlockID            string
	BlockEntityTypeID  string
	ModelSource        string
	ModelAvailable     bool
	VariantCount       int
	Data               string
	Variants           []modExportBlockEntityVariantRow
}

type modExportBlockEntityVariantRow struct {
	ID                     string
	ModelSnapshotID        string
	VariantID              string
	OBJPath                string
	MeshPath               string
	VertexCount            int
	QuadCount              int
	CoordinateSpace        string
	UVSpace                string
	UVOrigin               string
	UVComplete             bool
	Textures               string
	RevisionID, MeshDigest string
	MeshData               string
	Data                   string
}

func deriveModExportBlockEntityModels(files map[string]*zip.File, resolver catalogResourceIdentityResolver, revisions map[string]string) ([]modExportBlockEntityModelRow, error) {
	return streamBlockEntityModels(files, resolver, revisions, nil)
}

type meshObservation struct {
	meta   exportUVQuadMesh
	digest string
	size   int64
}

func streamBlockEntityModels(files map[string]*zip.File, resolver catalogResourceIdentityResolver, revisions map[string]string, emit func([]modExportBlockEntityModelRow) error) ([]modExportBlockEntityModelRow, error) {
	cache := map[[2]string]meshObservation{}
	var expanded, batchSize int64
	indexFile := files[modExportBlockEntityIndexPath]
	if indexFile == nil {
		return nil, nil
	}
	raw, err := readExportZIPFile(indexFile, 16<<20)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", modExportBlockEntityIndexPath, err)
	}
	raw, err = projectExportAsset(modExportBlockEntityIndexPath, raw, exportAssetNormalized)
	if err != nil {
		return nil, err
	}
	var index exportBlockEntityIndex
	if err = json.Unmarshal(raw, &index); err != nil {
		return nil, fmt.Errorf("decode %s: %w", modExportBlockEntityIndexPath, err)
	}
	if index.SchemaVersion != blockEntityIndexSchema {
		return nil, fmt.Errorf("unsupported block entity model schema: %s", index.SchemaVersion)
	}
	if index.CoordinateSpace != "block_units" || index.Count != len(index.BlockEntities) {
		return nil, fmt.Errorf("invalid block entity model index metadata")
	}
	models := make([]modExportBlockEntityModelRow, 0, len(index.BlockEntities))
	seenBlocks := make(map[string]struct{}, len(index.BlockEntities))
	for _, modelRaw := range index.BlockEntities {
		var model exportBlockEntityModel
		if err = json.Unmarshal(modelRaw, &model); err != nil {
			return nil, fmt.Errorf("decode block entity model: %w", err)
		}
		model.BlockID = strings.TrimSpace(model.BlockID)
		model.BlockEntityType = strings.TrimSpace(model.BlockEntityType)
		if model.BlockID == "" || model.BlockEntityType == "" || model.VariantCount != len(model.Variants) || model.VariantCount > 1024 || len(modelRaw) > 1<<20 {
			return nil, fmt.Errorf("invalid block entity model %q", model.BlockID)
		}
		if _, duplicate := seenBlocks[model.BlockID]; duplicate {
			return nil, fmt.Errorf("duplicate block entity model %s", model.BlockID)
		}
		seenBlocks[model.BlockID] = struct{}{}
		namespace, _ := resourceParts(model.BlockID)
		revisionID, revisionErr := exportRevisionForNamespace(revisions, namespace)
		if revisionErr != nil {
			return nil, fmt.Errorf("block entity model %q: %w", model.BlockID, revisionErr)
		}
		resource := resolver.resolve(resourceKindForRegistry("blocks"), model.BlockID)
		modelID := catalogSnapshotID("block-entity-model", revisionID, resource.ID, "")
		row := modExportBlockEntityModelRow{
			ID: modelID, ResourceSnapshotID: catalogSnapshotID("resource", revisionID, resource.ID, ""),
			RevisionID: revisionID, BlockID: model.BlockID,
			BlockEntityTypeID: model.BlockEntityType, ModelSource: strings.TrimSpace(model.ModelSource),
			ModelAvailable: model.ModelAvailable, VariantCount: model.VariantCount, Data: string(modelRaw),
			Variants: make([]modExportBlockEntityVariantRow, 0, len(model.Variants)),
		}
		batchSize += int64(len(modelRaw))
		seenVariants := make(map[string]struct{}, len(model.Variants))
		for _, variantRaw := range model.Variants {
			variant, meshRaw, mesh, decodeErr := decodeExportBlockEntityVariant(files, model.BlockID, variantRaw, cache, revisionID)
			if decodeErr != nil {
				return nil, decodeErr
			}
			if _, duplicate := seenVariants[variant.VariantID]; duplicate {
				return nil, fmt.Errorf("duplicate block entity variant %s/%s", model.BlockID, variant.VariantID)
			}
			seenVariants[variant.VariantID] = struct{}{}
			key := [2]string{revisionID, variant.MeshPath}
			if meshRaw != nil {
				cache[key] = meshObservation{mesh, sha256Hex(meshRaw), int64(len(meshRaw))}
			}
			observation := cache[key]
			expanded += observation.size
			if expanded > 512<<20 {
				return nil, fmt.Errorf("expanded mesh budget exceeded")
			}
			if emit != nil && batchSize+int64(len(meshRaw)+len(variantRaw)) > maxExportWriteBatchBytes {
				if len(row.Variants) > 0 {
					models = append(models, row)
					row.Variants = nil
				}
				if err := emit(models); err != nil {
					return nil, err
				}
				models = nil
				batchSize = int64(len(modelRaw))
			}
			batchSize += int64(len(meshRaw) + len(variantRaw))
			row.Variants = append(row.Variants, modExportBlockEntityVariantRow{
				ID:              catalogSnapshotID("block-entity-variant", modelID, variant.VariantID, ""),
				ModelSnapshotID: modelID, VariantID: variant.VariantID, OBJPath: variant.OBJPath,
				MeshPath: variant.MeshPath, VertexCount: mesh.VertexCount, QuadCount: mesh.QuadCount,
				CoordinateSpace: mesh.CoordinateSpace, UVSpace: mesh.UVSpace, UVOrigin: mesh.UVOrigin,
				UVComplete: variant.UVComplete, Textures: nonEmptyJSON(variant.Textures, `[]`),
				RevisionID: revisionID, MeshDigest: observation.digest, MeshData: string(meshRaw), Data: string(variantRaw),
			})
		}
		models = append(models, row)
		if emit != nil && (len(models) >= 250 || batchSize >= 16<<20) {
			if err := emit(models); err != nil {
				return nil, err
			}
			models = nil
			batchSize = 0
		}
	}
	if emit != nil {
		return nil, emit(models)
	}
	return models, nil
}

func decodeExportBlockEntityVariant(files map[string]*zip.File, blockID string, raw json.RawMessage, cache map[[2]string]meshObservation, revision string) (exportBlockEntityVariant, []byte, exportUVQuadMesh, error) {
	var variant exportBlockEntityVariant
	var mesh exportUVQuadMesh
	if err := json.Unmarshal(raw, &variant); err != nil {
		return variant, nil, mesh, fmt.Errorf("decode block entity variant for %s: %w", blockID, err)
	}
	variant.VariantID = strings.TrimSpace(variant.VariantID)
	if variant.VariantID == "" || !validExportPath(variant.OBJPath, "block_entities/models/", ".obj") ||
		!validExportPath(variant.MeshPath, "block_entities/models/", ".mesh.json") {
		return variant, nil, mesh, fmt.Errorf("invalid block entity variant for %s", blockID)
	}
	if files[variant.OBJPath] == nil || files[variant.MeshPath] == nil {
		return variant, nil, mesh, fmt.Errorf("block entity variant %s/%s references a missing model asset", blockID, variant.VariantID)
	}
	var textures []exportBlockEntityTexture
	if err := json.Unmarshal([]byte(nonEmptyJSON(variant.Textures, `[]`)), &textures); err != nil || variant.TextureCount != len(textures) {
		return variant, nil, mesh, fmt.Errorf("invalid block entity textures for %s/%s", blockID, variant.VariantID)
	}
	for _, texture := range textures {
		if !validExportPath(texture.Path, "assets/", ".png") || files[texture.Path] == nil {
			return variant, nil, mesh, fmt.Errorf("block entity variant %s/%s references a missing texture", blockID, variant.VariantID)
		}
	}
	if cached, ok := cache[[2]string{revision, variant.MeshPath}]; ok {
		mesh = cached.meta
		if mesh.VertexCount != variant.VertexCount || mesh.QuadCount != variant.QuadCount || mesh.UVSpace != variant.UVSpace {
			return variant, nil, mesh, fmt.Errorf("inconsistent shared mesh metadata")
		}
		return variant, nil, mesh, nil
	}
	meshRaw, err := readExportZIPFile(files[variant.MeshPath], maxExportBlockEntityMeshBytes)
	if err != nil {
		return variant, nil, mesh, fmt.Errorf("read block entity mesh %s: %w", variant.MeshPath, err)
	}
	meshRaw, mesh, err = projectExportBlockEntityMesh(variant.MeshPath, meshRaw)
	if err != nil {
		return variant, nil, mesh, err
	}
	if mesh.VertexCount != variant.VertexCount || mesh.QuadCount != variant.QuadCount || mesh.UVSpace != variant.UVSpace {
		return variant, nil, mesh, fmt.Errorf("block entity variant disagrees with mesh: %s", variant.MeshPath)
	}
	return variant, meshRaw, mesh, nil
}

func persistModExportBlockEntityModels(ctx context.Context, tx pgx.Tx, models []modExportBlockEntityModelRow) error {
	if len(models) == 0 {
		return nil
	}
	if _, err := tx.Exec(ctx, `create temporary table import_block_entity_model_stage(
		id text,resource_snapshot_id text,revision_id text,block_id text,
		block_entity_type_id text,model_source text,model_available boolean,variant_count integer,data jsonb
	) on commit drop`); err != nil {
		return err
	}
	if _, err := tx.CopyFrom(ctx, pgx.Identifier{"import_block_entity_model_stage"},
		[]string{"id", "resource_snapshot_id", "revision_id", "block_id", "block_entity_type_id", "model_source", "model_available", "variant_count", "data"},
		pgx.CopyFromSlice(len(models), func(index int) ([]any, error) {
			row := models[index]
			return []any{row.ID, row.ResourceSnapshotID, row.RevisionID, row.BlockID,
				row.BlockEntityTypeID, row.ModelSource, row.ModelAvailable, row.VariantCount, row.Data}, nil
		})); err != nil {
		return fmt.Errorf("copy block entity models: %w", err)
	}
	tag, err := tx.Exec(ctx, `insert into block_entity_model_snapshots(id,resource_snapshot_id,revision_id,block_resource_id,
		block_id,block_entity_type_id,model_source,model_available,variant_count,data)
		select stage.id,stage.resource_snapshot_id,stage.revision_id,snapshot.resource_id,stage.block_id,
		stage.block_entity_type_id,stage.model_source,stage.model_available,stage.variant_count,stage.data
		from import_block_entity_model_stage stage
		join resource_import_snapshots snapshot
			on snapshot.id=stage.resource_snapshot_id and snapshot.revision_id=stage.revision_id
		on conflict(revision_id,block_id) do update set block_entity_type_id=excluded.block_entity_type_id,
		resource_snapshot_id=excluded.resource_snapshot_id,block_resource_id=excluded.block_resource_id,
		model_source=excluded.model_source,model_available=excluded.model_available,variant_count=excluded.variant_count,data=excluded.data`)
	if err != nil {
		return fmt.Errorf("persist block entity models: %w", err)
	}
	if tag.RowsAffected() != int64(len(models)) {
		return fmt.Errorf("persist block entity models: wrote %d of %d rows", tag.RowsAffected(), len(models))
	}
	variants := make([]modExportBlockEntityVariantRow, 0)
	for _, model := range models {
		variants = append(variants, model.Variants...)
	}
	if len(variants) == 0 {
		return nil
	}
	if _, err = tx.Exec(ctx, `create temporary table import_block_entity_variant_stage(
		id text,model_snapshot_id text,variant_id text,obj_path text,mesh_path text,vertex_count integer,quad_count integer,
		coordinate_space text,uv_space text,uv_origin text,uv_complete boolean,textures jsonb,mesh_revision_id text,mesh_digest text,mesh_bytes bytea,data jsonb
	) on commit drop`); err != nil {
		return err
	}
	if _, err = tx.CopyFrom(ctx, pgx.Identifier{"import_block_entity_variant_stage"},
		[]string{"id", "model_snapshot_id", "variant_id", "obj_path", "mesh_path", "vertex_count", "quad_count", "coordinate_space", "uv_space", "uv_origin", "uv_complete", "textures", "mesh_revision_id", "mesh_digest", "mesh_bytes", "data"},
		pgx.CopyFromSlice(len(variants), func(index int) ([]any, error) {
			row := variants[index]
			return []any{row.ID, row.ModelSnapshotID, row.VariantID, row.OBJPath, row.MeshPath, row.VertexCount,
				row.QuadCount, row.CoordinateSpace, row.UVSpace, row.UVOrigin, row.UVComplete, row.Textures, row.RevisionID, row.MeshDigest, []byte(row.MeshData), row.Data}, nil
		})); err != nil {
		return fmt.Errorf("copy block entity model variants: %w", err)
	}
	if _, err = tx.Exec(ctx, `insert into block_entity_meshes(revision_id,digest,payload)
 select distinct on(mesh_revision_id,mesh_digest) mesh_revision_id,mesh_digest,mesh_bytes from import_block_entity_variant_stage
 where octet_length(mesh_bytes)>0 order by mesh_revision_id,mesh_digest on conflict do nothing`); err != nil {
		return err
	}
	tag, err = tx.Exec(ctx, `insert into block_entity_model_variants(id,model_snapshot_id,variant_id,obj_path,mesh_path,
		vertex_count,quad_count,coordinate_space,uv_space,uv_origin,uv_complete,textures,mesh_revision_id,mesh_digest,data)
		select id,model_snapshot_id,variant_id,obj_path,mesh_path,vertex_count,quad_count,coordinate_space,uv_space,
		uv_origin,uv_complete,textures,mesh_revision_id,mesh_digest,data from import_block_entity_variant_stage
		on conflict(model_snapshot_id,variant_id) do update set obj_path=excluded.obj_path,mesh_path=excluded.mesh_path,
		vertex_count=excluded.vertex_count,quad_count=excluded.quad_count,coordinate_space=excluded.coordinate_space,
		uv_space=excluded.uv_space,uv_origin=excluded.uv_origin,uv_complete=excluded.uv_complete,
		textures=excluded.textures,mesh_revision_id=excluded.mesh_revision_id,mesh_digest=excluded.mesh_digest,data=excluded.data`)
	if err == nil && tag.RowsAffected() != int64(len(variants)) {
		return fmt.Errorf("variant staging count mismatch")
	}
	return err
}

func (s *Server) stageImportModels(ctx context.Context, job, token string, files map[string]*zip.File, resolver catalogResourceIdentityResolver, revisions map[string]string, graph *exportResourcePathIndex) error {
	bindings, err := deriveModExportBlockBindings(files, resolver, revisions, graph)
	if err != nil {
		return err
	}
	for i := 0; i < len(bindings); i += 500 {
		if err = s.runCatalogImportStagingTransaction(ctx, job, token, func(tx pgx.Tx) error {
			return persistModExportBlockBindings(ctx, tx, bindings[i:min(i+500, len(bindings))])
		}); err != nil {
			return err
		}
	}
	_, err = streamBlockEntityModels(files, resolver, revisions, func(batch []modExportBlockEntityModelRow) error {
		if len(batch) == 0 {
			return nil
		}
		return s.runCatalogImportStagingTransaction(ctx, job, token, func(tx pgx.Tx) error { return persistModExportBlockEntityModels(ctx, tx, batch) })
	})
	return err
}
