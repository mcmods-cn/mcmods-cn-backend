package httpapi

import (
	"testing"
	"time"
)

const attributeTemplatesPath = "/api/v1/admin/mod-content-attribute-templates"

type lootFieldFixture struct {
	TemplatePublicID string
	UpdatedAt        time.Time
	Definition       map[string]any
}

func loadLootFields(t *testing.T, f test013Fixture) lootFieldFixture {
	t.Helper()
	list := decodeTEST022Data[struct{ Items []lootFieldFixture }](t, f.require(t, f.reviewer, "GET", attributeTemplatesPath+"?q=loot_table", nil, 200))
	if len(list.Items) != 1 {
		t.Fatalf("loot templates=%d", len(list.Items))
	}
	return list.Items[0]
}

func (a lootFieldFixture) group(t *testing.T) map[string]any {
	t.Helper()
	for _, entry := range exportObjectArray(a.Definition["entryTypes"]) {
		if entry["code"] == "loot_table" {
			return exportObjectArray(entry["groups"])[0]
		}
	}
	t.Fatal("missing built-in loot_table subtype")
	return nil
}

func (a lootFieldFixture) save(t *testing.T, f test013Fixture, want int) lootFieldFixture {
	t.Helper()
	raw := f.require(t, f.reviewer, "PUT", attributeTemplatesPath+"/"+a.TemplatePublicID,
		adminModContentAttributeTemplateEdit{ExpectedUpdatedAt: a.UpdatedAt, Definition: a.Definition}, want)
	if want != 200 {
		return a
	}
	return decodeTEST022Data[lootFieldFixture](t, raw)
}

func (a lootFieldFixture) setEnabled(t *testing.T, f test013Fixture, enabled bool) lootFieldFixture {
	t.Helper()
	fields := exportObjectArray(a.group(t)["fields"])
	var changed int
	for _, field := range fields {
		if field["code"] == "category" || field["code"] == "customLabel" {
			field["enabled"] = enabled
			changed++
		}
	}
	if changed != 2 {
		t.Fatalf("expected two fields, got %d", changed)
	}
	saved := a.save(t, f, 200)
	read := loadLootFields(t, f)
	for _, doc := range []lootFieldFixture{saved, read} {
		var found int
		for _, field := range exportObjectArray(doc.group(t)["fields"]) {
			if field["code"] == "category" || field["code"] == "customLabel" {
				if field["enabled"] != enabled {
					t.Fatalf("flag not persisted: %v", field)
				}
				found++
			}
		}
		if found != 2 {
			t.Fatalf("lost template fields: %d", found)
		}
	}
	return read
}

func addCustomLootField(t *testing.T, f test013Fixture) lootFieldFixture {
	t.Helper()
	grantTEST044Permissions(t, f.ctx, f.db, f.userIDs[f.reviewer], "admin.config.read", "admin.config.write")
	a := loadLootFields(t, f)
	group := a.group(t)
	fields := group["fields"].([]any)
	field := map[string]any{"code": "customLabel", "type": "text", "names": map[string]string{"en-US": "Custom label"},
		"paths": [][]string{{"extra", "label"}}}
	group["fields"] = append(fields, field)
	return a.save(t, f, 200)
}

