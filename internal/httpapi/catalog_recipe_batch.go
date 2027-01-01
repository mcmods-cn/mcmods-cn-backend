package httpapi

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
)

func recipeSemanticFingerprint(edit *catalogRecipeEdit) string {
	return sha256Hex(catalogJSON(struct {
		Version    int
		Template   string
		Definition map[string]any
		Bindings   map[string]catalogRecipeBindingEdit
	}{1, strings.TrimSpace(edit.TemplatePublicID), nonNilJSONObject(edit.Definition), edit.Bindings}))
}

func replaceTemplateSlots(ctx context.Context, tx pgx.Tx, templateID int64, slots []catalogTemplateSlotEdit) error {
	keys := make([]string, len(slots))
	roles := make([]string, len(slots))
	ids := make([]string, len(slots))
	for i, slot := range slots {
		keys[i] = slot.SlotKey
		roles[i] = slot.Role
		ids[i] = catalogSnapshotID("canonical-template-slot", "stable", strconv.FormatInt(templateID, 10), slot.SlotKey)
	}
	var conflict bool
	if err := tx.QueryRow(ctx, `select exists(select from recipe_template_slots s join recipe_bindings b on b.template_slot_id=s.id
 left join unnest($2::text[],$3::text[]) proposed(key,role) on lower(s.slot_key)=proposed.key
 where s.template_id=$1 and proposed.role is distinct from s.role)`, templateID, keys, roles).Scan(&conflict); err != nil {
		return err
	}
	if conflict {
		return errCatalogEditorConflict
	}
	if _, err := tx.Exec(ctx, `delete from recipe_template_slots where template_id=$1 and not(lower(slot_key)=any($2))`, templateID, keys); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `update recipe_template_slots set slot_key=lower(slot_key) where template_id=$1 and slot_key<>lower(slot_key)`, templateID); err != nil {
		return err
	}
	// The ordinal constraint is deferred so permutations never require a sentinel.
	_, err := tx.Exec(ctx, `insert into recipe_template_slots(identity_key,template_id,slot_key,role,output_index,ordinal,x,y,width,height,definition)
 select ($3::text[])[i],$1,s->>'slotKey',s->>'role',(s->>'outputIndex')::integer,(s->>'ordinal')::integer,
 (s#>>'{rect,x}')::numeric,(s#>>'{rect,y}')::numeric,(s#>>'{rect,width}')::numeric,(s#>>'{rect,height}')::numeric,coalesce(s->'definition','{}')
 from jsonb_array_elements($2::jsonb) with ordinality p(s,i)
 on conflict(template_id,slot_key) do update set role=excluded.role,output_index=excluded.output_index,
 ordinal=excluded.ordinal,x=excluded.x,y=excluded.y,width=excluded.width,height=excluded.height,definition=excluded.definition`, templateID, catalogJSON(append([]catalogTemplateSlotEdit{}, slots...)), ids)
	return err
}

func canonicalRecipeKind(value string) string {
	if k := ingredientStorageKind(value); k != "" {
		return k
	}
	return value
}

type rawRecipeResource struct{ kind, raw string }

func ensurePlaceholderGameResourceTx(ctx context.Context, tx pgx.Tx, kind, raw string) (int64, error) {
	key := rawRecipeResource{canonicalRecipeKind(strings.TrimSpace(kind)), strings.TrimSpace(raw)}
	lookup := map[rawRecipeResource]int64{key: 0}
	err := resolveRawRecipeResources(ctx, tx, lookup)
	return lookup[key], err
}

func resolveRawRecipeResources(ctx context.Context, tx pgx.Tx, lookup map[rawRecipeResource]int64) error {
	if len(lookup) == 0 {
		return nil
	}
	var kinds, raw, identities, namespaces, paths []string
	for key := range lookup {
		if key.kind == "" || key.raw == "" || len(key.raw) > 255 {
			return errCatalogEditorReference
		}
		kinds = append(kinds, key.kind)
		raw = append(raw, key.raw)
		identities = append(identities, "placeholder:resource:"+sha256Hex([]byte(key.kind+"\x00"+strings.ToLower(key.raw))))
		namespace, path, ok := strings.Cut(key.raw, ":")
		if !ok || namespace == "" {
			namespace, path = "", key.raw
		}
		namespaces = append(namespaces, namespace)
		paths = append(paths, path)
	}
	if _, err := tx.Exec(ctx, `insert into resource_kinds(code,family,user_visible)
 select distinct k,regexp_replace(k,'^.*\.',''),true from unnest($1::text[]) k order by k on conflict(code) do nothing`, kinds); err != nil {
		return err
	}
	// An import may win either unique key. Roll back the entire provisional
	// batch (including public IDs) and read the winners in a fresh snapshot.
	const missing = `with missing as (select p.* from unnest($1::text[],$2::text[],$3::text[],$4::text[],$5::text[]) p(kind,raw,identity,namespace,path)
 where not exists(select from game_resources g where g.kind_code=p.kind and g.canonical_id=p.raw)) `
	args := []any{kinds, raw, identities, namespaces, paths}
	for attempt := 0; attempt < 3; attempt++ {
		err := pgx.BeginFunc(ctx, tx, func(sp pgx.Tx) error {
			if _, err := sp.Exec(ctx, missing+`insert into catalog_entities(identity_key,entity_type,status)
 select identity,'resource','placeholder' from missing order by identity on conflict(identity_key) do nothing`, args...); err != nil {
				return err
			}
			var complete bool
			err := sp.QueryRow(ctx, missing+`, inserted as(insert into game_resources(entity_id,kind_code,canonical_id,namespace,resource_path,resolved)
 select e.id,p.kind,p.raw,p.namespace,p.path,false from missing p join catalog_entities e on e.identity_key=p.identity
 order by p.kind,p.raw on conflict do nothing returning entity_id)
 select (select count(*) from inserted)=(select count(*) from missing) and not exists(
 select from unnest($1::text[],$2::text[],$3::text[]) k(kind,raw,identity) join catalog_entities e on e.identity_key=k.identity
 join game_resources g on g.kind_code=k.kind and g.canonical_id=k.raw where e.id<>g.entity_id and not exists(select from game_resources r where r.entity_id=e.id))`, args...).Scan(&complete)
			if err == nil && !complete {
				return pgx.ErrNoRows
			}
			return err
		})
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `select p.kind,p.raw,r.entity_id from unnest($1::text[],$2::text[]) p(kind,raw)
 join game_resources r on r.kind_code=p.kind and r.canonical_id=p.raw for key share of r`, kinds, raw)
		if err != nil {
			return err
		}
		defer rows.Close()
		count := 0
		for rows.Next() {
			var k rawRecipeResource
			var id int64
			if err = rows.Scan(&k.kind, &k.raw, &id); err != nil {
				return err
			}
			lookup[k] = id
			count++
		}
		if err = rows.Err(); err != nil {
			return err
		}
		if count == len(lookup) {
			return nil
		}
	}
	return errCatalogEditorReference
}

