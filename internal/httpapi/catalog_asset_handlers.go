package httpapi

import (
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

func (s *Server) catalogResourceAsset(w http.ResponseWriter, r *http.Request) {
	publicID := strings.ToLower(strings.TrimSpace(r.PathValue("publicId")))
	assetKind := strings.ToLower(strings.TrimSpace(r.PathValue("assetKind")))
	if !validCatalogPublicID(publicID) || (assetKind != "icon" && assetKind != "icon-small" && assetKind != "render") {
		writeError(w, http.StatusBadRequest, "catalog resource asset path is invalid")
		return
	}
	versionColumn := "detail.icon_file_id"
	definitionColumn := "definition.icon_file_id"
	if assetKind == "icon-small" {
		versionColumn = "detail.icon_small_file_id"
	} else if assetKind == "render" {
		versionColumn = "detail.render_file_id"
		definitionColumn = "definition.render_file_id"
	}
	var objectKey, contentType string
	versionPublicID := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("version")))
	if versionPublicID != "" && !validCatalogPublicID(versionPublicID) {
		writeError(w, http.StatusBadRequest, "catalog resource version is invalid")
		return
	}
	if assetKind == "icon-small" {
		versionColumn += ",detail.icon_file_id"
	}
	lookup := func(q ossConfigQueryRower) error {
		return q.QueryRow(r.Context(), `with visible as materialized(
 select entity.id from catalog_entities entity where entity.public_id=$1 and entity.entity_type='resource' and `+visibleResourceSQL("entity")+`)
 select f.object_key,f.content_type from (
 select choice.id,choice.rank,detail.updated_at,version.id tie from visible e
 join mod_resource_version_details detail on detail.resource_id=e.id and detail.status='active'
 join mod_content_versions version on version.id=detail.version_id and version.status='active'
 join mods m on m.id=version.mod_id and m.review_status='approved'
 cross join lateral unnest(array[`+versionColumn+`]) with ordinality choice(id,rank)
 where ($2='' or version.public_id=$2)
 union all select `+definitionColumn+`,3,null,0 from visible e join catalog_resource_definitions definition on definition.resource_id=e.id
 ) pick join oss_files f on f.id=pick.id and f.status='active' and f.scan_status in ('clean','trusted_generated')
 order by pick.rank,pick.updated_at desc,pick.tie desc limit 1`, publicID, versionPublicID).Scan(&objectKey, &contentType)
	}
	err := lookup(s.db)
	if errors.Is(err, pgx.ErrNoRows) {
		snapshotColumn := "snapshot.icon_path"
		if assetKind == "render" {
			snapshotColumn = "snapshot.preview_path"
		}
		var revisionID, assetPath string
		err = s.db.QueryRow(r.Context(), `select snapshot.revision_id,`+snapshotColumn+`
 from catalog_entities entity join resource_import_snapshots snapshot on snapshot.resource_id=entity.id
 join catalog_import_revisions revision on revision.id=snapshot.revision_id
 join mod_content_versions v on v.id=revision.target_version_id
 where entity.public_id=$1 and entity.entity_type='resource' and `+visibleResourceSQL("entity")+` and `+publicImportRevisionSQL+`
 and ($2='' or v.public_id=$2) and `+snapshotColumn+`<>'' order by coalesce(revision.activated_at,revision.created_at) desc,snapshot.id desc limit 1`, publicID, versionPublicID).Scan(&revisionID, &assetPath)
		if errors.Is(err, pgx.ErrNoRows) {
			writeError(w, http.StatusNotFound, "catalog resource asset does not exist")
			return
		}
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to load imported catalog resource asset")
			return
		}
		s.serveModExportMedia(w, r, revisionID, assetPath)
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load catalog resource asset")
		return
	}
	s.redirectCatalogOSSAsset(anonymousPublicRasterRedirect(w, true), r, objectKey, contentType, func(tx pgx.Tx) error {
		previous := objectKey
		if e := lookup(tx); e != nil {
			return e
		}
		if previous != objectKey {
			return errOSSCompletedIdentityConflict
		}
		return nil
	})
}

