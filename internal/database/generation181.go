package database

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"fmt"
	"log/slog"
	"strings"

	"github.com/jackc/pgx/v5"
	"mcmods-cn-backend/internal/publication"
	"mcmods-cn-backend/internal/serverprobe"
)

const generation180Definition = "008c92cd61f9a85fc332a2c41a74410dbec754b09d09b08113514b9e3cd7a087"

// Legacy evidence has no cascading FK. A failed conversion must never destroy
// the only remaining copy. Operators can reconcile by kind and source key.
const legacyEvidenceDDL = `create table migration_evidence (
 kind text not null, source_key text not null, original jsonb not null,
 reason text not null, captured_at timestamptz not null default now(),
 primary key(kind,source_key));
 create table legacy_capability_sets (
 revision_id text primary key references catalog_import_revisions(id) on delete cascade,
 capabilities jsonb not null check(jsonb_typeof(capabilities)='array'))`

// PG18 can compute these bounded, unindexed fields on read. Older
// installations have the same expressions as the last stored columns.
// Do not rewrite the source heaps just to add derived excerpts.
func virtualExcerpts181(q string) string {
	for _, col := range []string{"search_excerpt", "project_search_excerpt", "mod_icon"} {
		if strings.Contains(q, "add column "+col+" text generated always as") {
			return strings.Replace(q, ") stored", ") virtual", 1)
		}
	}
	return q
}

func replaceStoredExcerpts181() []string {
	var result []string
	for _, q := range projectEditingStatements() {
		if v := virtualExcerpts181(q); v != q {
			f := strings.Fields(q)
			result = append(result, "alter table "+f[2]+" drop column "+f[5], v)
		}
	}
	return append(result, `alter table ai_tasks drop column search_excerpt,
 add column search_excerpt text generated always as (left(payload->'items'->0->>'text',512)) virtual`)
}

const grams181 = `create or replace function catalog_search_grams(value text) returns text[] language sql immutable strict parallel safe as $$
 select array(select distinct gram from (
 select ch,lag(ch) over(order by pos)||ch pair from unnest(string_to_array(lower(value),null)) with ordinality letters(ch,pos)
 ) chars cross join lateral (values(ch),(pair)) grams(gram) where gram is not null)
$$`

func generation181DDL() []string {
	ddl := []string{legacyEvidenceDDL, integrity181, projections181, retention181, parentFacets181}
	// go:embed preserves the checkout's line endings, including on Windows.
	for i := range ddl {
		ddl[i] = strings.ReplaceAll(ddl[i], "\r\n", "\n")
	}
	return append(ddl, triggerStatements181()...)
}

//go:embed integrity181.sql
var integrity181 string

//go:embed projections181.sql
var projections181 string

//go:embed retention181.sql
var retention181 string

//go:embed parent_facets181.sql
var parentFacets181 string

//go:embed reconcile181.sql
var reconcile181 string

// Check all four enforcement triggers without depending on generated OIDs
// or names, which change across a logical restore.
func verifyFKTriggers(ctx context.Context, tx pgx.Tx) error {
	var broken bool
	if err := tx.QueryRow(ctx, `select exists(
 select c.oid from pg_constraint c
 left join pg_trigger t on t.tgconstraint=c.oid and t.tgisinternal
 left join pg_proc p on p.oid=t.tgfoid and p.pronamespace='pg_catalog'::regnamespace
 where c.contype='f' and c.connamespace='public'::regnamespace group by c.oid
 having count(*) filter(where t.tgenabled='O' and p.proname like 'RI_FKey_%' and
 ((t.tgrelid=c.conrelid and p.proname in ('RI_FKey_check_ins','RI_FKey_check_upd')) or
 (t.tgrelid=c.confrelid and p.proname not in ('RI_FKey_check_ins','RI_FKey_check_upd'))))<>4)`).Scan(&broken); err != nil {
		return err
	}
	if broken {
		return fmt.Errorf("database catalog differs from its installed baseline: missing or disabled foreign key triggers")
	}
	return nil
}