func TestModContentFieldDisableEditorIntegration(t *testing.T) {
	f := newTEST013Fixture(t)
	a := addCustomLootField(t, f)
	version := f.version(t, f.editor, "test013-mod", "manual")
	section := f.section(t, version.PublicID, a.TemplatePublicID)
	resource := f.resource(t, version.PublicID, section.PublicID, "test013:manual", "minecraft.loot_table", "loot_table",
		map[string]any{"category": "original", "customLabel": "saved", "path": "before"})
	f.review(t, resource, f.editor, "approved")
	const base = "/api/v1/mods/test013-mod/content-resources"
	path := base + "/" + resource.PublicID
	edit := modContentResourceEdit{ResourcePublicID: resource.PublicID, VersionPublicID: version.PublicID, SectionPublicID: &section.PublicID,
		EntryTypeCode: "loot_table", BaseRevisionID: &resource.RevisionID, DefaultLocale: "en-US",
		Localizations: []catalogLocalizationEdit{{Locale: "en-US", Name: "Manual"}},
		Definition:    map[string]any{"category": "pending", "customLabel": "pending", "path": "after"}}
	pending := f.submit(t, f.editor, "PUT", path, edit, 200)
	a = a.setEnabled(t, f, false)
	f.review(t, pending, f.editor, "approved")
	f.require(t, f.editor, "POST", base, modContentResourceEdit{VersionPublicID: version.PublicID, SectionPublicID: &section.PublicID,
		CanonicalID: "test013:forged", KindCode: "minecraft.loot_table", EntryTypeCode: "loot_table", DefaultLocale: "en-US",
		Definition: map[string]any{"category": "forged"}, Localizations: edit.Localizations}, 422)
	edit.BaseRevisionID = &pending.RevisionID
	for _, key := range []string{"category", "customLabel"} {
		for _, value := range []any{nil, "forged"} {
			edit.Definition = map[string]any{key: value}
			f.require(t, f.editor, "PUT", path, edit, 422)
		}
	}
	edit.Definition = map[string]any{"path": "edited"}
	updated := f.submit(t, f.editor, "PUT", path, edit, 200)
	f.review(t, updated, f.editor, "approved")
	_, stored := test013DetailRevision(t, f, resource.PublicID, version.PublicID)
	if stored["category"] != "original" || stored["customLabel"] != "saved" || stored["path"] != "edited" {
		t.Fatalf("protected edit=%v", stored)
	}
	type detail struct {
		Definition       map[string]any
		SchemaDefinition modContentTemplateDefinition
	}
	read := func(token string) detail {
		result := decodeTEST022Data[struct{ Details []detail }](t, f.require(t, token, "GET", path, nil, 200))
		if len(result.Details) != 1 {
			t.Fatalf("expected one detail: %+v", result)
		}
		return result.Details[0]
	}
	for _, token := range []string{"", f.editor} {
		data := read(token)
		entry, err := selectModContentEntryType(data.SchemaDefinition.EntryTypes, "loot_table", "", false, true)
		if err != nil || len(entry.disabledFieldCodes()) != 2 || data.Definition["category"] != nil || data.Definition["customLabel"] != nil || data.Definition["path"] != "edited" {
			t.Fatalf("visible detail=%v schema error=%v", data.Definition, err)
		}
	}
	// Persisted fields retain their IDs and storage signatures even when hidden.
	group := a.group(t)
	fields := group["fields"].([]any)
	category := fields[0].(map[string]any)
	category["enabled"] = "false"
	a.save(t, f, 422)
	category["enabled"] = false
	category["code"] = "other"
	a.save(t, f, 409)
	category["code"], category["type"] = "category", "number"
	a.save(t, f, 409)
	category["type"] = "text"
	group["fields"] = fields[1:]
	a.save(t, f, 409)
	group["fields"] = fields[:len(fields)-1]
	a.save(t, f, 409)
	// A draft-only field may be removed before saving the next document.
	draft := append(fields, map[string]any{"code": "draft"})
	group["fields"] = draft[:len(draft)-1]
	a.setEnabled(t, f, true)
	if data := read("").Definition; data["category"] != "original" || data["customLabel"] != "saved" {
		t.Fatalf("re-enabled values=%v", data)
	}
}

func TestModContentFieldDisableCustomTemplateLayoutIntegration(t *testing.T) {
	f := newTEST013Fixture(t)
	const base = "/api/v1/mods/test013-mod"
	version := f.version(t, f.editor, "test013-mod", "layout")
	field := modContentEntryTypeField{Code: "display", Type: "json", Names: map[string]string{"en-US": "Display"}, Paths: [][]string{{"display"}}}
	edit := modContentTemplateEdit{Code: "custom_advancement", DefaultLocale: "en-US", DefaultDisplayMode: "compact",
		Definition:    testModContentTemplateWithField([]string{"minecraft.advancement"}, field),
		Localizations: []catalogLocalizationEdit{{Locale: "en-US", Name: "Custom advancements"}}}
	template := f.submit(t, f.editor, "POST", base+"/content-templates", edit, 201)
	f.review(t, template, f.editor, "approved")
	section := f.section(t, version.PublicID, template.PublicID)
	resource := f.resource(t, version.PublicID, section.PublicID, "test013:custom_advancement", "minecraft.advancement", "default",
		map[string]any{"display": map[string]any{"x": 4, "y": 7}})
	f.review(t, resource, f.editor, "approved")
	for _, enabled := range []bool{false, true} {
		field.Enabled = &enabled
		edit.Definition = testModContentTemplateWithField([]string{"minecraft.advancement"}, field)
		edit.BaseRevisionID = &template.RevisionID
		template = f.submit(t, f.editor, "PUT", base+"/content-templates/"+template.PublicID, edit, 200)
		f.review(t, template, f.editor, "approved")
		data := decodeTEST022Data[struct{ Details []modContentResourceEdit }](t, f.require(t, "", "GET", base+"/content-resources/"+resource.PublicID, nil, 200))
		if len(data.Details) != 1 || (data.Details[0].Definition["display"] != nil) != enabled {
			t.Fatalf("custom field enabled=%t details=%+v", enabled, data.Details)
		}
		if !enabled {
			patch := modContentLayoutPatch{VersionPublicID: version.PublicID, RootSectionPublicID: section.PublicID,
				DisplayMode: "compact", BaseRevisionID: &resource.RevisionID, Resources: []modContentLayoutResourceEdit{{
					ResourcePublicID: resource.PublicID, SectionPublicID: section.PublicID,
					Advancement: &modContentAdvancementLayoutEdit{GroupID: "advancement:custom", X: 10, Y: 20},
				}}}
			layout := f.submit(t, f.editor, "PATCH", base+"/content-sections/"+section.PublicID+"/layout", patch, 200)
			f.review(t, layout, f.editor, "approved")
		}
	}
	_, stored := test013DetailRevision(t, f, resource.PublicID, version.PublicID)
	display, _ := stored["display"].(map[string]any)
	if display["x"] != float64(4) || display["y"] != float64(7) || stored["layoutGroupId"] != "advancement:custom" {
		t.Fatalf("layout did not preserve disabled display independently of group: %v", stored)
	}
}