func insertRecipeBindings(ctx context.Context, tx pgx.Tx, recipe, revision int64, bindings map[string]catalogRecipeBindingEdit, keys []string, slots, known map[string]int64) error {
	raw := map[rawRecipeResource]int64{}
	for _, b := range bindings {
		for _, c := range b.Candidates {
			if c.RawResourceID != "" {
				raw[rawRecipeResource{canonicalRecipeKind(c.KindCode), c.RawResourceID}] = 0
			}
		}
	}
	if err := resolveRawRecipeResources(ctx, tx, raw); err != nil {
		return err
	}
	var bindingKeys, definitions []string
	var slotIDs []int64
	type entry struct {
		Key, Binding, Kind, Raw, Path string
		Index                         int
		Resource                      int64
		Amount                        float64
		Probability                   *float64
		Byproduct                     bool
		Definition                    map[string]any
	}
	var entries []entry
	rev := strconv.FormatInt(revision, 10)
	for _, key := range keys {
		b := bindings[key]
		id := catalogSnapshotID("canonical-recipe-binding", rev, strconv.FormatInt(recipe, 10), key)
		bindingKeys = append(bindingKeys, id)
		definitions = append(definitions, string(catalogJSON(nonNilJSONObject(b.Definition))))
		slotIDs = append(slotIDs, slots[key])
		seen := map[int64]bool{}
		for i, c := range b.Candidates {
			resource := known[c.ResourcePublicID]
			if c.RawResourceID != "" {
				resource = raw[rawRecipeResource{canonicalRecipeKind(c.KindCode), c.RawResourceID}]
			}
			if resource <= 0 || seen[resource] {
				return errCatalogEditorReference
			}
			seen[resource] = true
			entries = append(entries, entry{catalogSnapshotID("canonical-recipe-candidate", rev, id, strconv.Itoa(i)), id, canonicalRecipeKind(c.KindCode), c.RawResourceID, fmt.Sprintf("bindings.%s.candidates.%d", key, i), i, resource, c.Amount, c.Probability, c.Byproduct, nonNilJSONObject(c.Definition)})
		}
	}
	if _, err := tx.Exec(ctx, `insert into recipe_bindings(identity_key,recipe_id,template_slot_id,ordinal,definition)
 select k,$1,s,i-1,d::jsonb from unnest($2::text[],$3::bigint[],$4::text[]) with ordinality p(k,s,d,i)`, recipe, bindingKeys, slotIDs, definitions); err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, `with input as materialized(select * from jsonb_to_recordset($2::jsonb)
 as c("Key" text,"Binding" text,"Kind" text,"Raw" text,"Path" text,"Index" int,"Resource" bigint,"Amount" numeric,"Probability" numeric,"Byproduct" boolean,"Definition" jsonb)),
 pending as(insert into unresolved_resource_references(source_entity_id,field_path,kind_code,raw_resource_id,resolved_resource_id,status)
 select $1,"Path","Kind","Raw","Resource",'pending' from input where "Raw"<>''
 and not exists(select from game_resources g join catalog_entities e on e.id=g.entity_id where g.entity_id="Resource" and g.resolved and e.status='active' and e.archived_at is null))
 insert into recipe_binding_candidates(identity_key,binding_id,candidate_index,resource_id,amount,probability,byproduct,definition)
 select "Key",b.id,"Index","Resource","Amount","Probability","Byproduct","Definition" from input join recipe_bindings b on b.recipe_id=$1 and b.identity_key="Binding"`, recipe, catalogJSON(entries))
	if err == nil && tag.RowsAffected() != int64(len(entries)) {
		return errCatalogEditorReference
	}
	return err
}
