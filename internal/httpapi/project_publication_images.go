package httpapi

import (
	"context"
	"errors"
	"fmt"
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
	if err := validateProjectGalleryTx(ctx, tx, kind, parent, owner, images); err != nil {
		if errors.Is(err, errProjectBindingChanged) {
			writeProjectBindingConflict(w, err)
		} else {
			reviewReadError(w, err, "gallery")
		}
		return false
	}
	return true
}

func galleryTable(kind string) (string, string) {
	switch kind {
	case "mod":
		return "mod_gallery_images", "mod_id"
	case "modpack":
		return "modpack_gallery_images", "modpack_id"
	case "simple":
		return "simple_project_gallery_images", "project_id"
	}
	return "", ""
}

func validateProjectGalleryTx(ctx context.Context, tx pgx.Tx, kind string, parent, actor int64, images []modGalleryImagePayload) error {
	if len(images) == 0 {
		return nil
	}
	table, _ := galleryTable(kind)
	if table == "" || len(images) > 32 {
		return errProjectBindingChanged
	}
	ids, refs := make([]string, len(images)), make([]string, len(images))
	seen := map[string]bool{}
	for i := range images {
		img := &images[i]
		img.FileID = strings.ToLower(strings.TrimSpace(img.FileID))
		img.PublicID = strings.ToLower(strings.TrimSpace(img.PublicID))
		if !validCatalogPublicID(img.FileID) || seen[img.FileID] || img.PublicID != "" && !validCatalogPublicID(img.PublicID) {
			return fmt.Errorf("gallery image %d: %w", i, errProjectBindingChanged)
		}
		ids[i], refs[i] = img.FileID, img.PublicID
		seen[img.FileID] = true
	}
	// Keep the validation statement after the ordered lock wait so its
	// snapshot includes bindings committed by a competing uploader.
	if _, err := tx.Exec(ctx, `select id from oss_files where public_id=any($1::text[]) order by id for update`, ids); err != nil {
		return err
	}
	var invalid int
	var problem string
	err := tx.QueryRow(ctx, `with checked as (
		select input.ord,case
			when file.id is null then 'project gallery image is unavailable or not owned by the editor'
			when input.image_id<>'' and (input.image_id is distinct from owner.image_public_id
				or owner.gallery_table<>$3 or owner.project_id<>$4) then 'project gallery image reference is invalid'
			when input.image_id='' and (file.uploader_id is distinct from $5 or $5<=0) then 'project gallery image is unavailable or not owned by the editor'
			when owner.file_id is not null and (owner.gallery_table<>$3 or owner.project_id<>$4) then 'project gallery image is already used'
		end as problem
		from unnest($1::text[],$2::text[]) with ordinality input(file_id,image_id,ord)
		left join oss_files file on file.public_id=input.file_id and `+trustedRasterFileSQL+`
		left join project_gallery_owners owner on owner.file_id=file.id
	) select ord,problem from checked where problem is not null order by ord limit 1`, ids, refs, table, parent, actor).Scan(&invalid, &problem)
	if err == nil {
		return fmt.Errorf("%s (index %d): %w", problem, invalid-1, errProjectBindingChanged)
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	return nil
}

func writeGalleryValidationError(w http.ResponseWriter, err error) {
	if errors.Is(err, errProjectBindingChanged) {
		writeError(w, 400, err.Error())
	} else {
		reviewReadError(w, err, "gallery")
	}
}

func syncProjectGalleryTx(ctx context.Context, tx pgx.Tx, kind string, parent, revision, actor int64, images []modGalleryImagePayload) error {
	if images == nil {
		images = []modGalleryImagePayload{}
	}
	// Public IDs remain stable for retained files. An omitted ID is allocated only for a new binding.
	table, column := galleryTable(kind)
	if table == "" {
		return errProjectBindingChanged
	}
	sql := strings.NewReplacer("@kind_gallery_images", table, "@kind_id", column).Replace(`with desired as materialized (
 select file.id file_id,nullif(value->>'publicId','') public_id,ord-1 pos from jsonb_array_elements($2::jsonb) with ordinality a(value,ord)
 join oss_files file on file.public_id=value->>'fileId' and ` + trustedRasterFileSQL + `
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
 ) select count(*) from desired`)
	var count int
	if err := tx.QueryRow(ctx, sql, parent, images, revision, nullableActorID(actor)).Scan(&count); err != nil {
		return err
	}
	if count != len(images) {
		return errProjectBindingChanged
	}
	return nil
}
