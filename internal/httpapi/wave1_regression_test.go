package httpapi

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestWave1VerifiedExportLimits(t *testing.T) {
	for _, size := range []int{1024, exportRAMThreshold, exportRAMThreshold + 1} {
		payload := bytes.Repeat([]byte{0x42}, size)
		for _, change := range []string{"ok", "truncated", "extra", "wrongDigest", "oversize", "revoked"} {
			buf := payload
			n := int64(size)
			want := 502
			digest := sha256Hex(payload)
			switch change {
			case "ok":
				want = 200
			case "truncated":
				buf = payload[:size-1]
			case "extra":
				buf = append(bytes.Clone(payload), 0)
			case "wrongDigest":
				digest = sha256Hex(nil)
			case "oversize":
				n = maxExportResponseBytes + 1
				want = 413
			case "revoked":
				want = 403
			}
			w := httptest.NewRecorder()
			r := httptest.NewRequest("GET", "/", nil)
			(&Server{}).serveVerifiedExport(w, r, io.NopCloser(bytes.NewReader(buf)), "image/png", n, digest, func() bool {
				if change == "revoked" {
					w.WriteHeader(403)
					return false
				}
				return true
			})
			if w.Code != want || w.Header().Get("Location") != "" || (want == 200) != bytes.Equal(w.Body.Bytes(), payload) || (want == 200) != (w.Header().Get("Cache-Control") == exportImmutableCache) {
				t.Fatalf("%d %s status %d", size, change, w.Code)
			}
		}
	}
}

