package httpapi

import (
	"archive/zip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"sort"
	"strings"
)

type exportInventory struct {
	counts              map[string]int
	available, fallback map[string]struct{}
	complete            []string
	partial             bool
}
type catalogShape struct{ array, count, stage string }

func exportCatalogShape(name string) (string, catalogShape) {
	k := exportDocumentKind(name)
	switch k {
	case "natural_generation":
		return k, catalogShape{"entries", "entry_count", "natural_generation_entries"}
	case "world_structures":
		return k, catalogShape{"structures", "count", "structure_definitions"}
	case "worldgen_data":
		return k, catalogShape{"files", "count", "data_files"}
	case "dimensions":
		return k, catalogShape{k, "dimension_count", k}
	case "ingredients":
		return k, catalogShape{"types", "ingredient_count", "ingredients"}
	case "key_mappings":
		return k, catalogShape{"entries", "count", k}
	case "":
		if !isExportRegistryFile(name) {
			return "", catalogShape{}
		}
		k = strings.TrimSuffix(path.Base(name), ".json")
		switch k {
		case "mods", "machines", "villager_trades":
			return "", catalogShape{}
		}
		return k, catalogShape{"entries", "count", k}
	}
	return k, catalogShape{k, "count", k}
}

func inspectExportInventory(ctx context.Context, m modExportManifest, files map[string]*zip.File) (*exportInventory, error) {
	v := &exportInventory{counts: map[string]int{}, partial: m.ErrorCount > 0 || len(m.Errors) > 0}
	v.available = make(map[string]struct{}, len(files))
	v.fallback = map[string]struct{}{}
	for name := range files {
		v.available[name] = struct{}{}
	}
	revisions := map[string]string{}
	for _, ns := range normalizeExportNamespaces(m.Configuration.Namespaces) {
		revisions[ns] = ns
	}
	if len(revisions) == 0 || len(revisions) != len(m.Configuration.Namespaces) || len(revisions) > 128 {
		return nil, catalogImportInputMessage("invalid or duplicate namespaces")
	}
	expected := map[string]int{}
	stages := map[string]bool{}
	for _, s := range m.Stages {
		if s.ID == "" || stages[s.ID] {
			return nil, errors.New("invalid manifest stage")
		}
		stages[s.ID] = true
		if s.Status != "complete" {
			v.partial = true
			continue
		}
		for k, n := range s.Counts {
			if n < 0 {
				return nil, errors.New("negative manifest count")
			}
			if s.ID == "jei_ingredients" && k == "ingredients" || s.ID == "registry_data" || s.ID == "worldgen_data" || s.ID == "advancements" || s.ID == "content_associations" {
				if old, ok := expected[k]; ok && old != n {
					return nil, errors.New("conflicting manifest counts")
				}
				expected[k] = n
			}
		}
	}
	for name, file := range files {
		kind, shape := exportCatalogShape(name)
		if kind == "" {
			continue
		}
		n, counted, err := v.scanCatalog(ctx, file, name, kind, shape, revisions)
		if err != nil {
			return nil, catalogImportFileHint(err, "the resource inventory", name)
		}
		if want, ok := expected[shape.stage]; ok {
			if n != want {
				return nil, catalogImportInputMessage("manifest count mismatch")
			}
			counted = true
			delete(expected, shape.stage)
		}
		if counted {
			v.complete = append(v.complete, kind)
		}
	}
	for _, k := range []string{"items", "blocks", "entity_types", "mob_effects", "enchantments", "fluids", "key_mappings", "creative_tabs", "menu_types", "block_entity_types", "ingredients", "advancements", "dimensions", "biomes", "loot_tables", "natural_generation_entries", "structure_definitions", "data_files"} {
		if _, missing := expected[k]; missing {
			return nil, catalogImportInputMessage("manifest catalog missing: " + k)
		}
	}
	v.available = nil
	// Empty declarations do not count as evidence. With no observed IDs a
	// metadata-only package cannot authorize destructive reconciliation.
	if len(v.counts) == 0 {
		v.complete = nil
	}
	sort.Strings(v.complete)
	return v, nil
}

