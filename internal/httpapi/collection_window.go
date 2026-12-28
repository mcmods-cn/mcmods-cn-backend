package httpapi

import (
	"net/http"
	"strings"
)

const collectionResponseBytes = 2 << 20

type collectionWindow struct {
	Limit      int  `json:"limit"`
	Offset     int  `json:"offset"`
	HasMore    bool `json:"hasMore"`
	NextOffset int  `json:"nextOffset,omitempty"`
}

func readWindow(w http.ResponseWriter, r *http.Request, name string, defaultLimit int) (collectionWindow, bool) {
	q := r.URL.Query()
	key := func(s string) string {
		if name == "" {
			return strings.ToLower(s)
		}
		return name + s
	}
	limit, ok := parsePageLimit(q.Get(key("Limit")), defaultLimit, 100)
	offset, valid := parseBoundedOffset(q.Get(key("Offset")), 2147483647)
	if !ok || !valid || len(q[key("Limit")]) > 1 || len(q[key("Offset")]) > 1 {
		writeError(w, 400, "invalid "+name+" page")
		return collectionWindow{}, false
	}
	return collectionWindow{Limit: limit, Offset: offset}, true
}
func finishWindow[T any](items []T, page *collectionWindow) []T {
	if len(items) > page.Limit {
		page.HasMore = true
		page.NextOffset = page.Offset + page.Limit
		return items[:page.Limit]
	}
	return items
}
func writeCollection[T any](w http.ResponseWriter, items []T, page collectionWindow) {
	items = finishWindow(items, &page)
	writeLimitedPage(w, map[string]any{"items": items, "limit": page.Limit, "offset": page.Offset, "nextOffset": page.NextOffset, "hasMore": page.HasMore}, collectionResponseBytes)
}
