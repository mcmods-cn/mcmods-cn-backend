package httpapi

import (
	"maps"
	"strings"
)

// Only importer rows pass this boundary. Human-authored editor definitions
// retain their separate explicit schema and authorization contract.
func projectImportedCatalogJSONFields(templates map[string]modContentTemplateDefinition, kindCode, entryTypeCode string, source, definition map[string]any) error {
	template, ok := templates[strings.ToLower(strings.TrimSpace(kindCode))]
	if !ok {
		return nil
	}
	entryType, err := selectModContentEntryType(template.EntryTypes, entryTypeCode, kindCode, true, false)
	if err != nil {
		return err
	}
	for _, group := range entryType.Groups {
		for _, field := range group.Fields {
			if !field.enabled() || field.Type != "json" {
				continue
			}
			value, exists := definition[field.Code]
			if !exists {
				continue
			}
			rule := registeredImportedCatalogJSONRule(field.Code)
			if rule == nil {
				return exportAssetRegistrationError("catalog_json_field", kindCode+"/"+field.Code)
			}
			paths := append(append([][]string{}, field.Paths...), []string{field.Code})
			if original, exists := modContentDefinitionValue(source, paths); exists {
				if _, err := rule.project(original); err != nil {
					return exportAssetRegistrationError("catalog_json_field", kindCode+"/"+field.Code)
				}
			}
			projected, err := rule.project(value)
			if err != nil {
				return exportAssetRegistrationError("catalog_json_field", kindCode+"/"+field.Code)
			}
			definition[field.Code] = projected
		}
	}
	return nil
}

func registeredImportedCatalogJSONRule(code string) *exportJSONRule {
	switch code {
	case "display":
		return exportDisplayJSONRule()
	case "requirements":
		return exportArrayRule(exportArrayRule(exportStringRule()))
	case "rewards":
		return exportAdvancementJSONRule(true).fields["rewards"]
	case "categoryNames":
		return exportMapRule(exportStringRule())
	case "defaultState":
		return exportMapRule(exportScalarRule())
	case "attributeModifiers", "combatModifiers", "effectAttributeModifiers":
		modifier := exportObjectRule(map[string]*exportJSONRule{})
		exportFields(modifier, "attribute uuid id name operation slot", exportStringRule())
		exportFields(modifier, "amount operation_id base_amount amount_at_amplifier_0 amount_at_amplifier_1", exportNumberRule())
		return exportArrayRule(exportObjectRule(map[string]*exportJSONRule{"slot": exportStringRule(), "modifiers": exportArrayRule(modifier), "attribute": exportStringRule(), "uuid": exportStringRule(), "id": exportStringRule(), "name": exportStringRule(), "operation": exportStringRule(), "operation_id": exportNumberRule(), "amount": exportNumberRule(), "base_amount": exportNumberRule(), "amount_at_amplifier_0": exportNumberRule(), "amount_at_amplifier_1": exportNumberRule()}))
	case "defaultEquipment":
		return exportArrayRule(exportObjectRule(map[string]*exportJSONRule{"slot": exportStringRule(), "item": exportStringRule(), "count": exportNumberRule(), "nbt_snbt": exportStringRule(), "nbt": exportStringRule()}))
	case "costs":
		rule := exportObjectRule(map[string]*exportJSONRule{})
		rule.items = rule
		// base is an existing optional storage-contract field (the MC1.20.1
		// producer can omit costs entirely); do not widen to arbitrary JSON.
		exportFields(rule, "level base per_level_above_first min max min_cost max_cost minimum maximum", exportNumberRule())
		return rule
	case "spawnData":
		return exportMapRule(exportArrayRule(exportObjectRule(map[string]*exportJSONRule{"type": exportStringRule(), "weight": exportNumberRule(), "minCount": exportNumberRule(), "maxCount": exportNumberRule(), "min_count": exportNumberRule(), "max_count": exportNumberRule()})))
	case "effects":
		rule := exportObjectRule(map[string]*exportJSONRule{})
		exportFields(rule, "fog_color water_color water_fog_color sky_color foliage_color grass_color", exportNumberRule())
		exportFields(rule, "grass_color_modifier ambient_sound", exportStringRule())
		rule.fields["mood_sound"] = exportObjectRule(map[string]*exportJSONRule{"sound": exportStringRule(), "tick_delay": exportNumberRule(), "block_search_extent": exportNumberRule(), "offset": exportNumberRule()})
		rule.fields["additions_sound"] = exportObjectRule(map[string]*exportJSONRule{"sound": exportStringRule(), "tick_chance": exportNumberRule()})
		rule.fields["music"] = exportObjectRule(map[string]*exportJSONRule{"sound": exportStringRule(), "min_delay": exportNumberRule(), "max_delay": exportNumberRule(), "replace_current_music": exportBoolRule()})
		rule.fields["particle"] = exportObjectRule(map[string]*exportJSONRule{"probability": exportNumberRule(), "options": exportObjectRule(map[string]*exportJSONRule{"type": exportStringRule(), "color": exportArrayRule(exportNumberRule()), "scale": exportNumberRule(), "block_state": exportWorldgenDefinitionJSONRule(), "item": exportObjectRule(map[string]*exportJSONRule{"id": exportStringRule(), "Count": exportNumberRule(), "tag": exportStringRule()})})})
		return rule
	case "pools":
		return exportLootJSONRule()
	case "placement":
		return naturalGenerationRules.placement
	case "generatorSettings":
		return exportGeneratorSettingsRule()
	case "biomeSource", "outputs", "targets", "size", "biomeSelectors", "startHeight":
		return exportWorldgenDefinitionJSONRule()
	}
	return nil
}

func exportGeneratorSettingsRule() *exportJSONRule {
	worldgen := exportWorldgenDefinitionJSONRule()
	// A flat generator's structure set is a registry tag or a list of IDs.
	// Only the settings root has this field, not every nested worldgen codec.
	settings := *worldgen
	settings.fields = maps.Clone(worldgen.fields)
	settings.fields["structure_overrides"] = &exportJSONRule{
		nonNull: true,
		items:   &exportJSONRule{strings: true, validString: validExportResourceID},
		strings: true,
		validString: func(value string) bool {
			id, tagged := strings.CutPrefix(value, "#")
			return tagged && validExportResourceID(id)
		},
	}
	return &settings
}
