package httpapi

import (
	"encoding/json"
	"net/http"
)

// The SQL selector emits roots first, followed by breadth-first previews.
// Anchor by numeric identity because a row can disappear before hydration.
func writeCommentList(w http.ResponseWriter, items []commentResponse, anchors map[int64]string, more bool, data map[string]any) {
	data["items"] = []commentResponse{}
	data["nextCursor"] = ""
	fixed, err := json.Marshal(apiResponse{Data: data})
	if err != nil {
		writeError(w, 500, "failed to encode comments")
		return
	}
	left := maxCommentThreadResponseBytes - len(fixed)
	kept := make([]commentResponse, 0, len(items))
	included := make(map[string]bool)
	children := map[string]int{}
	last := ""
	for _, item := range items {
		anchor, primary := anchors[item.internalID]
		if !primary && !included[item.ParentID] {
			continue
		}
		// false is one byte longer than true, so recomputing flags cannot
		// invalidate a previously admitted prefix.
		item.HasMoreReplies = false
		raw, err := json.Marshal(item)
		if err != nil {
			writeError(w, 500, "failed to encode comment")
			return
		}
		if primary {
			last = anchor
		}
		if len(raw)+1+len(last) > left {
			if primary {
				more = true
				if len(kept) == 0 {
					writeError(w, 422, "comment exceeds response budget")
					return
				}
				last = anchors[kept[len(kept)-1].internalID]
			}
			break
		}
		left -= len(raw) + 1
		kept = append(kept, item)
		included[item.ID] = true
		children[item.ParentID]++
	}
	for i := range kept {
		kept[i].HasMoreReplies = kept[i].ChildCount > children[kept[i].ID]
	}
	data["items"] = kept
	if more {
		data["nextCursor"] = last
	}
	writeLimitedPage(w, data, maxCommentThreadResponseBytes)
}

func writeCommentWindow[T any](w http.ResponseWriter, items []T, more bool, cursor func(int) string) {
	remaining := maxCommentThreadResponseBytes - 128
	next := ""
	for i, item := range items {
		raw, err := json.Marshal(item)
		if err != nil {
			writeError(w, 500, "failed to encode comment")
			return
		}
		remaining -= len(raw) + 1
		if remaining < len(cursor(i)) {
			if i == 0 {
				writeError(w, 422, "comment exceeds response budget")
				return
			}
			items = items[:i]
			more = true
			break
		}
	}
	if more && len(items) > 0 {
		next = cursor(len(items) - 1)
	}
	writeLimitedPage(w, map[string]any{"items": items, "nextCursor": next, "hasMore": more}, maxCommentThreadResponseBytes)
}
