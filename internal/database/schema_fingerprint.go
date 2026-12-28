package database

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"

	"github.com/jackc/pgx/v5"
)

type schemaQueryer interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

func definitionFingerprint(statements []string) string {
	hash := sha256.New()
	for _, statement := range statements {
		_, _ = hash.Write([]byte(statement))
		_, _ = hash.Write([]byte{0})
	}
	_, _ = hash.Write([]byte(schemaMetadataDDL))
	return hex.EncodeToString(hash.Sum(nil))
}

// The fingerprint follows schema definitions, never operator data, OIDs,
// sequence values or planner statistics. Catalog definitions are resolved
// with the same search path at install and subsequent startup.
func catalogFingerprint(ctx context.Context, tx pgx.Tx, schema string) (string, error) {
	// pg_dump omits dropped columns. Bind the order of all live columns,
	// independent of the physical gaps left behind by ALTER TABLE.
	return fingerprintColumns(ctx, tx, schema, true, false, true)
}

func catalogFingerprintVersion(ctx context.Context, tx pgx.Tx, schema string, sequences bool) (string, error) {
	return fingerprintCatalog(ctx, tx, schema, sequences, false)
}

func fingerprintCatalog(ctx context.Context, tx pgx.Tx, schema string, sequences, staging bool) (string, error) {
	// Released upgrade sources and staged backfills use physical attnum.
	return fingerprintColumns(ctx, tx, schema, sequences, staging, false)
}

// PostgreSQL expands the row IS DISTINCT FROM in storage182.sql into a
// left-nested OR. Re-parsing pg_dump's CREATE TRIGGER flattens that OR.
// Map only the exact restored definition back to the original spelling so
// existing fingerprints (including backups) stay valid. Removing parentheses
// from arbitrary predicates could hide a change in boolean precedence.
const (
	skinTriggerStart     = "CREATE TRIGGER enqueue_skin_invalidation AFTER UPDATE OF status, model, visibility, review_status ON public.skin_assets FOR EACH ROW WHEN ("
	skinTriggerEnd       = ") EXECUTE FUNCTION enqueue_skin_invalidation()"
	skinStatus           = "(old.status IS DISTINCT FROM new.status)"
	skinModel            = "(old.model IS DISTINCT FROM new.model)"
	skinVisibility       = "(old.visibility IS DISTINCT FROM new.visibility)"
	skinReview           = "(old.review_status IS DISTINCT FROM new.review_status)"
	installedSkinTrigger = skinTriggerStart + "(((" + skinStatus + " OR " + skinModel + ") OR " + skinVisibility + ") OR " + skinReview + ")" + skinTriggerEnd
	restoredSkinTrigger  = skinTriggerStart + "(" + skinStatus + " OR " + skinModel + " OR " + skinVisibility + " OR " + skinReview + ")" + skinTriggerEnd
)

func fingerprintColumns(ctx context.Context, tx pgx.Tx, schema string, sequences, staging, logicalOrder bool, ignoredIndexes ...string) (string, error) {
	var fingerprint string
	err := tx.QueryRow(ctx, `with relations as (
		select oid, relname, relkind, relrowsecurity, relforcerowsecurity
		from pg_class where relnamespace=to_regnamespace($1) and not ($3 and relkind='i' and relname='pending_operation_identity')
 and not (relkind='i' and relname::text=any(coalesce($5::text[],'{}')))
	), definitions as (
		select jsonb_build_array('relation',relname,relkind,relrowsecurity,relforcerowsecurity) as definition from relations
		union all select jsonb_build_array('sequence',r.relname,format_type(s.seqtypid,null),
            s.seqstart,s.seqmin,s.seqmax,s.seqincrement,s.seqcycle,s.seqcache,
            d.deptype,n.nspname,t.relname,a.attname)
            from relations r join pg_sequence s on s.seqrelid=r.oid
            left join pg_depend d on d.classid='pg_class'::regclass and d.objid=r.oid
              and d.refclassid='pg_class'::regclass and d.deptype in ('a','i')
            left join pg_class t on t.oid=d.refobjid left join pg_namespace n on n.oid=t.relnamespace
            left join pg_attribute a on a.attrelid=t.oid and a.attnum=d.refobjsubid
            where $2
        union all select jsonb_build_array('column',r.relname,a.attname,
            case when $4 then row_number() over (partition by r.oid order by a.attnum) else a.attnum end,format_type(a.atttypid,a.atttypmod),
			a.attnotnull,a.attidentity,a.attgenerated,pg_get_expr(d.adbin,d.adrelid))
			from relations r join pg_attribute a on a.attrelid=r.oid
			left join pg_attrdef d on d.adrelid=a.attrelid and d.adnum=a.attnum
			where r.relkind in ('r','p','v','m','f','c') and a.attnum>0 and not a.attisdropped
		union all select jsonb_build_array('constraint',r.relname,c.conname,c.convalidated,pg_get_constraintdef(c.oid))
			from relations r join pg_constraint c on c.conrelid=r.oid
		union all select jsonb_build_array('index',r.relname,i.indisvalid,i.indisready,pg_get_indexdef(i.indexrelid))
			from relations r join pg_index i on i.indexrelid=r.oid
		union all select jsonb_build_array('trigger',r.relname,t.tgname,t.tgenabled,
			case when t.tgname='enqueue_skin_invalidation' and pg_get_triggerdef(t.oid) collate "C"=$6
				then $7::text else pg_get_triggerdef(t.oid) end)
			from relations r join pg_trigger t on t.tgrelid=r.oid where not t.tgisinternal
		union all select jsonb_build_array('view',relname,pg_get_viewdef(oid)) from relations where relkind in ('v','m')
		union all select jsonb_build_array('routine',pg_get_functiondef(oid))
			from pg_proc where pronamespace=to_regnamespace($1) and prokind<>'a'
		union all select jsonb_build_array('extension',extname,extversion) from pg_extension where extnamespace=to_regnamespace($1)
	)
	select encode(sha256(convert_to(coalesce(string_agg(definition::text,E'\n' order by definition::text collate "C"),''),'UTF8')),'hex')
	from definitions`, schema, sequences, staging, logicalOrder, ignoredIndexes, restoredSkinTrigger, installedSkinTrigger).Scan(&fingerprint)
	if err != nil {
		return "", fmt.Errorf("read database catalog fingerprint: %w", err)
	}
	return fingerprint, nil
}
