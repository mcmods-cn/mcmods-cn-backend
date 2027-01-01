package httpapi

import (
	"bytes"
	"github.com/alicebob/miniredis/v2"
	"image"
	"image/color"
	"image/png"
	"mcmods-cn-backend/internal/antiabuse"
	"mcmods-cn-backend/internal/config"
	"mcmods-cn-backend/internal/querycache"
	"net/http"
	"strings"
	"testing"
)

func TestWave1LayoutAndHierarchy(t *testing.T) {
	f := newTEST013Fixture(t)
	version := f.version(t, f.editor, "test013-mod", "layout")
	sec := f.section(t, version.PublicID, f.builtin(t, "item_block"))
	grantTEST044Permissions(t, f.ctx, f.db, f.userIDs[f.editor], "project.no-review."+f.modCode)
	f.execProject(t, `update users set created_at=now()-interval '30 days',email_verified=true where id=$1`, f.userIDs[f.editor])
	redis := miniredis.RunT(t)
	cache := querycache.New(config.RedisConfig{Enabled: true, Addr: redis.Addr(), Prefix: "layout", Namespace: "wave1"})
	t.Cleanup(func() { _ = cache.Close() })
	server := f.origin.Config.Handler.(*Server)
	server.antiAbuse = antiabuse.New(f.ctx, config.AntiAbuseConfig{Enabled: true, IPHashSecret: strings.Repeat("1", 40), ChallengeProvider: "disabled"}, f.db, cache)
	path := "/api/v1/mods/test013-mod/content-sections/" + sec.PublicID
	type node struct {
		PublicID, ParentID, ParentPublicID, PublishedRevisionID, DisplayMode string
		Depth, LayoutGeneration                                              int64
	}
	type page struct {
		Section    node
		Categories []node
		Items      []node
	}
	get := func(url string) page { return decodeTEST022Data[page](t, f.require(t, f.editor, "GET", url, nil, 200)) }
	for _, mode := range []string{"large", "compact"} {
		m := get(path + "/layout").Section
		if m.DisplayMode == mode || m.Depth != 0 {
			t.Fatal(m)
		}
		p := modContentLayoutPatch{VersionPublicID: version.PublicID, RootSectionPublicID: sec.PublicID, BaseRevisionID: &m.PublishedRevisionID, Generation: &m.LayoutGeneration, DisplayMode: mode, Reason: "Change section display mode"}
		result := decodeTEST022Data[modContentMutationResult](t, f.require(t, f.editor, "PATCH", path+"/layout", p, 200))
		if result.ReviewStatus != "approved" || get(path+"/layout").Section.DisplayMode != mode {
			t.Fatalf("failed switch to %s: %v", mode, result.ReviewStatus)
		}
	}
	var child string
	if err := f.db.QueryRow(f.ctx, `insert into mod_content_sections(mod_id,version_id,template_id,parent_id,default_locale,display_mode,ordinal)
 select mod_id,version_id,template_id,id,'en-US','compact',42 from mod_content_sections where public_id=$1 returning public_id`, sec.PublicID).Scan(&child); err != nil {
		t.Fatal(err)
	}
	f.execProject(t, `insert into mod_content_sections(mod_id,version_id,template_id,parent_id,default_locale,display_mode,ordinal)
 select mod_id,version_id,template_id,id,'en-US','compact',43 from mod_content_sections where public_id=$1`, child)
	for _, nodes := range [][]node{get(path + "/layout").Categories, get(path + "/resources").Categories, get("/api/v1/mods/test013-mod/content-sections").Items} {
		seen := map[int64]bool{}
		for _, n := range nodes {
			if n.PublicID == child || n.ParentID == child {
				if n.ParentPublicID != n.ParentID || n.PublicID == child && (n.Depth != 1 || n.ParentID != sec.PublicID) || n.ParentID == child && n.Depth != 2 {
					t.Fatal(n)
				}
				seen[n.Depth] = true
			}
		}
		if len(seen) != 2 {
			t.Fatal(nodes)
		}
	}
}

