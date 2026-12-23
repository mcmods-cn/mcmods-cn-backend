package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
)

const (
	modExportSchemaVersion    = "mcmods-export/v1"
	modExportCapabilitySchema = "mcmods-capabilities/v1"
	modExportCapabilitiesPath = "compatibility/capabilities.json"
	modExportExpectedPackage  = "zip"
)

type modExportCapability struct {
	ID     string
	Status string
	Source string
	Data   json.RawMessage
}

type modExportCapabilityDocument struct {
	SchemaVersion    string            `json:"schema_version"`
	MinecraftVersion string            `json:"minecraft_version"`
	Loader           string            `json:"loader"`
	FormatContract   string            `json:"format_contract"`
	Capabilities     []json.RawMessage `json:"capabilities"`
}

func validateModExportManifest(manifest modExportManifest) error {
	if manifest.SchemaVersion != modExportSchemaVersion {
		return catalogImportInputMessage("unsupported_schema")
	}
	if manifest.Status != "complete" {
		return withCatalogImportHint(fmt.Errorf("manifest status is %s", manifest.Status), "Use a completed export package.")
	}
	if !strings.EqualFold(strings.TrimSpace(manifest.PackageFormat), modExportExpectedPackage) {
		return withCatalogImportHint(fmt.Errorf("unsupported package format: %s", manifest.PackageFormat), "Use an exporter ZIP package.")
	}
	if manifest.Configuration.AllNamespaces {
		return catalogImportInputMessage("this website import targets one project: export explicit namespace(s) for that project instead of all_namespaces=true")
	}
	if strings.TrimSpace(manifest.MinecraftVersion) == "" || strings.TrimSpace(manifest.ExporterVersion) == "" || strings.TrimSpace(manifest.Loader) == "" || len(manifest.Configuration.Namespaces) == 0 {
		return catalogImportInputMessage("manifest required fields are missing")
	}
	if len(normalizeExportNamespaces(manifest.Configuration.Namespaces)) == 0 {
		return catalogImportInputMessage("manifest contains no valid namespace")
	}
	return nil
}

func decodeModExportCapabilities(raw []byte, manifest modExportManifest) ([]modExportCapability, error) {
	var document modExportCapabilityDocument
	if err := json.Unmarshal(raw, &document); err != nil {
		return nil, fmt.Errorf("decode %s: %w", modExportCapabilitiesPath, err)
	}
	if document.SchemaVersion != modExportCapabilitySchema {
		return nil, fmt.Errorf("unsupported capability schema: %s", document.SchemaVersion)
	}
	if document.FormatContract != manifest.SchemaVersion {
		return nil, fmt.Errorf("capability format contract %q does not match manifest", document.FormatContract)
	}
	if document.MinecraftVersion != manifest.MinecraftVersion || !strings.EqualFold(strings.TrimSpace(document.Loader), strings.TrimSpace(manifest.Loader)) {
		return nil, catalogImportInputMessage("capability environment does not match manifest")
	}

	result := make([]modExportCapability, 0, len(document.Capabilities))
	seen := make(map[string]struct{}, len(document.Capabilities))
	for index, rawCapability := range document.Capabilities {
		var value struct {
			ID     string `json:"id"`
			Status string `json:"status"`
			Source string `json:"source"`
		}
		if err := json.Unmarshal(rawCapability, &value); err != nil {
			return nil, fmt.Errorf("decode capability %d: %w", index, err)
		}
		value.ID = strings.ToLower(strings.TrimSpace(value.ID))
		value.Status = strings.ToLower(strings.TrimSpace(value.Status))
		value.Source = strings.TrimSpace(value.Source)
		if value.ID == "" {
			return nil, fmt.Errorf("capability %d has no id", index)
		}
		if _, duplicate := seen[value.ID]; duplicate {
			return nil, fmt.Errorf("duplicate capability id: %s", value.ID)
		}
		switch value.Status {
		case "available", "degraded", "unavailable":
		default:
			return nil, fmt.Errorf("capability %s has unsupported status %q", value.ID, value.Status)
		}
		seen[value.ID] = struct{}{}
		projected, _ := json.Marshal(value)
		result = append(result, modExportCapability{ID: value.ID, Status: value.Status, Source: value.Source, Data: projected})
	}
	return result, nil
}

func importExportCapabilities(ctx context.Context, tx pgx.Tx, pkg string, caps []modExportCapability, manifest modExportManifest) error {
	if len(caps) > 4096 {
		return fmt.Errorf("capability count exceeds budget")
	}
	doc := modExportCapabilityDocument{SchemaVersion: modExportCapabilitySchema, MinecraftVersion: manifest.MinecraftVersion, Loader: manifest.Loader, FormatContract: manifest.SchemaVersion, Capabilities: []json.RawMessage{}}
	for _, c := range caps {
		doc.Capabilities = append(doc.Capabilities, c.Data)
	}
	data, err := json.Marshal(doc)
	if err != nil {
		return err
	}
	if len(data) > 4<<20 {
		return fmt.Errorf("capability document exceeds budget")
	}
	tag, err := tx.Exec(ctx, `update catalog_import_packages set capability_document=$2 where id=$1 and capability_document is null`, pkg, string(data))
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		var same bool
		if err := tx.QueryRow(ctx, `select capability_document=$2 from catalog_import_packages where id=$1`, pkg, string(data)).Scan(&same); err != nil {
			return err
		}
		if !same {
			return errCatalogImportPackageSourceChanged
		}
		return nil
	}
	return copyImportRows(ctx, tx, "catalog_package_capabilities", []string{"package_id", "capability_id", "status", "source", "data"}, len(caps), func(i int) ([]any, error) {
		c := caps[i]
		return []any{pkg, c.ID, c.Status, c.Source, string(c.Data)}, nil
	})
}
