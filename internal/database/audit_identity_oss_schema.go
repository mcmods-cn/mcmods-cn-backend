package database

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type AuditIdentityOSSState struct {
	Database              string          `json:"database"`
	Generation            int             `json:"generation"`
	Columns               map[string]bool `json:"columns"`
	UnverifiedActiveFiles int64           `json:"unverified_active_files"`
}

func inspectAuditIdentityOSS(ctx context.Context, q schemaQueryer) (AuditIdentityOSSState, error) {
	state := AuditIdentityOSSState{Columns: map[string]bool{}}
	if err := q.QueryRow(ctx, `select current_database(),generation from public.schema_metadata where singleton`).Scan(&state.Database, &state.Generation); err != nil {
		return state, err
	}
	if state.Generation != schemaGeneration {
		return state, fmt.Errorf("identity and OSS audit requires schema generation %d", schemaGeneration)
	}
	var raw []byte
	if err := q.QueryRow(ctx, `with expected(tbl,col) as (values
 ('oss_files','source_hash_verified'),('oss_files','stored_sha256'),('oss_object_deletion_outbox','public_id'),
 ('oss_rehome_jobs','public_id'),('oss_multipart_sessions','public_id'))
 select jsonb_object_agg(tbl||'.'||col,jsonb_build_array(a.attnum is not null,coalesce(a.attnotnull and case col
 when 'source_hash_verified' then a.atttypid='bool'::regtype and pg_get_expr(d.adbin,d.adrelid)='false'
 when 'stored_sha256' then a.atttypid='text'::regtype and pg_get_expr(d.adbin,d.adrelid)=$1
 else a.atttypid='text'::regtype and pg_get_expr(d.adbin,d.adrelid) like '%new_public_id()%' end,false),
 col<>'public_id' or exists(select from pg_index i where i.indrelid=a.attrelid and i.indisunique and i.indisvalid and i.indisready
 and i.indpred is null and i.indnkeyatts=1 and i.indkey[0]=a.attnum)))
 from expected left join pg_attribute a on a.attrelid=to_regclass('public.'||tbl) and a.attname=col and not a.attisdropped
 left join pg_attrdef d on d.adrelid=a.attrelid and d.adnum=a.attnum`, "''::text").Scan(&raw); err != nil {
		return state, err
	}
	var checks map[string][3]bool
	if err := json.Unmarshal(raw, &checks); err != nil {
		return state, err
	}
	var failures []error
	for key, ok := range checks {
		state.Columns[key] = ok[0]
		if !ok[0] {
			continue
		}
		if !ok[1] {
			failures = append(failures, fmt.Errorf("incompatible identity/OSS column definition: %s", key))
		}
		if !ok[2] {
			failures = append(failures, fmt.Errorf("public OSS queue identity is missing its unique constraint: %s", key))
		}
	}
	if len(failures) > 0 {
		return state, errors.Join(failures...)
	}
	if state.Columns["oss_files.source_hash_verified"] {
		if err := q.QueryRow(ctx, `select count(*) from public.oss_files where status='active' and not source_hash_verified`).Scan(&state.UnverifiedActiveFiles); err != nil {
			return state, err
		}
	} else if err := q.QueryRow(ctx, `select count(*) from public.oss_files where status='active'`).Scan(&state.UnverifiedActiveFiles); err != nil {
		return state, err
	}
	return state, nil
}

func InspectAuditIdentityOSS(ctx context.Context, pool *pgxpool.Pool) (AuditIdentityOSSState, error) {
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return AuditIdentityOSSState{}, err
	}
	defer tx.Rollback(ctx)
	if _, err = tx.Exec(ctx, `select set_config('search_path',$1,true)`, applicationSearchPath); err != nil {
		return AuditIdentityOSSState{}, err
	}
	state, err := inspectAuditIdentityOSS(ctx, tx)
	if err != nil {
		return state, err
	}
	return state, tx.Commit(ctx)
}