// These checks also run before the restartable operation-ID preparation.
// Repeat with table locks held for the final cutover.
func preflight181(ctx context.Context, tx pgx.Tx, gen int) error {
	if gen < 179 {
		if _, err := tx.Exec(ctx, `lock table mod_gallery_images,modpack_gallery_images,simple_project_gallery_images in share row exclusive mode;
 do $$ declare n bigint; begin
 select count(*) into n from (select oss_file_id from (
 select oss_file_id from mod_gallery_images union all select oss_file_id from modpack_gallery_images union all
 select oss_file_id from simple_project_gallery_images) g group by 1 having count(*)>1) d;
 if n>0 then raise exception '% shared gallery files require owner-approved copies before upgrade',n; end if;
 end $$`); err != nil {
			return err
		}
	}
	if gen < 177 {
		if _, err := tx.Exec(ctx, `lock table realtime_connection_leases in access exclusive mode;
 do $$ declare n bigint; begin
 select count(*) into n from realtime_connection_leases where expires_at>clock_timestamp();
 if n>0 then raise exception 'drain % live realtime leases before upgrading (capacity 2048)',n;end if;
 end $$`); err != nil {
			return err
		}
	}
	return nil
}

// Stale queue duplicates are terminalized with their history intact. A second
// running attempt cannot be safely fenced without the worker's ownership.
const drainMetadata181 = `lock table mod_metadata_import_jobs in share row exclusive mode;
 do $$ begin
 if exists(select from mod_metadata_import_jobs where status in ('queued','running')
 group by user_id,project_type,provider,md5(source_url)
 having count(*) filter(where status='running')>1 or count(distinct source_url)>1) then
 raise exception 'drain overlapping metadata owners or resolve URL collision before upgrade';end if;end $$;
 with ranked as (select id,row_number() over(partition by user_id,project_type,provider,md5(source_url)
 order by (status='running') desc,created_at,id) n from mod_metadata_import_jobs where status in ('queued','running'))
 update mod_metadata_import_jobs j set status='failed',error='duplicate submission retired at upgrade',
 finished_at=now(),updated_at=now(),run_token=run_token+1 from ranked r where r.id=j.id and r.n>1`

const prepareCore181 = `delete from realtime_connection_leases where expires_at<=clock_timestamp();
 lock table modpacks,ai_tasks,ai_task_logs,notifications,notification_actors,broadcast_email_fanouts,nats_outbox in share row exclusive mode;
 do $$ declare m record; candidate text; suffix integer;
 begin
 for m in select id,public_id,slug from modpacks where btrim(slug)='' order by id loop
 candidate:=m.public_id; suffix:=0;
 while exists(select from modpacks where lower(slug)=candidate) loop
 suffix:=suffix+1;candidate:=m.public_id||'-'||suffix;end loop;
 insert into migration_evidence values('modpack_slug',m.id,to_jsonb(m.slug),'replaced by '||candidate);
 update modpacks set slug=candidate where id=m.id;
 end loop; end $$;
 with invalid as (
 insert into migration_evidence(kind,source_key,original,reason)
 select 'ai_task_id',id,payload,'unusable provider task ID' from ai_task_logs where event='provider_request_usage'
 and payload->>'taskId' is not null and not pg_input_is_valid(payload->>'taskId','bigint')
 returning source_key)
 update ai_task_logs set payload=payload-'taskId' from invalid where id=invalid.source_key::bigint`

// Retain complete per-revision overrides, including empty observations, for
// divergent packages. Only identical nonempty sets may become package facts.
const preserveCapabilities181 = `with sets as materialized (
 select r.package_id,r.id,coalesce(jsonb_agg(to_jsonb(c)-'revision_id' order by c.capability_id)
 filter(where c.revision_id is not null),'[]') caps
 from catalog_import_revisions r left join catalog_import_capabilities c on c.revision_id=r.id group by r.id),
 divergent as (select package_id from sets group by 1 having count(distinct caps)>1)
 insert into legacy_capability_sets select id,caps from sets join divergent using(package_id);
 insert into catalog_package_capabilities select distinct r.package_id,c.capability_id,c.status,c.source,c.data
 from catalog_import_capabilities c join catalog_import_revisions r on r.id=c.revision_id
 where not exists(select from legacy_capability_sets l where l.revision_id=r.id)`

const prepareCatalog181 = `lock table minecraft_servers,resource_import_snapshots in share row exclusive mode;
 insert into migration_evidence(kind,source_key,original,reason)
 select 'server_icon',id,to_jsonb(icon_data_uri),'pending' from minecraft_servers where icon_data_uri<>'';
 with bad as (insert into migration_evidence(kind,source_key,original,reason)
 select 'import_names',id,names,'expected JSON object' from resource_import_snapshots where jsonb_typeof(names)<>'object' returning source_key)
 update resource_import_snapshots set names='{}' from bad where id=bad.source_key`

