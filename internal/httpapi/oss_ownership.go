package httpapi

import (
	"context"
	"github.com/jackc/pgx/v5"
	"strings"
)

func isExpiringUpload(scope, category, source string) bool {
	_, _, project := parseOSSProjectDownloadScope(scope)
	return project || strings.HasPrefix(scope, ossModCatalogScopePrefix) || strings.HasPrefix(scope, ossModExportScopePrefix) ||
		strings.HasPrefix(category, "project/blueprints/") || strings.HasPrefix(category, "project/") && strings.HasPrefix(source, "creator_avatar:")
}

// Call in a fresh statement after FOR UPDATE of the file. Bindings take
// conflicting file locks. A missing owner releases only this file's exact keys.
const ossLiveOwnersSQL = `exists(select from project_gallery_owners where file_id=$1)
 or exists(select from simple_project_gallery_images where oss_file_id=$1)
 or exists(select from mod_gallery_images where oss_file_id=$1)
 or exists(select from modpack_gallery_images where oss_file_id=$1)
 or exists(select from users where avatar_file_id=$1 or profile_background_file_id=$1)
 or exists(select from creators where avatar_file_id=$1)
 or exists(select from catalog_resource_definitions where icon_file_id=$1 or render_file_id=$1)
 or exists(select from catalog_media_holds where file_id=$1)
 or exists(select from catalog_import_media where oss_file_id=$1)
 or exists(select from recipe_layout_templates where background_file_id=$1)
 or exists(select from mod_resource_version_details where $1 in (icon_file_id,icon_small_file_id,render_file_id))
 or exists(select from project_files where oss_file_id=$1 and released_at is null)
 or exists(select from project_editor_application_attachments a join project_editor_applications p on p.id=a.application_id where a.oss_file_id=$1 and p.status='pending')
 or exists(select from creator_claim_attachments a join creator_claims c on c.id=a.claim_id where a.oss_file_id=$1 and c.status='pending')
 or exists(select from minecraft_server_proof_files a join minecraft_servers m on m.id=a.server_id where a.oss_file_id=$1 and m.review_status='pending')
 or exists(select from mirrored_project_files where oss_file_id=$1)
 or exists(select from blueprints where status<>'deleted' and $1 in(original_file_id,normalized_file_id,cover_file_id))
 or exists(select from blueprint_variants v join blueprints b on b.id=v.blueprint_id where v.file_id=$1 and b.status<>'deleted')
 or exists(select from community_posts where cover_file_id=$1)
 or exists(select from comment_attachments where attachment_file_id=$1)
 or exists(select from stickers where image_file_id=$1)
 or exists(select from skin_texture_blobs where oss_file_id=$1)
 or exists(select from site_logo_assets where file_id=$1)
 or exists(select from oss_files f join change_requests c on c.status='pending' join content_revisions r on r.id=c.proposed_revision_id
 where f.id=$1 and (strpos(r.snapshot::text,f.object_key)>0 or strpos(r.snapshot::text,f.public_id)>0))
 or exists(select from oss_files f join oss_literal_refs t on t.uses>0 and t.token in
 (f.public_id,split_part(regexp_replace(f.object_key,'^.*/',''),'.',1),substring(f.object_key from '([a-f0-9]{64})[.][a-z]+$')) where f.id=$1)
 or exists(select from oss_upload_byte_bindings b where b.file_id=$1 and b.repair_until>clock_timestamp())`

func hasOSSOwner(ctx context.Context, tx pgx.Tx, id int64) (bool, error) {
	var used bool
	if err := tx.QueryRow(ctx, "select "+ossLiveOwnersSQL, id).Scan(&used); err != nil || used {
		return used, err
	}
	return catalogImportSourceHasActiveJob(ctx, tx, id)
}

func (s *Server) releaseOSSCandidates(ctx context.Context) error {
	for i := 0; i < 16; i++ {
		found := false
		err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
			var id int64
			err := tx.QueryRow(ctx, `select id from oss_files where status='active' and candidate_after<=now() order by candidate_after,id limit 1 for update skip locked`).Scan(&id)
			if err == pgx.ErrNoRows {
				return nil
			}
			if err != nil {
				return err
			}
			found = true
			used, err := hasOSSOwner(ctx, tx, id)
			if err != nil {
				return err
			}
			if !used {
				return s.tombstoneOSSFileTx(ctx, tx, id, "expired-upload-candidate")
			}
			_, err = tx.Exec(ctx, `update oss_files set candidate_hold='live_reference',candidate_after=now()+interval '1 day' where id=$1`, id)
			return err
		})
		if err != nil || !found {
			return err
		}
	}
	return nil
}
