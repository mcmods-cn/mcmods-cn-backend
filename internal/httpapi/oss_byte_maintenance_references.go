package httpapi

import (
	"context"
	"net/url"
	"path/filepath"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"
)

type ossMaintenanceReferences struct {
	Rows     int64
	Complete bool
}

// These are control/history records, not live asset bindings. Their current
// lease/session state is checked separately before apply. All other public
// text/JSON/array columns are conservatively inspected; a budget overflow is
// unknown and blocks changes rather than silently declaring no references.
var ossMaintenanceNonBindingTables = map[string]bool{
	"oss_inventory_scan": true, "oss_object_inventory": true, "oss_literal_refs": true, "oss_storage_totals": true, "oss_storage_capacity": true,
	"oss_upload_maintenance_actions": true, "oss_upload_byte_bindings": true,
	"oss_upload_logs": true, "oss_scan_logs": true, "oss_download_stats": true,
	"oss_multipart_sessions": true, "oss_user_upload_quota_reservations": true,
}

func inspectOSSByteMaintenanceReferences(ctx context.Context, tx pgx.Tx, fileID int64, key string, plan OSSByteMaintenancePlan, includeFileFKs bool) (ossMaintenanceReferences, error) {
	results, err := inspectOSSReferenceBatch(ctx, tx, []int64{fileID}, []string{key}, plan, includeFileFKs)
	return results[0], err
}

// Use the same FK inventory for byte maintenance and generated-media retirement.
// Only server-owned catalog identifiers are used by the callers.
const ossFileReferenceColumnsSQL = `select distinct child.relname,a.attname from pg_constraint c join pg_class child on child.oid=c.conrelid join pg_namespace n on n.oid=child.relnamespace join pg_attribute parent on parent.attrelid=c.confrelid and parent.attname='id' join pg_attribute a on a.attrelid=child.oid and a.attnum=c.conkey[array_position(c.confkey,parent.attnum)] where c.contype='f' and c.confrelid='public.oss_files'::regclass and n.nspname='public' and not child.relispartition`

// One bounded pass per relation for the entire batch. Unknown catalog shape,
// oversized values and row budget exhaustion stop the whole batch.
func inspectOSSReferenceBatch(ctx context.Context, tx pgx.Tx, ids []int64, keys []string, plan OSSByteMaintenancePlan, includeFKs bool) ([]ossMaintenanceReferences, error) {
	results := make([]ossMaintenanceReferences, len(keys))
	if len(ids) != len(keys) || len(keys) == 0 || len(keys) > 100 {
		return results, nil
	}
	if _, err := tx.Exec(ctx, `set local statement_timeout='2s'`); err != nil {
		return results, err
	}
	columns, err := ossMaintenanceReferenceColumns(ctx, tx)
	if err != nil || len(columns) > plan.MaxReferenceCols {
		return results, err
	}
	values, fks := map[string][]string{}, map[string][]string{}
	for _, col := range columns {
		values[col[0]] = append(values[col[0]], pgx.Identifier{col[1]}.Sanitize()+"::text")
	}
	if includeFKs {
		rows, err := tx.Query(ctx, ossFileReferenceColumnsSQL)
		if err != nil {
			return results, err
		}
		for rows.Next() {
			var table, col string
			if err = rows.Scan(&table, &col); err != nil {
				rows.Close()
				return results, err
			}
			if !ossMaintenanceNonBindingTables[table] {
				fks[table] = append(fks[table], pgx.Identifier{col}.Sanitize()+"::bigint")
				if values[table] == nil {
					values[table] = []string{}
				}
			}
		}
		if err = rows.Err(); err != nil {
			return results, err
		}
	}
	escaped, paths := make([]string, len(keys)), make([]string, len(keys))
	for i, key := range keys {
		escaped[i] = url.PathEscape(key)
		paths[i] = (&url.URL{Path: key}).EscapedPath()
	}
	tables := make([]string, 0, len(values))
	for table := range values {
		tables = append(tables, table)
	}
	sort.Strings(tables)
	for _, table := range tables {
		own := "0::bigint"
		if table == "oss_files" {
			own = "id"
		}
		sql := `with bounded as materialized(select ` + own + ` own_id,array[` + strings.Join(values[table], ",") + `]::text[] vals,array[` + strings.Join(fks[table], ",") + `]::bigint[] refs from ` + pgx.Identifier{"public", table}.Sanitize() + ` limit $1)
        select w.ord,count(*),bool_or(exists(select from unnest(b.vals) v where octet_length(v)>$2)),
        count(*) filter(where w.id=any(b.refs) or exists(select from unnest(b.vals) v where case when octet_length(v)<=$2 then strpos(v,w.key)>0 or strpos(v,w.escaped)>0 or strpos(v,w.path)>0 else false end))
        from bounded b cross join unnest($3::bigint[],$4::text[],$5::text[],$6::text[]) with ordinality w(id,key,escaped,path,ord)
        where b.own_id<>w.id group by w.ord`
		rows, err := tx.Query(ctx, sql, plan.MaxReferenceRows+2, plan.MaxReferenceBytes, ids, keys, escaped, paths)
		if err != nil {
			return results, err
		}
		for rows.Next() {
			var ord, n int
			var large bool
			var matches int64
			if err = rows.Scan(&ord, &n, &large, &matches); err != nil {
				rows.Close()
				return results, err
			}
			if large || n > plan.MaxReferenceRows {
				rows.Close()
				return results, nil
			}
			results[ord-1].Rows += matches
		}
		if err = rows.Err(); err != nil {
			return results, err
		}
	}
	for i := range results {
		results[i].Complete = true
	}
	return results, nil
}