func finish181(ctx context.Context, tx pgx.Tx, generation int) error {
	if generation < 180 {
		if err := transferLegacyIcons(ctx, tx); err != nil {
			return err
		}
	}
	if err := explainTeamAccess(ctx, tx); err != nil {
		return err
	}
	if err := restoreChangelog(ctx, tx); err != nil {
		return err
	}
	for i, q := range append([]string{reconcile181}, generation181DDL()[1:]...) {
		if _, err := tx.Exec(ctx, q); err != nil {
			return fmt.Errorf("generation 181 step %d (%.60s): %w", i, q, err)
		}
	}
	// Parent depths have been validated, which bounds the recursive walk
	// and excludes cycles. Repair only missing or stale closure rows.
	if _, err := tx.Exec(ctx, repairCommentPaths181); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, visibleCommentCountsBackfill); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, currentForeignKeyIndexes()); err != nil {
		return err
	}
	return verifyFKTriggers(ctx, tx)
}

func transferLegacyIcons(ctx context.Context, tx pgx.Tx) error {
	var cursor string
	var linked, quarantined int
	for {
		rows, err := tx.Query(ctx, `select source_key,case when octet_length(original#>>'{}')<=65536 then original#>>'{}' else '' end from migration_evidence
 where kind='server_icon' and source_key>$1 order by source_key limit 32`, cursor)
		if err != nil {
			return err
		}
		type record struct{ ID, URI string }
		page, err := pgx.CollectRows(rows, pgx.RowToStructByPos[record])
		if err != nil {
			return err
		}
		if len(page) == 0 {
			break
		}
		for _, entry := range page {
			cursor = entry.ID
			reason := "invalid or oversized PNG"
			const prefix = "data:image/png;base64,"
			original, decodeErr := base64.StdEncoding.DecodeString(strings.TrimPrefix(entry.URI, prefix))
			if decodeErr == nil && len(original) <= 32768 {
				if cleaned := serverprobe.SanitizeFavicon(entry.URI); cleaned != "" {
					data, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(cleaned, prefix))
					if err != nil {
						return err
					}
					digest := fmt.Sprintf("%x", sha256.Sum256(data))
					if _, err = tx.Exec(ctx, `insert into minecraft_server_icons values($1,$2) on conflict do nothing`, digest, data); err != nil {
						return err
					}
					tag, err := tx.Exec(ctx, `update minecraft_servers set icon_digest=$1 where id=$2::text::bigint
 and exists(select from minecraft_server_icons where digest=$1 and png=$3)`, digest, cursor, data)
					if err != nil {
						return err
					}
					if tag.RowsAffected() != 1 {
						return fmt.Errorf("legacy icon failed reconciliation")
					}
					reason = "linked:" + digest
					linked++
				}
			}
			if !strings.HasPrefix(reason, "linked:") {
				quarantined++
			}
			if _, err = tx.Exec(ctx, `update migration_evidence set reason=$1 where kind='server_icon' and source_key=$2`, reason, cursor); err != nil {
				return err
			}
		}
	}
	slog.Info("legacy server icon reconciliation", "linked", linked, "quarantined", quarantined)
	return nil
}

func restoreChangelog(ctx context.Context, tx pgx.Tx) error {
	for {
		rows, err := tx.Query(ctx, `select changelog_id,locale,body_markdown from site_changelog_translations
 where status='published' and published_revision=0 order by 1,2 limit 64 for update`)
		if err != nil {
			return err
		}
		type translation struct {
			ID           int64
			Locale, Body string
		}
		page, err := pgx.CollectRows(rows, pgx.RowToStructByPos[translation])
		if err != nil {
			return err
		}
		if len(page) == 0 {
			return nil
		}
		batch := &pgx.Batch{}
		for _, item := range page {
			batch.Queue(`update site_changelog_translations set published_summary=$3 where changelog_id=$1 and locale=$2`, item.ID, item.Locale, publication.MarkdownSummary(item.Body))
		}
		if err := tx.SendBatch(ctx, batch).Close(); err != nil {
			return err
		}
	}
}

const repairCommentPaths181 = `lock table comment_closure in share row exclusive mode;
 with recursive expected(ancestor_id,descendant_id,depth) as (
 select id,id,0 from comments
 union all
 select c.parent_id,e.descendant_id,e.depth+1 from expected e join comments c on c.id=e.ancestor_id where c.parent_id is not null
 ), obsolete as (
 delete from comment_closure p where not exists(select from expected e where
 (e.ancestor_id,e.descendant_id)=(p.ancestor_id,p.descendant_id)) returning *)
 insert into comment_closure(ancestor_id,descendant_id,depth)
 select e.* from expected e left join comment_closure p using(ancestor_id,descendant_id)
 where p.depth is distinct from e.depth on conflict(ancestor_id,descendant_id) do update set depth=excluded.depth`
