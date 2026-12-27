package httpapi

import (
	"encoding/json"
	"errors"
	"reflect"
	"testing"
)

func TestModContentFieldEnabledIsIndependentOfEditable(t *testing.T) {
	var entry modContentEntryTypeDefinition
	if err := json.Unmarshal([]byte(`{"code":"machine","groups":[{"fields":[
		{"code":"legacy","type":"text","paths":[["old"]]},
		{"code":"readonly","type":"number","enabled":true,"editable":false,"paths":[["stats","power"]]},
		{"code":"hidden","type":"number","enabled":false,"editable":true,"paths":[["stats","invalid"]]},
		{"code":"other","type":"json","enabled":false,"editable":false,"paths":[["unregistered"]]}
	]}]}`), &entry); err != nil {
		t.Fatal(err)
	}
	input := map[string]any{"old": "legacy", "stats": map[string]any{"power": 0.0, "invalid": "wrong type"}, "hidden": 12.0, "other": true}
	got, err := canonicalModContentDefinition(entry, input, true)
	if err != nil || !reflect.DeepEqual(got, map[string]any{"legacy": "legacy", "readonly": 0.0}) {
		t.Fatalf("import=%v err=%v", got, err)
	}
	if got, err = canonicalModContentDefinition(entry, input, false); err != nil || len(got) != 0 {
		t.Fatalf("editor=%v err=%v", got, err)
	}
	for _, code := range []string{"hidden", "other", "readonly"} {
		for _, value := range []any{nil, 10.0} {
			if err := validateModContentEntryDefinitionPatch(entry, map[string]any{code: value}); !errors.Is(err, errCatalogEditorInvalid) {
				t.Fatalf("accepted patch %q=%v, err=%v", code, value, err)
			}
		}
	}
	template := modContentTemplateDefinition{EntryTypes: []modContentEntryTypeDefinition{entry, {Code: "item"}}}
	if got := matchImportedEntryType(template, "minecraft.item", map[string]any{"stats": map[string]any{"invalid": 1}}, "item"); got != "item" {
		t.Fatalf("disabled alias selected %s", got)
	}
	if err := projectImportedCatalogJSONFields(map[string]modContentTemplateDefinition{"minecraft.item": template},
		"minecraft.item", "machine", input, input); err != nil {
		t.Fatalf("disabled custom JSON reached projection: %v", err)
	}
}

func TestModContentDisabledFieldsCannotBeRegenerated(t *testing.T) {
	disabled := false
	entry := modContentEntryTypeDefinition{Groups: []modContentEntryTypeGroup{{Fields: []modContentEntryTypeField{
		{Code: "pools", Type: "json"},
		{Code: "definitionAvailable", Type: "boolean", Enabled: &disabled},
		{Code: "possibleItemIds", Type: "reference-list", Enabled: &disabled},
		{Code: "referencedLootTables", Type: "reference-list", Enabled: &disabled},
		{Code: "layoutGroupId", Type: "text", Enabled: &disabled},
	}}}}
	input := map[string]any{"layoutGroupId": "group", "pools": []any{map[string]any{
		"entries": []any{map[string]any{"type": "minecraft:item", "name": "minecraft:apple"}},
	}}}
	for _, kind := range []string{"minecraft.loot_table", "minecraft.advancement"} {
		got, err := normalizeModContentEntryDefinition(entry, kind, input)
		if err != nil || got["pools"] == nil || len(got) != 1 {
			t.Fatalf("derived fields in %s: %+v, %v", kind, got, err)
		}
	}
}
