package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"
)

const maxImportDimensionEdges = 65536

type dimensionRelations struct {
	seen               map[[2]string]struct{}
	biomes, dimensions map[string][]string
}

func newDimensionRelations() *dimensionRelations {
	return &dimensionRelations{seen: make(map[[2]string]struct{}), biomes: map[string][]string{}, dimensions: map[string][]string{}}
}
func (e *dimensionRelations) add(kind, id string, data []byte) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	var ds, bs []string
	for _, f := range []struct {
		out   *[]string
		names []string
	}{
		{&ds, []string{"dimensionIds", "dimension_ids"}},
		{&bs, []string{"biomeIds", "biome_ids", "resolvedBiomeIds", "resolved_biome_ids"}},
	} {
		for _, key := range f.names {
			if raw := fields[key]; raw != nil {
				var values []string
				if err := json.Unmarshal(raw, &values); err != nil {
					return fmt.Errorf("%s.%s: %w", id, key, err)
				}
				if len(values) > maxModContentListEntries {
					return fmt.Errorf("%s.%s exceeds %d entries", id, key, maxModContentListEntries)
				}
				*f.out = append(*f.out, values...)
			}
		}
	}
	switch kind {
	case "minecraft.dimension":
		ds = []string{id}
	case "minecraft.biome":
		bs = []string{id}
	}
	ds = uniqueTrimmed(ds, len(ds))
	bs = uniqueTrimmed(bs, len(bs))
	for _, d := range ds {
		d = strings.ToLower(d)
		for _, b := range bs {
			b = strings.ToLower(b)
			edge := [2]string{d, b}
			if _, ok := e.seen[edge]; ok {
				continue
			}
			if len(e.seen) >= maxImportDimensionEdges {
				return fmt.Errorf("%s: import exceeds %d distinct dimension-biome edges", id, maxImportDimensionEdges)
			}
			if len(e.biomes[d]) >= maxModContentListEntries || len(e.dimensions[b]) >= maxModContentListEntries {
				return fmt.Errorf("%s: edge %s -> %s exceeds %d relations per resource", id, d, b, maxModContentListEntries)
			}
			e.seen[edge] = struct{}{}
			e.biomes[d] = append(e.biomes[d], b)
			e.dimensions[b] = append(e.dimensions[b], d)
		}
	}
	return nil
}

// Canonical staging snapshots already belong to one job attempt. Stream only
// their reference fields after the last batch and before any revision is ready.
func finishDimensionRelations(ctx context.Context, tx pgx.Tx, job, token string, ids []string) error {
	rows, err := tx.Query(ctx, `select g.kind_code,g.canonical_id,jsonb_build_object('dimensionIds',s.data->'dimensionIds',
 'biomeIds',s.data->'biomeIds','resolvedBiomeIds',s.data->'resolvedBiomeIds')
 from resource_import_snapshots s join catalog_import_revisions r on r.id=s.revision_id
 join game_resources g on g.entity_id=s.resource_id
 where r.id=any($1) and r.job_id=$2 and r.import_run_token=$3 and r.status='staging' and not r.is_active
 and g.kind_code in ('minecraft.dimension','minecraft.biome','minecraft.natural_generation')`, ids, job, token)
	if err != nil {
		return err
	}
	defer rows.Close()
	edges := newDimensionRelations()
	for rows.Next() {
		var kind, id string
		var data []byte
		if err = rows.Scan(&kind, &id, &data); err != nil {
			return err
		}
		if err = edges.add(kind, id, data); err != nil {
			return err
		}
	}
	if err = finishRows(rows); err != nil {
		return err
	}
	if len(edges.seen) == 0 {
		return nil
	}
	for _, values := range []map[string][]string{edges.dimensions, edges.biomes} {
		for _, list := range values {
			sort.Strings(list)
		}
	}
	_, err = tx.Exec(ctx, `with `+disabledBuiltinFieldsCTE+`, desired as (
 select 'minecraft.dimension' kind,key,'biomeIds' field,value from jsonb_each($4::jsonb)
 union all select 'minecraft.biome',key,'dimensionIds',value from jsonb_each($5::jsonb))
 update resource_import_snapshots s set data=jsonb_set(s.data,array[d.field],d.value)
 from catalog_import_revisions r,game_resources g join desired d on g.kind_code=d.kind and lower(g.canonical_id)=d.key
 where s.revision_id=r.id and s.resource_id=g.entity_id and r.id=any($1) and r.job_id=$2 and r.import_run_token=$3
 and not exists(select from disabled_fields f where f.kind_code=g.kind_code and f.entry_type_code=s.entry_type_code and d.field=any(f.codes))
 and r.status='staging' and not r.is_active and s.data->d.field is distinct from d.value`, ids, job, token, edges.biomes, edges.dimensions)
	return err
}
