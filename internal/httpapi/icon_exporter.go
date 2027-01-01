package httpapi

import (
	"archive/zip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"path"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
)

const iconExporterImportSource = "iconexporter"
const iconExporterVersion = "iconexporter-zip/v1"

func embeddedIconExtension(source string) string {
	if normalizeEmbeddedIconImportSource(source) == iconExporterImportSource {
		return ".zip"
	}
	return ".json"
}

// CyclopsMC IconExporter uses modid__item__metadata[__NBT].png. A variant
// with metadata or NBT must never silently replace a base registry icon.
func iconExporterID(name string) (string, bool, error) {
	parts := strings.SplitN(strings.TrimSuffix(path.Base(name), ".png"), "__", 4)
	if len(parts) < 2 || parts[0] == "" || parts[1] == "" {
		return "", false, errors.New("invalid IconExporter filename")
	}
	id := parts[0] + ":" + parts[1]
	if len(id) > 255 || !validExportResourceID(id) || !embeddedIconResourceIDPattern.MatchString(id) {
		return "", false, errors.New("invalid IconExporter identifier")
	}
	if len(parts) >= 3 {
		if _, err := strconv.ParseUint(parts[2], 10, 32); err != nil {
			return "", false, errors.New("invalid IconExporter metadata")
		}
		if parts[2] != "0" || len(parts) > 3 {
			return id, false, nil
		}
	}
	return id, true, nil
}

func readIconExporterZIP(ctx context.Context, src io.ReaderAt, size int64) (map[string]*zip.File, error) {
	if size <= 0 || size > embeddedIconImportMaxBytes {
		return nil, errors.New("invalid icon archive size")
	}
	z, err := boundedZIP(ctx, src, size, 20000)
	if err != nil || len(z.File) > 20000 {
		return nil, errors.New("invalid icon archive or member count")
	}
	files, err := validateExportZIP(z.File)
	if err != nil {
		return nil, err
	}
	icons := map[string]*zip.File{}
	var expanded, pixels uint64
	for name, file := range files {
		if err = ctx.Err(); err != nil {
			return nil, err
		}
		expanded += file.UncompressedSize64
		if expanded > 256<<20 || file.Flags&1 != 0 {
			return nil, errors.New("unsafe icon archive")
		}
		if file.FileInfo().IsDir() && file.UncompressedSize64 == 0 {
			continue
		}
		switch path.Base(name) {
		case "manifest.json", "metadata.json", "items.json", "fluids.json":
			meta, err := readExportZIPFile(file, 4<<20)
			if err != nil || !json.Valid(meta) {
				return nil, errors.New("invalid icon metadata")
			}
			continue
		}
		if path.Ext(name) != ".png" {
			return nil, errors.New("unexpected IconExporter member")
		}
		id, base, err := iconExporterID(name)
		if err != nil {
			return nil, err
		}
		raw, err := readExportZIPFile(file, maxEmbeddedIconEncodedBytes)
		if err != nil {
			return nil, err
		}
		release, err := acquireEmbeddedIconBuildSlot(ctx)
		if err != nil {
			return nil, err
		}
		img, err := decodeEmbeddedIconBytes(raw)
		release()
		if err != nil {
			return nil, err
		}
		pixels += uint64(img.Bounds().Dx() * img.Bounds().Dy())
		if pixels > 256<<20 {
			return nil, errors.New("icon archive exceeds pixel budget")
		}
		if !base {
			continue
		}
		if icons[id] != nil {
			return nil, errors.New("duplicate IconExporter registry icon")
		}
		icons[id] = file
	}
	if len(icons) == 0 {
		return nil, errors.New("no default icons in IconExporter ZIP")
	}
	return icons, nil
}

