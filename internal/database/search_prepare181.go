package database

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// The two functions have their own namespace until the final switch. In
// particular a 180 reader must never use its old GIN with new tokenization.
const importNames181 = `create or replace function catalog_import_names(names jsonb) returns text language sql immutable strict parallel safe as $$
 select coalesce(string_agg(value,chr(31) order by key),'') from jsonb_each_text(case when jsonb_typeof(names)='object' then names else '{}'::jsonb end)
$$`

type searchIndex181 struct{ name, definition string }

// PostgreSQL 18's canonical pg_get_indexdef tails. Validate the actual
// relation, expression, operator class and predicate, even after a restart.
var gramIndexes181 = []searchIndex181{
	{"catalog_search_resources", "game_resources USING gin (catalog_search_grams(canonical_id))"},
	{"catalog_search_aliases", "game_resource_aliases USING gin (catalog_search_grams(alias_id))"},
	{"catalog_search_tags", "catalog_tags USING gin (catalog_search_grams(canonical_id))"},
	{"catalog_search_translations", "content_localizations USING gin (catalog_search_grams(name)) WHERE ((catalog_entity_id IS NOT NULL) AND (review_status = 'approved'::text))"},
	{"catalog_search_imports", "resource_import_snapshots USING gin (catalog_search_grams(catalog_import_names(names)))"},
	{"minecraft_server_name_grams", "minecraft_servers USING gin (catalog_search_grams(name))"},
}
var serverModIndexes181 = []searchIndex181{
	{"server_raw_mod_search", "minecraft_server_mods USING gin (catalog_search_grams(raw_mod_id))"},
	{"server_mod_identifier_search", "mod_identifiers USING gin (catalog_search_grams(identifier))"},
	{"server_approved_mod_search", "mods USING gin (catalog_search_grams(((((((project_code || ' '::text) || slug) || ' '::text) || primary_name) || ' '::text) || secondary_name))) WHERE (review_status = 'approved'::text)"},
}

func searchIndexes181(gen int) []searchIndex181 {
	if gen < 172 || gen >= 181 {
		return nil
	}
	indexes := append([]searchIndex181{}, gramIndexes181...)
	indexes = append(indexes, serverModIndexes181...)
	if gen < 180 {
		indexes = append(indexes,
			searchIndex181{"catalog_tag_registry_key_folded", "catalog_tags USING btree (lower(((registry || ':'::text) || canonical_id)), entity_id)"},
			searchIndex181{"catalog_name_search_prefix", "content_localizations USING btree (lower(name) text_pattern_ops) WHERE ((catalog_entity_id IS NOT NULL) AND (review_status = 'approved'::text))"},
			searchIndex181{"idx_minecraft_servers_search", "minecraft_servers USING gin (to_tsvector('simple'::regconfig, ((((((name || ' '::text) || short_description) || ' '::text) || body_markdown) || ' '::text) || last_motd)))"})
	}
	return indexes
}
func (i searchIndex181) pending() string { return "pending181_" + i.name }
func (i searchIndex181) ddl() string {
	def := strings.NewReplacer("catalog_search_grams(", "mcmods_search_181.catalog_search_grams(", "catalog_import_names(", "mcmods_search_181.catalog_import_names(").Replace(i.definition)
	return "CREATE INDEX " + i.pending() + " ON public." + def
}
func (i searchIndex181) inspect(ctx context.Context, q schemaQueryer) (exists, valid bool, err error) {
	var actual string
	err = q.QueryRow(ctx, `select pg_get_indexdef(indexrelid),indisready and indisvalid and indislive from pg_index where indexrelid=to_regclass($1)`, "public."+i.pending()).Scan(&actual, &valid)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	if actual != i.ddl() {
		return true, false, fmt.Errorf("unexpected staged index %s on generation 181 upgrade", i.name)
	}
	return true, valid, nil
}

// Exclusions apply only to an old source. All twelve names are accounted
// for separately, and the target fingerprint has no exclusions at all.
func sourceFingerprint181(ctx context.Context, tx pgx.Tx, gen int, sequences, staging bool) (string, error) {
	var pending []string
	for _, i := range searchIndexes181(gen) {
		pending = append(pending, i.pending())
	}
	return fingerprintColumns(ctx, tx, "public", sequences, staging, gen >= 180, pending...)
}