func TestWave1Worker1211Projections(t *testing.T) {
	for _, tc := range []struct {
		name  string
		rule  *exportJSONRule
		raw   string
		valid bool
	}{
		{"icon", exportDisplayJSONRule(), `{"icon":{"id":"minecraft:book","count":1,"components":"{custom_data:{discard:1}}"}}`, true},
		{"badIcon", exportDisplayJSONRule(), `{"icon":{"components":"untyped"}}`, false},
		{"badType", exportDisplayJSONRule(), `{"icon":{"components":{"raw":true}}}`, false},
		{"loot", exportLootJSONRule(), `[{"conditions":[{"predicate":{"predicates":{"minecraft:enchantments":[{"enchantments":"#minecraft:axes","levels":{"min":1}}]},"equipment":{"mainhand":{"predicates":{"minecraft:enchantments":[]}}},"block":{"blocks":"minecraft:stone"},"biomes":["minecraft:plains"],"type_specific":{"is_captain":false}},"ability":"pickaxe_dig","enchanted_chance":{"type":"minecraft:linear","base":0.1,"per_level_above_first":0.2},"unenchanted_chance":0.1}],"functions":[{"include":["minecraft:stone"],"components":{"potion_contents":"minecraft:water"},"options":"#minecraft:axes"}]}]`, true},
		{"enchantList", exportLootJSONRule(), `[{"functions":[{"function":"minecraft:enchant_randomly","options":["minecraft:fortune"]}]}]`, true},
		{"enchantID", exportLootJSONRule(), `[{"functions":[{"function":"minecraft:enchant_randomly","options":"minecraft:fortune"}]}]`, true},
		{"instrumentID", exportLootJSONRule(), `[{"functions":[{"function":"minecraft:set_instrument","options":"minecraft:regular_goat_horns"}]}]`, false},
		{"untypedLoot", exportLootJSONRule(), `[{"functions":[{"components":{"private_data":"discard"}}]}]`, false},
		{"placement", newNaturalGenerationRules().placement, `{"modifiers":[{"positions":[[1,-1,3]],"count":{"mean":1,"deviation":0.5,"source":{"min_inclusive":2,"max_inclusive":5}},"retro_gen":true,"tag":"example:ores","ore_type":{"type":"tin","index":1}}]}`, true},
		{"shortTriple", newNaturalGenerationRules().placement, `{"modifiers":[{"positions":[[1,2]]}]}`, false},
		{"fractionalPosition", newNaturalGenerationRules().placement, `{"modifiers":[{"positions":[[1,2,0.5]]}]}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var v any
			if err := json.Unmarshal([]byte(tc.raw), &v); err != nil {
				t.Fatal(err)
			}
			got, err := tc.rule.project(v)
			if (err == nil) != tc.valid {
				t.Fatalf("unexpected projection result: %v", err)
			}
			if tc.name == "icon" {
				out, _ := json.Marshal(got)
				if bytes.Contains(out, []byte("components")) || bytes.Contains(out, []byte("discard")) || !bytes.Contains(out, []byte("minecraft:book")) {
					t.Fatal("icon did not retain only public stack facts")
				}
			}
		})
	}
	if modExportHeartbeatLockWait+2*modExportHeartbeatInterval >= modExportStaleAfter {
		t.Fatal("heartbeat can overrun the worker lease")
	}
}

func TestWave1SSEHeartbeatAndHeaders(t *testing.T) {
	w := httptest.NewRecorder()
	setStreamHeaders(w)
	for k, v := range map[string]string{"Content-Type": "text/event-stream; charset=utf-8", "Cache-Control": "no-cache, no-transform", "Connection": "keep-alive", "X-Accel-Buffering": "no"} {
		if w.Header().Get(k) != v {
			t.Errorf("missing SSE %s", k)
		}
	}
	now := time.Unix(100, 1000)
	for jitter := int64(0); jitter < 10; jitter++ {
		slot := initialStreamHeartbeatSlot(now, jitter)
		first := nextStreamHeartbeat(now, slot)
		if first > 20*time.Second || first < 10*time.Second || nextStreamHeartbeat(now.Add(first), slot) != 20*time.Second {
			t.Fatal("heartbeat gap")
		}
	}
}

func TestWave1LegacySections(t *testing.T) {
	for _, code := range strings.Fields("item_block fluid entity advancement biome chemical dimension key_mapping enchantment game_setting command element natural_generation world_structure loot_table multiblock skill mob_effect") {
		m := contentSectionMeta{Builtin: true, TemplateCode: code, Localizations: json.RawMessage(`[{"locale":"en-US","name":"` + strings.ReplaceAll(code, "_", " ") + `"}]`)}
		raw, name := m.resolvedNames([]string{"zh-CN"})
		var rows []map[string]any
		if json.Unmarshal(raw, &rows) != nil || len(rows) != 8 || name == "" {
			t.Fatalf("incomplete titles for %s", code)
		}
	}
	m := contentSectionMeta{Builtin: true, TemplateCode: "item_block", Localizations: json.RawMessage(`[{"locale":"zh-CN","name":"Item Block"},{"locale":"fr-FR","name":"Ma sélection"}]`)}
	if m.response(0, "zh-CN")["displayName"] != "物品与方块" || m.response(0, "fr-FR")["displayName"] != "Ma sélection" {
		t.Fatal("incorrect legacy or custom title")
	}
	m.ParentID = "custom"
	if m.response(0, "zh-CN")["displayName"] != "Item Block" {
		t.Fatal("overwrote a child title")
	}
}

func TestWave1S3ExportReader(t *testing.T) {
	var redirected bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.RawQuery != "" || r.Header.Get("Authorization") == "" {
			t.Error("invalid object request")
		}
		switch r.URL.Path {
		case "/test-exports/preview.png":
			io.WriteString(w, "preview")
		case "/test-exports/moved.png":
			http.Redirect(w, r, "/target", 307)
		default:
			redirected = true
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	cfg := ossConfigPayload{Enabled: true, Endpoint: server.URL, environment: "test", Region: "us-east-1", Bucket: "test-exports", AccessKeyID: randomCatalogPublicID(), AccessKeySecret: randomCatalogPublicID()}
	body, err := openExportObject(t.Context(), cfg, "preview.png", "s3-path")
	if err != nil {
		t.Fatal("local S3 read failed")
	}
	raw, err := io.ReadAll(body)
	body.Close()
	if err != nil || string(raw) != "preview" {
		t.Fatal("incorrect response")
	}
	for _, k := range []string{"moved.png", "../other.png"} {
		if _, err = openExportObject(t.Context(), cfg, k, "s3-path"); err == nil {
			t.Fatal("accepted redirect or traversal")
		}
	}
	if redirected {
		t.Fatal("followed storage redirect")
	}
}