func ossMaintenanceReferencesStatus(refs ossMaintenanceReferences, err error) string {
	if err != nil {
		return "REFERENCE_QUERY_ERROR"
	}
	if !refs.Complete {
		return "REFERENCE_BUDGET_EXCEEDED"
	}
	if refs.Rows > 0 {
		return "NEEDS_SCOPED_REFERENCE_PLAN"
	}
	return ""
}

func knownOSSLegacySourceKey(file ossMaintenanceFile, explicit string) (string, bool) {
	sourceExt := strings.ToLower(filepath.Ext(file.SourceOriginalName))
	storedExt := strings.ToLower(filepath.Ext(file.OriginalName))
	converted := file.SourceSize != file.Size || (sourceExt != "" && sourceExt != storedExt) || strings.HasSuffix(file.Key, ".render-1024.png")
	explicit = strings.TrimSpace(explicit)
	if explicit == "" {
		if !converted {
			return file.Key, true
		}
		return "", false
	}
	if explicit == file.Key {
		return explicit, !converted
	}
	// A converted output cannot supply a missing original, even if a legacy
	// length field happens to equal the output length. Require the known input
	// format and exact recognized path relationship, never an arbitrary sibling.
	inputExt := strings.ToLower(filepath.Ext(explicit))
	if sourceExt == "" || sourceExt != inputExt {
		return "", false
	}
	rasterInput := inputExt == ".png" || inputExt == ".jpg" || inputExt == ".jpeg"
	webp := storedExt == ".webp" && rasterInput && persistedWebPObjectKey(explicit) == file.Key
	render := (rasterInput || inputExt == ".webp") && strings.HasSuffix(file.Key, ".render-1024.png") && persistedModResourceRenderObjectKey(explicit) == file.Key
	return explicit, webp || render
}

type ossReferenceTarget struct {
	fileID      int64
	key         string
	checkFileID bool
}

// Resolve a maintenance batch against one read-only snapshot. Promotions
// check file foreign keys too, while raw aliases only check literal references.
// Never reuse this snapshot for the final, write-fenced adoption or retirement.
func (run *ossMaintenanceRun) loadReferenceBatch(ctx context.Context) error {
	tx, err := run.s.db.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly, IsoLevel: pgx.RepeatableRead})
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var files, uploads, originals []string
	for _, e := range run.plan.Entries {
		switch {
		case e.Operation == "promote":
			files = append(files, e.FilePublicID)
		case e.RawSourceKind == "legacy_original":
			originals = append(originals, strings.ToLower(e.BindingID))
		default:
			uploads = append(uploads, strings.ToLower(e.BindingID))
		}
	}
	targets := make(map[ossReferenceTarget]ossMaintenanceReferences)
	for _, checkFileID := range []bool{true, false} {
		sql := `select id,object_key from public.oss_files where public_id=any($1::text[])`
		args := []any{files}
		if !checkFileID {
			sql = `select file_id,upload_object_key from public.oss_upload_byte_bindings where id=any($1::uuid[]) and status='committed'`
			args = []any{uploads}
			if run.hasJournal && len(originals) > 0 {
				sql += ` union select file_id,source_key from public.oss_upload_maintenance_actions
       where operation='promote' and state='promoted' and source_key<>target_key and binding_id=any($2::uuid[])`
				args = append(args, originals)
			}
		}
		rows, err := tx.Query(ctx, sql, args...)
		if err != nil {
			return err
		}
		var ids []int64
		var keys []string
		for rows.Next() {
			var id int64
			var key string
			if err := rows.Scan(&id, &key); err != nil {
				rows.Close()
				return err
			}
			ids = append(ids, id)
			keys = append(keys, key)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if len(keys) == 0 {
			continue
		}
		refs, err := inspectOSSReferenceBatch(ctx, tx, ids, keys, run.plan, checkFileID)
		if err != nil {
			return err
		}
		for i, key := range keys {
			targets[ossReferenceTarget{ids[i], key, checkFileID}] = refs[i]
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	run.preflight = targets
	return nil
}
