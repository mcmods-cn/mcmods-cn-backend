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
	tx, err := f.db.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(f.ctx)
	var rid int64
	if err = tx.QueryRow(f.ctx, `insert into catalog_entities(identity_key,public_id,entity_type,status) values('resource:example:test',$1,'resource','active') returning id`, randomCatalogPublicID()).Scan(&rid); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(f.ctx, `insert into game_resources(entity_id,kind_code,canonical_id,namespace,resource_path,owner_mod_id,resolved) values($1,'minecraft.item','example:test','example','test',$2,true)`, rid, f.modID); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(f.ctx, `insert into mod_resource_bindings(resource_id,mod_id) values($1,$2)`, rid, f.modID); err != nil {
		t.Fatal(err)
	}
	if err = reserveModContentResourceDetailWithSubtypeTx(f.ctx, tx, rid, f.versionID, f.modID, "item", "zh-CN", []byte("{}"), ids[0], ids[1], nil, actor); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(f.ctx); err != nil {
		t.Fatal(err)
	}
	var a, b int64
	if err = f.db.QueryRow(f.ctx, `select icon_small_file_id,icon_file_id from mod_resource_version_details where resource_id=$1 and version_id=$2`, rid, f.versionID).Scan(&a, &b); err != nil || a != *ids[0] || b != *ids[1] {
		t.Fatal("reopen", err)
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
	if file.ScanStatus != "clean" || file.StoredSHA256 != sha256Hex(raw) || read != 2*uint64(len(raw)) {
		t.Fatalf("plain render should read input and verified sealed bytes exactly once each: %d bytes read, image size %d", read, len(raw))
	}
}
