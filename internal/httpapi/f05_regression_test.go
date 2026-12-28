package httpapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func TestF05CommentPageBudgetAndContinuation(t *testing.T) {
	for _, tree := range []bool{false, true} {
		rows := make([]commentResponse, 0, 100)
		anchors := map[int64]string{}
		for i := 1; i <= 50; i++ {
			body := strings.Repeat("界<&", 3300)
			if tree {
				body = strings.Repeat("界", 200)
			}
			rows = append(rows, commentResponse{ID: strconv.Itoa(i), internalID: int64(i), Body: body, ChildCount: 1, Attachments: []commentAttachment{{FileName: "截图<.png", URL: strings.Repeat("a", 512)}}})
			anchors[int64(i)] = fmt.Sprintf("cursor%d", i)
		}
		if tree {
			for i := 1; i <= 50; i++ {
				rows = append(rows, commentResponse{ID: "reply" + strconv.Itoa(i), ParentID: strconv.Itoa(i), Body: strings.Repeat("<你好", 3000)})
			}
		}
		visited := 0
		for len(rows) > 0 {
			w := httptest.NewRecorder()
			writeCommentList(w, rows, anchors, false, map[string]any{"total": 50})
			if w.Code != 200 || w.Body.Len() > maxCommentThreadResponseBytes {
				t.Fatalf("page %d bytes, status %d", w.Body.Len(), w.Code)
			}
			data := decodeTEST022Data[struct {
				Items      []commentResponse
				NextCursor string
			}](t, w.Body.Bytes())
			if len(data.Items) == 0 {
				t.Fatal("no progress")
			}
			if tree {
				if len(data.Items) <= 50 || len(data.Items) >= 100 || data.NextCursor != "" || data.Items[0].HasMoreReplies || !data.Items[49].HasMoreReplies {
					t.Fatalf("trimmed tree size=%d cursor=%s", len(data.Items), data.NextCursor)
				}
				break
			}
			for _, item := range data.Items {
				visited++
				if item.ID != strconv.Itoa(visited) {
					t.Fatal("non-contiguous page")
				}
			}
			rows = rows[len(data.Items):]
			if len(rows) > 0 && data.NextCursor != anchors[int64(visited)] || len(rows) == 0 && data.NextCursor != "" {
				t.Fatal(data.NextCursor)
			}
		}
	}
}

func TestF05NotificationAliasesAndRepair(t *testing.T) {
	current := defaultNotificationTemplateConfig()
	item := current.Templates[0]
	translation := localizedNotificationTemplate{"New title", "New text"}
	change := notificationTemplateConfig{Templates: []notificationTemplateDefinition{{Code: item.Code, Version: item.Version, Translations: map[string]localizedNotificationTemplate{"en_US": translation}}}}
	if err := canonicalTemplateLocales(change); err != nil {
		t.Fatal(err)
	}
	next, conflict := patchTemplates(current, change)
	if conflict != nil {
		t.Fatal(conflict)
	}
	next = versionNotificationTemplateChanges(current, mergeNotificationTemplates(next))
	raw, _ := json.Marshal(next)
	reloaded, err := decodeTemplateConfig(raw)
	if err != nil {
		t.Fatal(err)
	}
	got, err := renderNotificationTemplateForLocale(reloaded, "en-US", item.Code, nil)
	if err != nil || got.Title != "New title" || got.Version != max(1, item.Version)+1 {
		t.Fatalf("got %+v %v", got, err)
	}
	item.Translations["en_US"] = translation
	raw, _ = json.Marshal(notificationTemplateConfig{Templates: []notificationTemplateDefinition{item}})
	_, err = decodeTemplateConfig(raw)
	var collision *localeCollision
	if !errors.As(err, &collision) || collision.Locale != "en-US" {
		t.Fatalf("collision=%v", err)
	}
	if _, err = decodeTemplateDocument(raw, &change, false); err != nil {
		t.Fatal(err)
	}
}

func TestF05StreamHintsBoundedAndPrivate(t *testing.T) {
	h := newRealtimeHub()
	defer h.stop()
	a, oa, closeA := h.subscribeStream(1)
	defer closeA()
	b, closeB := h.subscribe(2)
	defer closeB()
	h.publish(1, realtimeEvent{Type: "message.created", Data: "private"})
	h.notifyAll(3)
	h.notifyAll(3)
	h.notifyAll(2)
	if len(a) != 2 || len(b) != 1 {
		t.Fatalf("fanout %d/%d", len(a), len(b))
	}
	if event := <-b; event.Type != "sync.required" || event.Revision != 3 {
		t.Fatal(event)
	}
	for range 64 {
		h.notifyAll(h.global.Load() + 1)
	}
	if !oa.Load() || len(a) > 32 {
		t.Fatal("consumer bound lost")
	}
	for i := range 20 {
		wait := nextStreamHeartbeat(time.Unix(1700000000, 31337), int64(i))
		if wait <= 0 || wait > 20*time.Second {
			t.Fatal(wait)
		}
	}
}