func checkSearchRoutines181(ctx context.Context, tx pgx.Tx) error {
	var safe bool
	err := tx.QueryRow(ctx, `select nspowner=(select oid from pg_roles where rolname=current_user) and not exists(
 select from aclexplode(nspacl) where privilege_type='CREATE' and grantee<>nspowner)
 and (select count(*)=2 from pg_proc where pronamespace=n.oid)
 from pg_namespace n where nspname='mcmods_search_181'`).Scan(&safe)
	if err != nil {
		return err
	}
	if !safe {
		return errors.New("unexpected owner or contents of search preparation schema")
	}
	for _, ddl := range []string{grams181, importNames181} {
		head, body, _ := strings.Cut(ddl, "$$")
		signature, _, _ := strings.Cut(strings.TrimPrefix(head, "create or replace function "), " returns ")
		_, ret, _ := strings.Cut(head, " returns ")
		expected := "CREATE OR REPLACE FUNCTION mcmods_search_181." + signature + "\n RETURNS " + strings.Fields(ret)[0] + "\n LANGUAGE sql\n IMMUTABLE PARALLEL SAFE STRICT\nAS $function$" + strings.TrimSuffix(body, "$$") + "$function$\n"
		var actual string
		if err = tx.QueryRow(ctx, `select pg_get_functiondef(oid) from pg_proc where pronamespace='mcmods_search_181'::regnamespace and proname=$1 and proowner=(select oid from pg_roles where rolname=current_user)`, strings.Split(signature, "(")[0]).Scan(&actual); err != nil {
			return err
		}
		if actual != expected {
			return fmt.Errorf("unexpected staged search function %s", signature)
		}
	}
	return nil
}

func prepareSearch181(ctx context.Context, c *pgxpool.Conn, gen int) error {
	started := time.Now()
	var startLSN string
	var size int64
	if err := c.QueryRow(ctx, "select pg_current_wal_insert_lsn()::text,pg_database_size(current_database())").Scan(&startLSN, &size); err != nil {
		return err
	}
	if err := pgx.BeginFunc(ctx, c, func(tx pgx.Tx) error {
		if err := checkUpgradeSource(ctx, tx, gen); err != nil {
			return err
		}
		if err := verifyFKTriggers(ctx, tx); err != nil {
			return err
		}
		var existing bool
		if err := tx.QueryRow(ctx, "select to_regnamespace('mcmods_search_181') is not null").Scan(&existing); err != nil {
			return err
		}
		if !existing {
			if _, err := tx.Exec(ctx, "create schema mcmods_search_181"); err != nil {
				return err
			}
			for _, ddl := range []string{grams181, importNames181} {
				if _, err := tx.Exec(ctx, strings.Replace(ddl, "function ", "function mcmods_search_181.", 1)); err != nil {
					return err
				}
			}
		}
		return checkSearchRoutines181(ctx, tx)
	}); err != nil {
		return err
	}
	for _, i := range searchIndexes181(gen) {
		exists, valid, err := i.inspect(ctx, c)
		if err != nil {
			return err
		}
		if valid {
			continue
		}
		if exists {
			if _, err = c.Exec(ctx, "drop index concurrently public."+i.pending()); err != nil {
				return err
			}
		}
		start := time.Now()
		if _, err = c.Exec(ctx, strings.Replace(i.ddl(), "CREATE INDEX ", "CREATE INDEX CONCURRENTLY ", 1)); err != nil {
			return fmt.Errorf("prepare search index %s: %w", i.name, err)
		}
		slog.Info("prepared search index", "source", gen, "index", i.name, "elapsed", time.Since(start))
	}
	var wal, growth int64
	if err := c.QueryRow(ctx, "select pg_wal_lsn_diff(pg_current_wal_insert_lsn(),$1::pg_lsn)::bigint,pg_database_size(current_database())-$2::bigint", startLSN, size).Scan(&wal, &growth); err != nil {
		return err
	}
	slog.Info("search preparation complete", "source", gen, "elapsed", time.Since(started), "cluster_wal_bytes", wal, "database_growth_bytes", growth)
	return nil
}

func adoptSearch181(ctx context.Context, tx pgx.Tx, gen int) error {
	if err := checkSearchRoutines181(ctx, tx); err != nil {
		return err
	}
	for _, i := range searchIndexes181(gen) {
		_, valid, err := i.inspect(ctx, tx)
		if err != nil {
			return err
		}
		if !valid {
			return fmt.Errorf("incomplete search index %s", i.name)
		}
	}
	if gen == 180 {
		for _, i := range gramIndexes181 {
			if _, err := tx.Exec(ctx, "drop index public."+i.name); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, "drop function catalog_search_grams(text), catalog_import_names(jsonb)"); err != nil {
			return err
		}
	} else if _, err := tx.Exec(ctx, "drop index idx_minecraft_servers_search"); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `alter function mcmods_search_181.catalog_search_grams(text) set schema public;
 alter function mcmods_search_181.catalog_import_names(jsonb) set schema public;
 drop schema mcmods_search_181`); err != nil {
		return err
	}
	for _, i := range searchIndexes181(gen) {
		if _, err := tx.Exec(ctx, "alter index public."+i.pending()+" rename to "+i.name); err != nil {
			return err
		}
	}
	return nil
}
