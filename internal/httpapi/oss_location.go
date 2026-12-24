package httpapi

import (
	"context"
	"errors"
	"github.com/jackc/pgx/v5"
	"strings"
)

func storageLocation(bucket, endpoint string) string {
	return sha256Hex([]byte(strings.ToLower(strings.TrimSpace(bucket)) + "\x00" + strings.TrimRight(strings.ToLower(normalizeOSSEndpoint(endpoint)), "/")))
}

// Object keys are global capabilities in the upload and quota ledgers. Under
// the settings writer lock, permanently bind each root to one provider location.
// Store the effective root in the setting, so signing, uploads, rehome and
// deletion all use exactly the same path even after an operator switches back.
func reserveLocationPrefix(ctx context.Context, tx pgx.Tx, old ossConfigPayload, next *ossConfigPayload) error {
	if old.Bucket != "" && old.Endpoint != "" {
		if _, err := tx.Exec(ctx, `insert into oss_prefix_owners(prefix,location_id)values($1,$2) on conflict do nothing`, ossRoot(old.Prefix), storageLocation(old.Bucket, old.Endpoint)); err != nil {
			return err
		}
	}
	loc := storageLocation(next.Bucket, next.Endpoint)
	for _, prefix := range []string{ossRoot(next.Prefix), "mcmods-" + loc} {
		var conflict bool
		if err := tx.QueryRow(ctx, `select exists(select from oss_prefix_owners where location_id<>$2 and
 (starts_with(prefix||'/',$1||'/') or starts_with($1||'/',prefix||'/')))
 or exists(select from oss_files where starts_with(object_key,$1||'/') and
 (lower(bucket),rtrim(lower(coalesce(nullif(api_endpoint,''),endpoint)),'/'))<>(lower($3::text),rtrim(lower($4::text),'/')))`, prefix, loc, next.Bucket, next.Endpoint).Scan(&conflict); err != nil {
			return err
		}
		if conflict {
			continue
		}
		tag, err := tx.Exec(ctx, `insert into oss_prefix_owners(prefix,location_id)values($1,$2)
 on conflict(prefix) do update set location_id=excluded.location_id where oss_prefix_owners.location_id=excluded.location_id`, prefix, loc)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 1 {
			next.Prefix = prefix
			return nil
		}
	}
	return errors.New("storage prefix belongs to a different location")
}
