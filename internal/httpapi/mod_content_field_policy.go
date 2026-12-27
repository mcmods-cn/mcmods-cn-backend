package httpapi

// Read the current policy once per statement, including for snapshots staged
// before an administrator changed a field. Field codes are local to a subtype.
// Keep field expansion inside the subtype. Joining each field to every kind
// produces very large row estimates even when every field is enabled.
const disabledContentFieldColumns = `lower(btrim(entry->>'code')) entry_type_code,
	array(select jsonb_array_elements_text(jsonb_path_query_array(entry,
		'$.groups[*].fields[*] ? (@.enabled == false).code'))) codes`

const disabledContentFieldsFromSQL = `
	cross join lateral jsonb_array_elements(t.definition->'entryTypes') entry
	where t.status='active' and t.definition @> '{"entryTypes":[{"groups":[{"fields":[{"enabled":false}]}]}]}'
		and entry @> '{"groups":[{"fields":[{"enabled":false}]}]}'`

const disabledBuiltinFieldsCTE = `disabled_fields as materialized (
	select lower(btrim(kind)) kind_code,` + disabledContentFieldColumns + `
	from mod_content_templates t
	cross join lateral jsonb_array_elements_text(t.definition->'resourceKinds') kind` + disabledContentFieldsFromSQL + `
	and t.builtin
)`

const importedFieldPolicyJoin = `
	left join disabled_fields disabled on disabled.kind_code=resource.kind_code
		and disabled.entry_type_code=snapshot.entry_type_code`

const visibleSnapshotData = `case when disabled.codes is null then snapshot.data else snapshot.data-disabled.codes end`

// A replacement may carry forward hidden values only from the stored detail.
// This applies to imports, layout edits and resetting a layout to its snapshot.
const protectedContentDefinition = `case when disabled.codes is null then snapshot.data else
	(snapshot.data-disabled.codes) || coalesce((select jsonb_object_agg(k,prior.definition->k)
		from unnest(disabled.codes) k where prior.definition ? k),'{}'::jsonb) end`

// Section cards and the advancement graph use a small projection of the same
// document. Resolve the section's own template, including mod-specific ones.
const disabledSectionFieldsCTE = `disabled_fields as materialized (
	select ` + disabledContentFieldColumns + `
	from mod_content_sections section join mod_content_templates t on t.id=section.template_id` + disabledContentFieldsFromSQL + `
	and section.id=$1
)`

const visibleSectionDefinitionJoin = `
	left join disabled_fields disabled on disabled.entry_type_code=coalesce(detail.entry_type_code,imported.entry_type_code)
	left join lateral (select (case when detail.definition is not null and detail.definition<>'{}'::jsonb
		then detail.definition else coalesce(imported.data,'{}'::jsonb) end) - coalesce(disabled.codes,'{}'::text[]) data) effective on true`