func (v *exportInventory) scanCatalog(ctx context.Context, file *zip.File, name, kind string, shape catalogShape, revisions map[string]string) (int, bool, error) {
	if file.UncompressedSize64 > uint64(maxExportReadBatchBytes) {
		return 0, false, errors.New("catalog exceeds read budget")
	}
	r, err := file.Open()
	if err != nil {
		return 0, false, err
	}
	defer r.Close()
	d := json.NewDecoder(io.LimitReader(r, maxExportReadBatchBytes+1))
	token, err := d.Token()
	if err != nil || token != json.Delim('{') {
		return 0, false, errors.New("invalid catalog")
	}
	fields := map[string]bool{}
	ids := map[string]bool{}
	total := 0
	var count *int
	add := func(obj map[string]any) error {
		if err := context.Cause(ctx); err != nil {
			return err
		}
		if explicit, exists := obj["namespace"]; exists {
			if _, ok := explicit.(string); !ok {
				return errors.New("invalid catalog namespace")
			}
		}
		id := exportString(obj["id"])
		switch kind {
		case "natural_generation":
			id = exportString(obj["generation_id"])
		case "world_structures":
			id = exportString(obj["structure_id"])
		case "worldgen_data":
			var e error
			id, e = exportWorldgenDataResourceID(obj)
			if e != nil {
				return e
			}
		case "ingredients":
			if id == "" {
				id = defaultString(exportString(obj["resource_location"]), exportString(obj["unique_id"]))
			}
		}
		if err := validateCatalogIdentity(kind, id, exportString(obj["namespace"])); err != nil {
			return err
		}
		ns, _, _ := exportSourceResourceParts(kind, id, exportString(obj["namespace"]))
		if revisions[ns] == "" {
			return fmt.Errorf("undeclared resource namespace %q", ns)
		}
		key := id
		if kind == "ingredients" {
			key = exportString(obj["ingredient_type"]) + "\x00" + id
		}
		if ids[key] {
			return errors.New("duplicate catalog identity")
		}
		ids[key] = true
		v.counts[ns]++
		total++
		if collectPartialNormalizationFallbacks(obj, v.available, v.fallback) {
			if exportDocumentKind(name) != "" {
				v.fallback[name] = struct{}{}
			}
			v.partial = true
		}
		return nil
	}
	for d.More() {
		t, e := d.Token()
		if e != nil {
			return 0, false, e
		}
		k := t.(string)
		if fields[k] {
			return 0, false, errors.New("duplicate catalog field")
		}
		fields[k] = true
		switch k {
		case shape.count:
			if e = d.Decode(&count); e != nil || count == nil || *count < 0 {
				return 0, false, errors.New("invalid catalog count")
			}
		case "registry":
			var id string
			if e = d.Decode(&id); e != nil || id != kind {
				return 0, false, errors.New("registry path mismatch")
			}
		case shape.array:
			if t, e = d.Token(); e != nil || t != json.Delim('[') {
				return 0, false, errors.New("missing catalog array")
			}
			for d.More() {
				var obj map[string]any
				if e = d.Decode(&obj); e != nil {
					return 0, false, e
				}
				if kind == "ingredients" {
					list, ok := obj["entries"].([]any)
					if !ok {
						return 0, false, errors.New("invalid ingredient group")
					}
					if n, ok := obj["count"]; ok && n != float64(len(list)) {
						return 0, false, errors.New("ingredient count mismatch")
					}
					for _, item := range list {
						value, ok := item.(map[string]any)
						if !ok {
							return 0, false, errors.New("invalid ingredient")
						}
						value["ingredient_type"] = obj["ingredient_type"]
						if e = add(value); e != nil {
							return 0, false, e
						}
					}
				} else if e = add(obj); e != nil {
					return 0, false, e
				}
			}
			if _, e = d.Token(); e != nil {
				return 0, false, e
			}
		case "partial_count", "definition_missing_count", "skipped_count", "failed_count":
			var n *int
			if e = d.Decode(&n); e != nil || n == nil || *n < 0 {
				return 0, false, errors.New("invalid catalog diagnostics")
			}
			if *n > 0 {
				v.partial = true
			}
		case "normalization_status":
			var status string
			if e = d.Decode(&status); e != nil || strings.TrimSpace(status) == "" {
				return 0, false, errors.New("invalid normalization status")
			}
			if !strings.EqualFold(strings.TrimSpace(status), "complete") {
				v.partial = true
				if exportDocumentKind(name) != "" {
					v.fallback[name] = struct{}{}
				}
			}
		default:
			var extra json.RawMessage
			if e = d.Decode(&extra); e != nil {
				return 0, false, e
			}
			if (k == "remote_server_data_complete" || k == "complete") && string(extra) != "true" {
				v.partial = true
			}
		}
	}
	if _, err = d.Token(); err != nil {
		return 0, false, err
	}
	if err = ensureJSONEOF(d); err != nil {
		return 0, false, err
	}
	if !fields[shape.array] || count != nil && *count != total {
		return 0, false, errors.New("missing array or inconsistent catalog count")
	}
	return total, count != nil, nil
}
func validateCatalogIdentity(kind, id, explicit string) error {
	ns, _, ok := exportSourceResourceParts(kind, id, explicit)
	if !ok || len(id) > 1024 || kind != "key_mappings" && !validExportResourceID(id) || explicit != "" && !strings.EqualFold(ns, strings.TrimSpace(explicit)) {
		return fmt.Errorf("invalid %s resource ID or namespace", kind)
	}
	return nil
}
