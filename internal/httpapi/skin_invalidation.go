package httpapi

import (
	"context"
	"github.com/jackc/pgx/v5"
)

// Reads enforce the live visibility and model immediately. Small ordered
// batches converge the stored wardrobe and equipment after each generation.
func (s *Server) drainSkinInvalidations(ctx context.Context) error {
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		var id, generation, owner int64
		var model string
		var deleted, private bool
		err := tx.QueryRow(ctx, `select a.id,q.generation,a.owner_id,a.model,a.status<>'active' or a.review_status<>'approved',a.visibility='private'
 from skin_invalidation q join skin_assets a on a.id=q.asset_id order by q.queued_at,q.asset_id limit 1 for update of a,q skip locked`).Scan(&id, &generation, &owner, &model, &deleted, &private)
		if err == pgx.ErrNoRows {
			return nil
		}
		if err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `with batch as materialized (
 select p.id,($2 or ($3 and p.user_id<>$4)) as detach from player_profiles p join player_profile_textures t on t.profile_id=p.id
 where t.asset_id=$1 and ($2 or ($3 and p.user_id<>$4) or t.model<>$5) order by p.id limit 100 for update of p),
 removed as(delete from player_profile_textures t using batch b where b.detach and t.profile_id=b.id and t.asset_id=$1),
 changed as(update player_profile_textures t set model=$5 from batch b where not b.detach and t.profile_id=b.id and t.asset_id=$1)
 update player_profiles set updated_at=now() where id in(select id from batch)`, id, deleted, private, owner, model)
		if err != nil {
			return err
		}
		wardrobe, err := tx.Exec(ctx, `delete from skin_wardrobe where asset_id=$1 and user_id in(select user_id from skin_wardrobe where asset_id=$1 and ($2 or ($3 and user_id<>$4)) order by user_id limit 100)`, id, deleted, private, owner)
		if err != nil {
			return err
		}
		if tag.RowsAffected() < 100 && wardrobe.RowsAffected() < 100 {
			_, err = tx.Exec(ctx, `delete from skin_invalidation where asset_id=$1 and generation=$2`, id, generation)
		} else {
			_, err = tx.Exec(ctx, `update skin_invalidation set queued_at=now() where asset_id=$1 and generation=$2`, id, generation)
		}
		return err
	})
}
