package httpapi

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestWave05SiteEditingAndBoundedLists(t *testing.T) {
	f := newTEST013Fixture(t)
	grantTEST044Permissions(t, f.ctx, f.db, f.userIDs[f.editor], "site_affairs.about.manage", "site_affairs.changelog.manage", "admin.config.write", "admin.config.read")
	markdown := "/api/v1/admin/config/markdown"
	for _, invalid := range []any{nil, map[string]any{}, map[string]any{"emoji": nil}, map[string]any{"bogus": true}} {
		f.require(t, f.editor, "PUT", markdown, invalid, 400)
	}
	f.require(t, f.editor, "PUT", markdown, map[string]bool{"emoji": false}, 200)
	after := decodeTEST022Data[markdownConfigPayload](t, f.require(t, f.editor, "PUT", markdown, map[string]any{"tabSize": 4}, 200))
	if after.Emoji || !after.Core || !after.Footnotes || after.TabSize != 4 {
		t.Fatalf("lost fields: %+v", after)
	}
	about := "/api/v1/admin/site-affairs/about/en-US"
	tooLong := f.require(t, f.editor, "PUT", about, map[string]any{"title": "valid", "bodyMarkdown": strings.Repeat("网", 66667), "baseRevision": 0}, 400)
	if !bytes.Contains(tooLong, []byte("SITE_BODY_TOO_LONG")) || !bytes.Contains(tooLong, []byte("200001")) {
		t.Fatal(string(tooLong))
	}
	route := "/api/v1/admin/site-affairs/changelogs"
	public := "/api/v1/site-affairs/changelogs"
	payload := map[string]any{"changeDate": "2099-01-01", "locale": "en-US", "title": "Public", "bodyMarkdown": strings.Repeat("a", 199999)}
	type receipt struct {
		ID, Status, TranslationStatus, UpdatedAt string
		Revision, PublishedRevision              int64
	}
	first := decodeTEST022Data[receipt](t, f.require(t, f.editor, "POST", route, payload, 201))
	if first.ID == "" || first.UpdatedAt == "" || first.Status != "draft" || first.TranslationStatus != "draft" || first.Revision != 1 || first.PublishedRevision != 0 {
		t.Fatalf("new draft %+v", first)
	}
	detail := route + "/" + first.ID
	f.require(t, "", "GET", public+"/"+first.ID, nil, 404)
	payload["baseRevision"] = first.Revision
	payload["publish"] = true
	published := decodeTEST022Data[receipt](t, f.require(t, f.editor, "PUT", detail, payload, 200))
	if published.Status != "published" || published.PublishedRevision != 2 {
		t.Fatalf("publish %+v", published)
	}
	payload["baseRevision"] = published.Revision
	payload["title"] = "English work"
	payload["publish"] = false
	payload["changeDate"] = "2020-01-01"
	draft := decodeTEST022Data[receipt](t, f.require(t, f.editor, "PUT", detail, payload, 200))
	if draft.UpdatedAt != published.UpdatedAt || draft.Status != "published" || draft.TranslationStatus != "draft" || draft.PublishedRevision != 2 || draft.Revision != 3 {
		t.Fatalf("draft %+v", draft)
	}
	f.require(t, f.editor, "PUT", detail, payload, 409)
	zh := map[string]any{"baseRevision": 0, "locale": "zh-CN", "title": "中文工作稿", "bodyMarkdown": "never public"}
	f.require(t, f.editor, "PUT", detail, zh, 200)
	list := f.require(t, "", "GET", public+"?locale=zh-CN&limit=1", nil, 200)
	if len(list) > 2048 || bytes.Contains(list, []byte("bodyMarkdown")) || !bytes.Contains(list, []byte("Public")) || bytes.Contains(list, []byte("never public")) {
		t.Fatalf("public summary %d bytes", len(list))
	}
	item := decodeTEST022Data[siteChangelogPublicPage](t, list).Items[0]
	if item.Locale != "en-US" || item.Revision != 2 || item.Summary == "" || item.ChangeDate.Year() != 2099 {
		t.Fatalf("published projection %+v", item)
	}
	admin := f.require(t, f.editor, "GET", route+"?locale=zh-CN&limit=1", nil, 200)
	if len(admin) > 2048 || bytes.Contains(admin, []byte("bodyMarkdown")) {
		t.Fatalf("admin summary %d bytes", len(admin))
	}
	row := decodeTEST022Data[siteChangelogAdminPage](t, admin).Items[0]
	if row.Locale != "zh-CN" || row.Title != "中文工作稿" || row.TranslationStatus != "draft" || row.Status != "published" || row.MissingTranslation || row.Revision != 1 {
		t.Fatalf("locale summary %+v", row)
	}
	// Two translations can save from the same global version. Only writers
	// competing for the same translation should lose a compare-and-swap.
	parallelSaves := func(locales []string, bases []int64) map[int]int {
		t.Helper()
		start := make(chan struct{})
		outcomes := make(chan int, len(locales))
		for i, locale := range locales {
			data, err := json.Marshal(map[string]any{"locale": locale, "title": locale, "bodyMarkdown": "concurrent work", "baseRevision": bases[i], "baseUpdatedAt": first.UpdatedAt})
			if err != nil {
				t.Fatal(err)
			}
			req, err := http.NewRequestWithContext(f.ctx, "PUT", f.origin.URL+detail, bytes.NewReader(data))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+f.editor)
			go func() {
				<-start
				resp, err := f.origin.Client().Do(req)
				if err != nil {
					outcomes <- 0
					return
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				outcomes <- resp.StatusCode
			}()
		}
		close(start)
		counts := map[int]int{}
		for range locales {
			counts[<-outcomes]++
		}
		return counts
	}
	if counts := parallelSaves([]string{"en-US", "zh-CN"}, []int64{3, 1}); counts[200] != 2 {
		t.Fatalf("independent drafts %v", counts)
	}
	if counts := parallelSaves([]string{"en-US", "en-US"}, []int64{4, 4}); counts[200] != 1 || counts[409] != 1 {
		t.Fatalf("same revision writes %v", counts)
	}
	live := decodeTEST022Data[struct{ Title string }](t, f.require(t, "", "GET", public+"/"+first.ID+"?locale=en-US", nil, 200))
	if live.Title != "Public" {
		t.Fatalf("working copy leaked: %+v", live)
	}
	f.require(t, f.editor, "PUT", detail, map[string]any{"withdraw": true, "baseRevision": 5, "locale": "en-US"}, 200)
	f.require(t, "", "GET", public+"/"+first.ID, nil, 404)
}
