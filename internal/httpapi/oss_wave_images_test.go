package httpapi

import (
	"context"
	"strconv"
	"testing"
)

func TestEditorIconSourceContract(t *testing.T) {
	for _, n := range []int{32, 128} {
		src := "mod_resource:create:minecraft.item:icon_" + strconv.Itoa(n)
		p, ok := parseModResourceUploadSource(src)
		if !ok || p.edge != n || validateModResourceImageSpec(testTransparentPNG(t, n), "image/png", src) != nil || validateModResourceImageSpec(testTransparentPNG(t, 160-n), "image/png", src) == nil {
			t.Fatal(src)
		}
	}
	for _, s := range []string{"mod_resource:create:item:iconX32", "mod_resource:create:item:icon_32:render", "mod_resource:create::icon_128", "mod_resource:create:item:icon_64"} {
		if _, ok := parseModResourceUploadSource(s); ok {
			t.Fatal(s)
		}
	}
}
func TestEditorIconUploadAndSaveIntegration(t *testing.T) {
	f := newAuditFixGRFixture(t)
	actor := f.userIDs[f.editor]
	prefix := "mod_resource:audit-gr-" + f.modCode + ":minecraft.item:"
	var ids []*int64
	var files []string
	for _, n := range []int{32, 128} {
		v := "icon_" + strconv.Itoa(n)
		data := testTransparentPNG(t, n)
		f.require(t, f.otherEditor, "POST", "/api/v1/users/me/oss/uploads/presign", auditOSS001PresignBody(data, prefix+v), 403)
		_, file := auditOSS001Upload(t, f, f.editor, prefix+v, data)
		id, err := resolveModContentImageFileID(f.ctx, f.db, &file, actor, 0, f.versionID, false, "minecraft.item", v)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
		files = append(files, file)
		if _, err = resolveModContentImageFileID(f.ctx, f.db, &file, actor, 0, f.versionID, false, "minecraft.block", v); err == nil {
			t.Fatal("wrong resource kind")
		}
		if _, err = resolveModContentImageFileID(f.ctx, f.db, &file, f.userIDs[f.otherEditor], 0, f.versionID, false, "minecraft.item", v); err == nil {
			t.Fatal("wrong uploader")
		}
		if _, err = resolveModContentImageFileID(f.ctx, f.db, &file, actor, 0, f.versionID, false, "minecraft.item", "icon_"+strconv.Itoa(160-n)); err == nil {
			t.Fatal("slot mismatch")
		}
	}
	// Bind both completed receipts via the same editor HTTP contract used by the web form.
	grantTEST044Permissions(t, f.ctx, f.db, actor, "project.no-review."+f.modCode)
	create := func(path string, body any) string {
		t.Helper()
		result := decodeTEST022Data[modContentMutationResult](t, f.require(t, f.editor, "POST", "/api/v1/mods/audit-gr-"+f.modCode+"/"+path, body, 201))
		if result.PublicID == "" || result.ReviewStatus != "approved" {
			t.Fatalf("%s was not published: %+v", path, result)
		}
		return result.PublicID
	}
	localization := func(name string) []catalogLocalizationEdit {
		return []catalogLocalizationEdit{{Locale: "en-US", Name: name}}
	}
	template := create("content-templates", modContentTemplateEdit{Code: "icons", DefaultLocale: "en-US", DefaultDisplayMode: "compact", Definition: templateSchemaGuardMap(false, "number", false), Localizations: localization("Machine icons"), Reason: "Define power and machine icons"})
	section := create("content-sections", modContentSectionEdit{VersionPublicID: f.versionPublic, TemplatePublicID: template, DefaultLocale: "en-US", DisplayMode: "compact", Localizations: localization("Machines"), Reason: "Organize machine resources"})
	resource := create("content-resources", modContentResourceEdit{
		VersionPublicID: f.versionPublic, SectionPublicID: &section, CanonicalID: "example:test", KindCode: "minecraft.item", EntryTypeCode: "machine",
		DefaultLocale: "en-US", Definition: map[string]any{"power": 1}, Localizations: localization("Machine"), Reason: "Bind the two uploaded machine icons",
		IconSmallFilePublicID: &files[0], IconFilePublicID: &files[1],
	})
	var a, b int64
	err := f.db.QueryRow(f.ctx, `select d.icon_small_file_id,d.icon_file_id from mod_resource_version_details d
 join catalog_entities entity on entity.id=d.resource_id
 where entity.public_id=$1 and d.version_id=$2 and d.status='active'`, resource, f.versionID).Scan(&a, &b)
	if err != nil || a != *ids[0] || b != *ids[1] {
		t.Fatalf("persisted icon slots = (%d, %d), want (%d, %d): %v", a, b, *ids[0], *ids[1], err)
	}
}

// Pending completion must not hand out a URL. Verify the original byte,
// location and private GET invariants with an independently authorized read.
func inspectPendingReceipt(t *testing.T, f test037Fixture, file map[string]any) string {
	t.Helper()
	if file["scanStatus"] != "pending" || file["accessUrl"] != nil || file["url"] != nil || file["storageUrl"] != nil {
		t.Fatal("pending receipt disclosed access or unexpected scan state", file)
	}
	access, err := f.server.resolveOSSObjectAccessWithConfig(context.Background(), f.cfg, file["objectKey"].(string), ossObjectAccessOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return access.URL
}

func TestWaveRenderReadBudgetIntegration(t *testing.T) {
	f := newAuditFixGRFixture(t)
	raw := testTransparentPNG(t, 96)
	before := f.server.ossWrites.snapshot()
	_, file := auditOSS001UploadTransport(t, f, f.editor, "mod_resource:audit-gr-"+f.modCode+":minecraft.item:render", raw)
	read := f.server.ossWrites.snapshot().ReadBytes[0] - before.ReadBytes[0]
	t.Logf("render source=%d verified_read_bytes=%d", len(raw), read)
	if file.ScanStatus != "clean" || file.StoredSHA256 != sha256Hex(raw) || read != 2*uint64(len(raw)) {
		t.Fatalf("plain render should read input and verified sealed bytes exactly once each: %d bytes read, image size %d", read, len(raw))
	}
}