func (s *Server) catalogRecipeTemplateBackground(w http.ResponseWriter, r *http.Request) {
	publicID := strings.ToLower(strings.TrimSpace(r.PathValue("publicId")))
	if !validCatalogPublicID(publicID) {
		writeError(w, http.StatusBadRequest, "recipe template publicId is invalid")
		return
	}
	var objectKey, contentType string
	lookup := func(q ossConfigQueryRower) error {
		return q.QueryRow(r.Context(), `select file.object_key,file.content_type
		from catalog_entities entity
		join recipe_layout_templates template on template.entity_id=entity.id
		join catalog_entities type_entity on type_entity.id=template.recipe_type_id
		join oss_files file on file.id=template.background_file_id
		where entity.public_id=$1 and entity.entity_type='recipe_template' and entity.status='active'
		  and entity.archived_at is null and `+publicCatalogEntitySQL("entity", "recipe_template")+` and type_entity.status='active' and type_entity.archived_at is null
		  and file.status='active' and file.scan_status in ('clean','trusted_generated')`, publicID).Scan(&objectKey, &contentType)
	}
	err := lookup(s.db)
	if errors.Is(err, pgx.ErrNoRows) {
		var revisionID, assetPath string
		err = s.db.QueryRow(r.Context(), `select snapshot.revision_id,snapshot.background_path
			from catalog_entities entity join recipe_layout_templates template on template.entity_id=entity.id
			join catalog_entities type_entity on type_entity.id=template.recipe_type_id
			join recipe_template_import_snapshots snapshot on snapshot.id=template.import_snapshot_id
			where entity.public_id=$1 and entity.entity_type='recipe_template' and entity.status='active'
			  and entity.archived_at is null and `+publicCatalogEntitySQL("entity", "recipe_template")+` and type_entity.status='active' and type_entity.archived_at is null
			  and template.background_file_id is null and snapshot.background_path<>'' and exists(select from catalog_import_revisions revision where revision.id=snapshot.revision_id and `+publicImportRevisionSQL+`)`, publicID).
			Scan(&revisionID, &assetPath)
		if errors.Is(err, pgx.ErrNoRows) {
			writeError(w, http.StatusNotFound, "recipe template background does not exist")
			return
		}
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to load imported recipe template background")
			return
		}
		s.serveModExportMedia(w, r, revisionID, assetPath)
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load recipe template background")
		return
	}
	s.redirectCatalogOSSAsset(anonymousPublicRasterRedirect(w, true), r, objectKey, contentType, func(tx pgx.Tx) error {
		previous := objectKey
		if e := lookup(tx); e != nil {
			return e
		}
		if previous != objectKey {
			return errOSSCompletedIdentityConflict
		}
		return nil
	})
}

func (s *Server) redirectCatalogOSSAsset(w http.ResponseWriter, r *http.Request, objectKey, contentType string, recheck func(pgx.Tx) error) {
	if !safeRasterContentType(contentType) {
		writeError(w, http.StatusUnsupportedMediaType, "catalog asset is not an image")
		return
	}
	ctx := r.Context()
	cfg, err := s.ossConfigFromSettingsStrictWithQueryer(ctx, s.db)
	if err != nil || !cfg.Enabled {
		writeError(w, 503, "storage unavailable")
		return
	}
	var revisionID, assetPath string
	e := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		if e := s.lockOSSSettingsRevision(ctx, tx, cfg); e != nil {
			return e
		}
		var id int64
		var source string
		if e := tx.QueryRow(ctx, `select id,source from oss_files file where object_key=$1 and content_type=$2 and bucket=$3 and region=$4 and api_endpoint=$5 and use_cname=$6 and `+trustedRasterFileSQL+` for share`, objectKey, contentType, cfg.Bucket, cfg.Region, cfg.Endpoint, cfg.UseCName).Scan(&id, &source); e != nil {
			return e
		}
		if err := recheck(tx); err != nil {
			return err
		}
		// A version file may point at the generated raster directly. Do not
		// bypass the export delivery policy just because that file ID exists.
		err := tx.QueryRow(ctx, `select m.revision_id,m.asset_path from catalog_import_media m
 join catalog_import_revisions revision on revision.id=m.revision_id
 where m.oss_file_id=$1 and m.media_kind='png' and `+publicImportRevisionSQL+`
 order by revision.created_at desc limit 1`, id).Scan(&revisionID, &assetPath)
		if errors.Is(err, pgx.ErrNoRows) && source != "mcmods_exporter" {
			return nil
		}
		return err
	})
	if e != nil {
		if errors.Is(e, pgx.ErrNoRows) || errors.Is(e, errOSSCompletedIdentityConflict) {
			writeError(w, 404, "asset unavailable")
		} else {
			writeError(w, 503, "storage unavailable")
		}
		return
	}
	if revisionID != "" {
		s.serveModExportMedia(w, r, revisionID, assetPath)
		return
	}
	w.Header().Set("Cache-Control", "private, no-store")
	ttl := time.Duration(cfg.DownloadURLTTLMinutes) * time.Minute
	if ttl <= 0 || ttl > time.Hour {
		ttl = 15 * time.Minute
	}
	access, e := s.resolveOSSObjectAccessWithConfig(ctx, cfg, objectKey, ossObjectAccessOptions{Expires: ttl})
	if e != nil {
		writeError(w, 503, "storage unavailable")
		return
	}
	http.Redirect(w, r, access.URL, http.StatusTemporaryRedirect)
}

func catalogResourceAssetURL(id, kind, version string) string {
	path := "/api/v1/catalog/resources/" + url.PathEscape(id) + "/" + url.PathEscape(kind)
	if version != "" {
		path += "?version=" + url.QueryEscape(version)
	}
	return path
}