func (s *Server) indexIconExporter(ctx context.Context, archive *catalogSource, mod, version int64) (*embeddedCatalogIndex, error) {
	icons, err := readIconExporterZIP(ctx, archive.file, archive.size)
	if err != nil {
		return nil, withCatalogImportHint(err, "invalid IconExporter ZIP or PNG")
	}
	ids := make([]string, 0, len(icons))
	for id := range icons {
		ids = append(ids, id)
	}
	rows, err := s.db.Query(ctx, `select g.canonical_id,substr(g.kind_code,11)
 from game_resources g join catalog_entities e on e.id=g.entity_id
 join mod_resource_bindings b on b.resource_id=g.entity_id and b.mod_id=$1
 join mod_resource_version_details d on d.resource_id=g.entity_id and d.version_id=$2 and d.status='active'
 where g.canonical_id=any($3) and g.kind_code in ('minecraft.item','minecraft.block') and g.resolved
 and e.status='active' and e.archived_at is null order by 1,2`, mod, version, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	idx := &embeddedCatalogIndex{format: "zip", source: iconExporterImportSource, icons: icons}
	for rows.Next() {
		var entry embeddedIconCatalogEntry
		if err = rows.Scan(&entry.RegisterName, &entry.Type); err != nil {
			return nil, err
		}
		idx.entries = append(idx.entries, entry)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	if len(idx.entries) == 0 {
		return nil, catalogImportInputMessage("no existing item or block icons match this version")
	}
	return idx, nil
}

func (idx *embeddedCatalogIndex) iconExporterBatch(start int) ([]embeddedIconCatalogEntry, error) {
	var result []embeddedIconCatalogEntry
	var total uint64
	for _, entry := range idx.entries[start:] {
		file := idx.icons[entry.RegisterName]
		total += file.UncompressedSize64
		if len(result) >= embeddedIconImportBatch || total > 16<<20 {
			break
		}
		raw, err := readExportZIPFile(file, maxEmbeddedIconEncodedBytes)
		if err != nil {
			return nil, err
		}
		entry.LargeIcon = base64.StdEncoding.EncodeToString(raw)
		entry.SmallIcon = entry.LargeIcon
		result = append(result, entry)
	}
	return result, nil
}

// Stage only existing identities. Never insert placeholders or change
// resource identity, names, definitions, placements or model provenance.
func stageIconExporterSnapshots(ctx context.Context, tx pgx.Tx, resources []catalogResourceImportRow) error {
	var ids, revs, kinds, raw, regs, icons, previews []string
	for _, v := range resources {
		ids = append(ids, v.SnapshotID)
		revs = append(revs, v.RevisionID)
		kinds = append(kinds, v.KindCode)
		raw = append(raw, v.RawID)
		regs = append(regs, v.Registry)
		icons = append(icons, v.IconPath)
		previews = append(previews, v.PreviewPath)
	}
	tag, err := tx.Exec(ctx, `insert into resource_import_snapshots(id,resource_id,revision_id,registry,entry_type_code,definition_schema_version,translation_key,names,data,icon_path,preview_path)
 select src.id,g.entity_id,r.id,src.registry,d.entry_type_code,d.definition_schema_version,'',
 coalesce((select jsonb_object_agg(locale,name) from mod_resource_version_detail_localizations where version_id=d.version_id and resource_id=d.resource_id),'{}'),
 jsonb_build_object('id',g.canonical_id,'source','iconexporter'),src.icon,src.preview
 from unnest($1::text[],$2::text[],$3::text[],$4::text[],$5::text[],$6::text[],$7::text[]) src(id,revision,kind,raw,registry,icon,preview)
 join catalog_import_revisions r on r.id=src.revision
 join game_resources g on g.kind_code=src.kind and g.canonical_id=src.raw
 join mod_resource_bindings b on b.resource_id=g.entity_id and b.mod_id=r.mod_id
 join mod_resource_version_details d on d.version_id=r.target_version_id and d.resource_id=g.entity_id and d.status='active'`, ids, revs, kinds, raw, regs, icons, previews)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != int64(len(resources)) {
		return errImportBaseline
	}
	return nil
}

func publishIconExporterTx(ctx context.Context, tx pgx.Tx, revisions []string, version, actor int64) error {
	var complete bool
	err := tx.QueryRow(ctx, `with inputs as materialized (
 select s.* from resource_import_snapshots s where s.revision_id=any($1)
 ), verified as materialized (
 select m.* from catalog_import_media m join oss_files f on f.id=m.oss_file_id
 join catalog_import_revisions r on r.id=m.revision_id
 where m.revision_id=any($1) and m.media_kind='png' and m.content_type='image/png'
 and f.source='iconexporter' and f.content_type=m.content_type and f.size_bytes=m.byte_length
 and f.sha256=m.sha256 and f.scan_status in ('clean','trusted_generated')
 and ((f.status='active' and f.stored_sha256=m.sha256 and f.raster_digest=m.sha256)
 or (f.status='pending' and exists(select from catalog_import_job_artifacts a
 where a.job_id=r.job_id and a.run_token=r.import_run_token and a.oss_file_id=f.id
 and a.status='planned' and a.uploaded_at is not null and a.cleanup_reason is null)))
 ), applied as (
 update mod_resource_version_details d set icon_small_file_id=i.oss_file_id,icon_file_id=normal.oss_file_id,render_file_id=p.oss_file_id,updated_at=now(),updated_by=$3
 from inputs s join catalog_import_revisions r on r.id=s.revision_id
 join catalog_entities e on e.id=s.resource_id and e.status='active' and e.archived_at is null
 join game_resources g on g.entity_id=e.id and g.resolved and g.kind_code in ('minecraft.item','minecraft.block')
 join mod_resource_bindings b on b.resource_id=e.id and b.mod_id=r.mod_id
 join verified i on i.revision_id=s.revision_id and i.asset_path=s.icon_path and i.width=32 and i.height=32
 join verified normal on normal.revision_id=s.revision_id and normal.asset_path=regexp_replace(s.icon_path,'/32/','/128/') and normal.width=128 and normal.height=128
 join verified p on p.revision_id=s.revision_id and p.asset_path=s.preview_path and p.width=256 and p.height=256
 where d.version_id=$2 and d.resource_id=s.resource_id and d.status='active' and r.target_version_id=$2
 returning d.resource_id)
 select count(*)>0 and count(*)=(select count(*) from inputs) from applied`, revisions, version, actor).Scan(&complete)
	if err != nil {
		return err
	}
	if !complete {
		return errImportBaseline
	}
	return bumpCatalogDatasetVersionTx(ctx, tx)
}
