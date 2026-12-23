package httpapi

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5"
)

// The submitter, not a reviewer with broader permissions, must still be allowed
// to publish every image. The approval transaction holds the locks through commit.
func (s *Server) revalidatePublicationImages(w http.ResponseWriter, r *http.Request, tx pgx.Tx, revisionID int64, kind string, parent int64, icon *string, images []modGalleryImagePayload) bool {
	if *icon == "" && len(images) == 0 {
		return true
	}
	ctx := r.Context()
	var owner int64
	if err := tx.QueryRow(ctx, `select coalesce(submitted_by,0) from change_requests where proposed_revision_id=$1`, revisionID).Scan(&owner); err != nil {
		writeError(w, 500, "failed to read image owner")
		return false
	}
	if *icon != "" {
		cfg, err := s.ossConfigFromSettingsStrictWithQueryer(ctx, tx)
		if err != nil {
			writeError(w, 503, "project icon validation is unavailable")
			return false
		}
		*icon, err = validateStoredProjectIconURL(ctx, tx, cfg, *icon, "", owner)
		if err != nil {
			if errors.Is(err, errInvalidStoredProjectIcon) {
				writeProjectBindingConflict(w, errProjectBindingChanged)
			} else {
				writeError(w, 503, "project icon validation is unavailable")
			}
			return false
		}
	}
	validate := validateModGalleryFilesTx
	if kind == "modpack" {
		validate = validateModpackGalleryFilesTx
	}
	if err := validate(ctx, tx, parent, owner, images); err != nil {
		writeProjectBindingConflict(w, errProjectBindingChanged)
		return false
	}
	return true
}

func lockProjectGallery(ctx context.Context, tx pgx.Tx, kind string, parent int64, images []modGalleryImagePayload) error {
	if len(images) == 0 {
		return nil
	}
	ids := make([]string, len(images))
	for i, img := range images {
		ids[i] = img.FileID
	}
	// Lock before the separate binding check, so READ COMMITTED sees a concurrent winner.
	if _, err := tx.Exec(ctx, `select id from oss_files where public_id=any($1::text[]) order by id for update`, ids); err != nil {
		return err
	}
	var used bool
	if err := tx.QueryRow(ctx, `select exists(select from oss_files f where f.public_id=any($1::text[]) and (
 exists(select from mod_gallery_images g where g.oss_file_id=f.id and ($2<>'mod' or g.mod_id<>$3)) or
 exists(select from modpack_gallery_images g where g.oss_file_id=f.id and ($2<>'modpack' or g.modpack_id<>$3))))`, ids, kind, parent).Scan(&used); err != nil {
		return err
	}
	if used {
		return errProjectBindingChanged
	}
	return nil
}

func syncProjectGalleryTx(ctx context.Context, tx pgx.Tx, kind string, parent, revision, actor int64, images []modGalleryImagePayload) error {
	if images == nil {
		images = []modGalleryImagePayload{}
	}
	// Public IDs remain stable for retained files. An omitted ID is allocated only for a new binding.
	sql := strings.ReplaceAll(`with desired as materialized (
 select file.id file_id,nullif(value->>'publicId','') public_id,ord-1 pos from jsonb_array_elements($2::jsonb) with ordinality a(value,ord)
 join oss_files file on file.public_id=value->>'fileId' and `+trustedRasterFileSQL+`
 ), removed as (
 delete from @kind_gallery_images g where g.@kind_id=$1 and not exists(select from desired d where d.file_id=g.oss_file_id)
 ), changed as (
 merge into @kind_gallery_images g using desired d on g.@kind_id=$1 and g.oss_file_id=d.file_id
 when matched and g.display_order<>d.pos then update set display_order=d.pos,published_revision_id=$3
 when not matched by target and d.public_id is not null then insert(public_id,@kind_id,oss_file_id,display_order,created_by,published_revision_id)
 values(d.public_id,$1,d.file_id,d.pos,$4,$3)
 when not matched by target then insert(@kind_id,oss_file_id,display_order,created_by,published_revision_id)
 values($1,d.file_id,d.pos,$4,$3)
 returning g.id
 ) select count(*) from desired`, "@kind", kind)
	var count int
	if err := tx.QueryRow(ctx, sql, parent, images, revision, nullableActorID(actor)).Scan(&count); err != nil {
		return err
	}
	if count != len(images) {
		return errProjectBindingChanged
	}
	return nil
}