func TestWave1SettingsAndRelayBoundaries(t *testing.T) {
	if layoutSettingsOnly([]byte(`{"displayMode":"large","categoryChanges":[{"localizations":[{"name":"spam"}]}]}`)) {
		t.Fatal("category prose exempt")
	}
	for _, body := range []string{"short", "longer", "wr0ng"} {
		if copyUploadRelay(&bytes.Buffer{}, strings.NewReader(body), 5, sha256Hex([]byte("valid"))) == nil {
			t.Fatal("accepted wrong body")
		}
	}
	if validBlueprintRelayTarget("x.zip", "", "", true, 2) || validBlueprintRelayTarget("x.nbt", "", "blueprint", true, maxBlueprintSourceBytes+1) {
		t.Fatal("invalid target")
	}
}

func TestWave1BlueprintAndCoverRelay(t *testing.T) {
	f := newTEST037Fixture(t)
	raw, _, err := encodeBlueprint(test036Document(), "nbt")
	if err != nil {
		t.Fatal(err)
	}
	upload := func(name, mime, source string, raw []byte) map[string]any {
		const base = "/api/v1/users/me/oss/uploads/"
		ticket := decodeTEST022Data[test037Ticket](t, f.require(t, f.editor, "POST", base+"presign", map[string]any{"originalName": name, "source": source, "contentType": mime, "category": "test037", "sizeBytes": len(raw), "sha256": sha256Hex(raw), "uploadTransport": "relay"}, 200))
		if ticket.Method != "PUT" || ticket.URL != "/api/v1/blueprints/uploads/content" || ticket.Headers["X-Upload-Ticket"] == "" {
			t.Fatal("unexpected relay contract")
		}
		put := func(token string, body []byte, want int) {
			req, err := http.NewRequestWithContext(f.ctx, "PUT", f.origin.URL+ticket.URL, bytes.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			for k, v := range ticket.Headers {
				req.Header.Set(k, v)
			}
			req.Header.Set("Authorization", "Bearer "+token)
			resp, err := f.origin.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != want {
				t.Fatalf("relay response %d want %d", resp.StatusCode, want)
			}
		}
		put(f.otherEditor, raw, 404)
		put(f.editor, raw[1:], 422)
		put(f.editor, make([]byte, len(raw)), 422)
		put(f.editor, raw, 204)
		if strings.HasPrefix(source, "blueprint_cover:") {
			auditOSSInstallTransparentCoverConversion(t, f, ticket)
		}
		receipt := decodeTEST022Data[map[string]any](t, f.require(t, f.editor, "POST", base+"complete", ticket.completion(), 201))
		put(f.editor, raw, 404)
		return receipt
	}
	original := upload("relay.nbt", "application/octet-stream", "blueprint", raw)
	id, _ := original["blueprintId"].(string)
	if !validCatalogPublicID(id) {
		t.Fatal("missing draft")
	}
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	img.SetRGBA(1, 1, color.RGBA{A: 255})
	var b bytes.Buffer
	if err = png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	cover := upload("cover.png", "image/png", "blueprint_cover:"+id, b.Bytes())
	lock := "/api/v1/review-locks/blueprint/" + id
	f.require(t, f.editor, http.MethodGet, lock, nil, http.StatusOK)
	f.require(t, f.otherEditor, http.MethodGet, lock, nil, http.StatusForbidden)
	var count int
	if err = f.db.QueryRow(f.ctx, `select count(*) from oss_upload_byte_bindings b join oss_files f on f.id=b.file_id where b.status='committed' and f.public_id in ($1,$2)`, original["id"], cover["id"]).Scan(&count); err != nil || count != 2 || cover["blueprintId"] != id {
		t.Fatalf("bindings %d err=%v", count, err)
	}
}
