package httpapi

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestWave06SummaryPreservesSyntax(t *testing.T) {
	for input, want := range map[string]string{
		"### **mod_core** [1.20,1.21) #42 >=2.0 ~1.5":           "mod_core [1.20,1.21) #42 >=2.0 ~1.5",
		"`a_b[0] * (n > 3)` [文档](https://example.com/path_(1))": "a_b[0] * (n > 3) 文档",
		"```java\nList<Item> item_id;\n```":                     "List<Item> item_id;",
	} {
		if got := plainCommentSummary(input, 200); got != want {
			t.Errorf("%q => %q want %q", input, got, want)
		}
	}
}

func TestWave06BoundedEnvelopesAndVanishedReplyBatch(t *testing.T) {
	now := time.Now().UTC()
	scanned := commentThreadPageRow{id: 85, createdAt: now}
	payload, err := marshalBoundedCommentThreadResponse(commentThreadPageResponse{scanned: &scanned}, 0, nil, true, "x")
	if err != nil {
		t.Fatal(err)
	}
	var page struct{ Data commentThreadPageResponse }
	if err = json.Unmarshal(payload, &page); err != nil {
		t.Fatal(err)
	}
	cursor, err := decodeCommentReplyPageCursor(page.Data.NextCursor, "x")
	if err != nil || cursor.ID != 85 || len(page.Data.Items) != 0 {
		t.Fatalf("cursor=%v err=%v", cursor, err)
	}
	tooBig := strings.Repeat("<", maxCommentThreadResponseBytes)
	if _, err = marshalBoundedCommentThreadResponse(commentThreadPageResponse{Items: []commentResponse{{Body: tooBig}}}, 0, nil, false, "x"); !errors.Is(err, errCommentThreadResponseBudget) {
		t.Fatalf("oversize focus=%v", err)
	}
	items := []modContentLayoutQueryItem{{Label: strings.Repeat("界", 100)}, {Label: tooBig}}
	data := map[string]any{"id": "layout"}
	raw, n, err := encodeBudgetedModContentLayoutPage(data, items, false, 1024)
	if err != nil || n != 1 || len(raw) > 1024 || data["hasMore"] != true || data["nextCursor"] == "" {
		t.Fatalf("layout prefix n=%d err=%v", n, err)
	}
	if _, _, err = encodeBudgetedModContentLayoutPage(map[string]any{}, items[1:], false, 1024); err == nil {
		t.Fatal("oversized first item was silently dropped")
	}
}

func TestWave06CursorSQLDomains(t *testing.T) {
	c := commentRootPageCursor{Version: commentPageCursorVersion, Scope: "s", ID: 1, CreatedAt: time.Now(), Sort: "hot"}
	for _, v := range []string{"-1", "NaN", "10000000000", "1.1234567", "1e4", "9999999999.999999"} {
		c.HotScore = v
		_, err := decodeCommentRootPageCursor(encodeCommentRootPageCursor(c), "s", "hot")
		if (err == nil) != (v == "9999999999.999999") {
			t.Fatalf("hot %q err=%v", v, err)
		}
	}
	c.Sort = "replies"
	c.DescendantCount = 1 << 31
	if _, err := decodeCommentRootPageCursor(encodeCommentRootPageCursor(c), "s", "replies"); err == nil {
		t.Fatal("accepted reply count beyond int4")
	}
}

func TestWave06ExportEnvironmentsAndDependencyIdentity(t *testing.T) {
	for environment, want := range map[string]string{"clientOnly": "required/unsupported", "serverOnly": "unsupported/required", "clientOptional": "optional/required", "serverOptional": "required/optional", "bothRequired": "required/required"} {
		var item favoriteModpackExportItem
		populateFavoriteExportFile(&item, providerProjectFile{}, favoriteModpackExportRequest{}, environment)
		if got := item.EnvironmentClient + "/" + item.EnvironmentServer; got != want {
			t.Errorf("%s = %s", environment, got)
		}
	}
	item := favoriteModpackExportItem{DependencySources: []favoriteDependencySource{{ID: "a00000001", Name: "Same"}, {ID: "b00000001", Name: "Same"}}}
	item.labelDependencies()
	if len(item.DependencyOf) != 2 || item.DependencyOf[0] == item.DependencyOf[1] {
		t.Fatalf("ambiguous sources %+v", item)
	}
}

func TestWave06ReportKeysAndReactionShortcut(t *testing.T) {
	for _, tc := range []struct{ body, header, want string }{{"", "header", "header"}, {"body", "", "body"}, {"same", "same", "same"}, {"a", "b", ""}, {"", "", ""}, {"", "two words", ""}} {
		r := httptest.NewRequest(http.MethodPost, "/", nil)
		if tc.header != "" {
			r.Header.Set("Idempotency-Key", tc.header)
		}
		w := httptest.NewRecorder()
		key, ok := requiredRequestKey(w, r, tc.body)
		if key != tc.want || ok != (tc.want != "") || !ok && w.Code != 400 {
			t.Fatalf("key case=%+v key=%q ok=%t code=%d", tc, key, ok, w.Code)
		}
	}
	if (createCommentRequest{ParentID: "a00000001", Body: "CY", AttachmentFileIDs: []string{"a00000002"}}).watchOnly() {
		t.Fatal("CY consumed an attachment draft")
	}
}