func TestInitialStreamHeartbeatWindow(t *testing.T) {
	for second := range int64(20) {
		for _, ns := range []int64{0, 999999999} {
			now := time.Unix(1700000000+second, ns)
			for jitter := range int64(10) {
				slot := initialStreamHeartbeatSlot(now, jitter)
				delay := nextStreamHeartbeat(now, slot)
				if delay < 10*time.Second || delay > 20*time.Second || nextStreamHeartbeat(now.Add(delay), slot) != 20*time.Second {
					t.Fatalf("at %v with jitter %d got first heartbeat %v", now, jitter, delay)
				}
			}
		}
	}
}

func TestF05FailureMappingBeforeWrites(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want int
	}{{pgx.ErrNoRows, 401}, {errNATSConfigWriteForbidden, 403}, {errWriteAccountBanned, 403}, {errors.New("database unavailable"), 503}} {
		w := httptest.NewRecorder()
		writeMailConfirmationActorError(w, fmt.Errorf("resolver: %w", tc.err))
		if w.Code != tc.want {
			t.Errorf("mail status=%d", w.Code)
		}
	}
	for _, bg := range []bool{true, false} {
		w := httptest.NewRecorder()
		writeShopLookupError(w, errors.New("connection"), bg)
		if w.Code != 503 || w.Header().Get("Retry-After") == "" {
			t.Fatal(w.Code)
		}
		w = httptest.NewRecorder()
		if bg {
			writeShopLookupError(w, errOSSFileNotBindable, bg)
			if w.Code != 400 {
				t.Fatal(w.Code)
			}
		} else {
			writeShopLookupError(w, pgx.ErrNoRows, bg)
			if w.Code != 404 {
				t.Fatal(w.Code)
			}
		}
	}
	s := &Server{}
	for _, fn := range []http.HandlerFunc{s.createStickerPack, s.updateStickerPack, s.createSticker, s.updateSticker} {
		for _, n := range []int64{-2147483649, 2147483648} {
			r := httptest.NewRequest("POST", "/", strings.NewReader(fmt.Sprintf(`{"sortOrder":%d}`, n)))
			r.SetPathValue("packCode", "demo")
			r.SetPathValue("code", "demo")
			w := httptest.NewRecorder()
			fn(w, r)
			if w.Code != 400 || !strings.Contains(w.Body.String(), "STICKER_SORT_ORDER_INVALID") {
				t.Fatal(w.Body.String())
			}
		}
	}
	for _, n := range []int{-2147483648, 2147483647} {
		if !validStickerOrder(httptest.NewRecorder(), n) {
			t.Fatal(n)
		}
	}
}

func TestF05CursorReleaseAndActivityBoundaries(t *testing.T) {
	a := logShareChunkCursorScope("code", 1, "old")
	b := logShareChunkCursorScope("code", 1, "new")
	if _, err := decodeLogShareChunkCursor(encodeLogShareChunkCursor(a, maxLogShareChunkRunes), b); !errors.Is(err, errLogContentChanged) {
		t.Fatal(err)
	}
	start, _ := parseCleanupBoundary("2026-12-28T08:00:00+08:00")
	end, _ := parseCleanupBoundary("2026-12-28T00:00:00Z")
	where, _ := activityCleanupWhere(normalizedActivityCleanupFilter{From: start, To: end}, 1)
	if !start.Equal(*end) || !strings.Contains(where, "event.occurred_at<$3") || !strings.Contains(where, "event.occurred_at>=$2") {
		t.Fatal(where)
	}
	for _, files := range [][]providerProjectFile{nil, {{GameVersions: []string{"1.21"}, Loaders: []string{"forge"}}}, {{GameVersions: []string{"1.20"}, Loaders: []string{"fabric"}}}} {
		if len(compatibleExportFiles(files, "1.21", "fabric")) != 0 {
			t.Fatal("mixed incompatible releases")
		}
	}
	s := &Server{mux: http.NewServeMux()}
	s.routes()
	path := catalogResourceAssetURL("aaaaaaaab", "icon-small", "aaaaaaaaa")
	req := httptest.NewRequest("GET", path, nil)
	if _, route := s.mux.Handler(req); route != "GET /api/v1/catalog/resources/{publicId}/{assetKind}" || req.URL.Query().Get("version") != "aaaaaaaaa" {
		t.Fatal(path, route)
	}
}

func TestF05BoundedCollections(t *testing.T) {
	for _, raw := range []string{"?limit=101", "?offset=-1", "?limit=1&limit=1"} {
		w := httptest.NewRecorder()
		if _, ok := readWindow(w, httptest.NewRequest("GET", "/"+raw, nil), "", 50); ok || w.Code != 400 {
			t.Fatal(raw)
		}
	}
	w := httptest.NewRecorder()
	writeCollection(w, []string{strings.Repeat("<", collectionResponseBytes/5)}, collectionWindow{Limit: 1})
	if w.Code != 422 || w.Body.Len() > collectionResponseBytes {
		t.Fatal(w.Code)
	}
}