func TestModContentFieldDisableImportIntegration(t *testing.T) {
	f := newTEST013Fixture(t)
	a := addCustomLootField(t, f)
	tx, err := f.db.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(f.ctx)
	revision, version := createRealKeyMappingImportFacts(t, f.ctx, tx)
	if _, err = tx.Exec(f.ctx, `update mods set submitted_by=$1 where id=(select mod_id from mod_content_versions where id=$2)`, f.userIDs[f.editor], version); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(f.ctx); err != nil {
		t.Fatal(err)
	}
	// Exercise JSON extraction, snapshot persistence and overwrite publication.
	importLoot := func(id, label string) {
		t.Helper()
		tx, err := f.db.Begin(f.ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(f.ctx)
		batch := newModExportWriteBatch()
		raw := []byte(`{"loot_tables":[{"id":"minecraft:chests/` + id + `","type":"minecraft:chest","extra":{"label":"` + label + `"}}]}`)
		if err = queueExportDocumentEntries(batch, nil, map[string]string{"minecraft": revision}, "worldgen/loot_tables.json", raw); err != nil {
			t.Fatal(err)
		}
		if err = batch.flush(f.ctx, tx); err != nil {
			t.Fatal(err)
		}
		if err = syncImportedResourcesToContentVersionTx(f.ctx, tx, []string{revision}, version, true, 0); err != nil {
			t.Fatal(err)
		}
		if err = tx.Commit(f.ctx); err != nil {
			t.Fatal(err)
		}
	}
	check := func(id, snapshotLabel, detailLabel string) {
		t.Helper()
		var snapshot, detail map[string]any
		if err := f.db.QueryRow(f.ctx, `select s.data,d.definition from resource_import_snapshots s
			join mod_resource_version_details d using(resource_id) join game_resources g on g.entity_id=s.resource_id
			where s.revision_id=$1 and d.version_id=$2 and g.canonical_id=$3`, revision, version, "minecraft:chests/"+id).Scan(&snapshot, &detail); err != nil {
			t.Fatal(err)
		}
		checkData := func(data map[string]any, label string) {
			t.Helper()
			_, category := data["category"]
			_, custom := data["customLabel"]
			if data["tableType"] != "minecraft:chest" || (label == "" && (category || custom)) ||
				(label != "" && (data["category"] != "chests" || data["customLabel"] != label)) {
				t.Fatalf("%s import: snapshot=%v detail=%v want label %q", id, snapshot, detail, label)
			}
		}
		checkData(snapshot, snapshotLabel)
		checkData(detail, detailLabel)
	}
	base := "/api/v1/export-revisions/" + revision
	readList := func(endpoint string, enabled bool) {
		t.Helper()
		type entry struct {
			ID   string
			Data map[string]any
		}
		result := decodeTEST022Data[struct{ Items []entry }](t, f.require(t, "", "GET", base+endpoint, nil, 200))
		for _, row := range result.Items {
			if row.ID != "minecraft:chests/existing" {
				continue
			}
			_, category := row.Data["category"]
			_, custom := row.Data["customLabel"]
			if category != enabled || custom != enabled || row.Data["tableType"] != "minecraft:chest" {
				t.Fatalf("%s enabled=%t data=%v", endpoint, enabled, row.Data)
			}
			return
		}
		t.Fatalf("missing existing entry at %s", endpoint)
	}
	const documents = "/document-entries?kind=loot_tables"
	importLoot("existing", "original")
	check("existing", "original", "original")
	readList(documents, true)
	// Model an incoming change staged before disable but published afterwards.
	if _, err := f.db.Exec(f.ctx, `update resource_import_snapshots set data=data||'{"customLabel":"staged"}'::jsonb where revision_id=$1`, revision); err != nil {
		t.Fatal(err)
	}
	a = a.setEnabled(t, f, false)
	for _, endpoint := range []string{documents, "/registries/loot_tables", "/registry-entries?registries=loot_tables"} {
		readList(endpoint, false)
	}
	detail := decodeTEST022Data[modExportEntryDetailResponse](t, f.require(t, "", "GET",
		base+"/entry-detail?registry=loot_tables&objectId=minecraft:chests/existing", nil, 200))
	if detail.Data["category"] != nil || detail.Data["customLabel"] != nil || detail.Data["tableType"] != "minecraft:chest" {
		t.Fatalf("import detail did not filter disabled fields: %v", detail.Data)
	}
	importLoot("fresh", "hidden")
	check("fresh", "", "")
	check("existing", "staged", "original")
	a.setEnabled(t, f, true)
	readList(documents, true)
	importLoot("fresh", "restored")
	check("fresh", "restored", "restored")
}
