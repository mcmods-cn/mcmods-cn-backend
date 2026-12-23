package httpapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"mcmods-cn-backend/internal/config"
	"mcmods-cn-backend/internal/security"
)

// Real nonce PostgreSQL schema and production handlers/OSS SDK; only the
// external object store is the existing owned loopback protocol peer.
func TestOCT03StickerConcurrentBudgetAdmissionAndBoundedPublicCatalogIntegration(t *testing.T) {
	f := newTEST037Fixture(t)
	var databaseName string
	if err := f.db.QueryRow(f.ctx, "select current_database()").Scan(&databaseName); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(databaseName, "test018_project_update_") {
		t.Fatalf("refuse fixture writes outside the nonce child database: %q", databaseName)
	}
	var initial int
	if err := f.db.QueryRow(f.ctx, "select count(*) from sticker_packs").Scan(&initial); err != nil || initial != 0 {
		t.Fatalf("fresh catalog packs=%d error=%v", initial, err)
	}
	f.server.cfg.Sticker = config.StickerConfig{MaxPacks: 3, MaxStickersPerPack: 2, MaxCatalogItems: 3}
	grantTEST044Permissions(t, f.ctx, f.db, f.userIDs[f.editor], "sticker.manage", "sticker.upload")
	claims, err := security.ParseToken(f.server.cfg.JWTSecret, f.editor)
	if err != nil {
		t.Fatal(err)
	}
	if err = f.server.resolveClaimsSubject(f.ctx, &claims); err != nil {
		t.Fatal(err)
	}
	names := stickerTranslationMap{}
	for _, locale := range editableStickerLocales() {
		names[locale] = "Synthetic budget fixture"
	}
	invoke := func(pack string, body any, handler func(http.ResponseWriter, *http.Request)) *httptest.ResponseRecorder {
		raw, err := json.Marshal(body)
		if err != nil {
			panic(err) // Fixed typed synthetic payloads; no testing.Fatal from a worker.
		}
		r := httptest.NewRequest(http.MethodPost, "/owned-sticker-budget", bytes.NewReader(raw))
		r.SetPathValue("packCode", pack)
		r = r.WithContext(context.WithValue(f.ctx, claimsContextKey, claims))
		w := httptest.NewRecorder()
		handler(w, r)
		return w
	}
	concurrent := func(t *testing.T, count int, run func(int) *httptest.ResponseRecorder) {
		t.Helper()
		start := make(chan struct{})
		results := make(chan *httptest.ResponseRecorder, count)
		for index := 0; index < count; index++ {
			go func(index int) { <-start; results <- run(index) }(index)
		}
		close(start)
		created, rejected := 0, 0
		var failures []string
		for index := 0; index < count; index++ {
			result := <-results
			switch result.Code {
			case http.StatusCreated:
				created++
			case http.StatusConflict:
				if !strings.Contains(result.Body.String(), "STICKER_CATALOG_LIMIT") {
					failures = append(failures, fmt.Sprintf("unexpected conflict: %s", result.Body.String()))
				}
				rejected++
			default:
				failures = append(failures, fmt.Sprintf("admission status=%d body=%s", result.Code, result.Body.String()))
			}
		}
		// Drain every writer before failing so fixture cleanup cannot race an in-flight handler.
		if len(failures) > 0 {
			t.Fatalf("admission errors after all writers completed: %s", strings.Join(failures, "; "))
		}
		if created != 3 || rejected != count-3 {
			t.Fatalf("concurrent admission created/rejected=%d/%d; want 3/%d", created, rejected, count-3)
		}
	}
	t.Run("pack limit serializes concurrent production creates", func(t *testing.T) {
		concurrent(t, 8, func(index int) *httptest.ResponseRecorder {
			return invoke("", stickerPackMutation{Code: fmt.Sprintf("oct03_pack_%d", index), Status: "active", Translations: names}, f.server.createStickerPack)
		})
	})
	rows, err := f.db.Query(f.ctx, "select code from sticker_packs order by code")
	if err != nil {
		t.Fatal(err)
	}
	var packs []string
	for rows.Next() {
		var code string
		if err := rows.Scan(&code); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		packs = append(packs, code)
	}
	rows.Close()
	if err := rows.Err(); err != nil || len(packs) != 3 {
		t.Fatalf("pack facts=%v error=%v", packs, err)
	}
	files := make([]string, 10)
	for index := range files {
		canvas := image.NewNRGBA(image.Rect(0, 0, 1, 1))
		canvas.SetNRGBA(0, 0, color.NRGBA{R: uint8(min(index, 8) + 1), G: 50, B: 150, A: 255})
		var raw bytes.Buffer
		if err := png.Encode(&raw, canvas); err != nil {
			t.Fatal(err)
		}
		digest := sha256.Sum256(raw.Bytes())
		hash := hex.EncodeToString(digest[:])
		key := fmt.Sprintf("oct03/sticker-source-%d.png", index)
		f.store.mu.Lock()
		f.store.objects[key] = test036Object{data: bytes.Clone(raw.Bytes()), contentType: "image/png", hash: hash}
		f.store.mu.Unlock()
		if err := f.db.QueryRow(f.ctx, `insert into oss_files(object_key,original_name,content_type,size_bytes,source_size_bytes,sha256,stored_sha256,uploader_id,source,bucket,endpoint,region,status,scan_status)
			values($1,'source.png','image/png',$2,$2,$3,$3,$4,'sticker-upload:oct03',$5,$6,$7,'active','clean') returning public_id`,
			key, raw.Len(), hash, claims.Subject, f.cfg.Bucket, f.cfg.Endpoint, f.cfg.Region).Scan(&files[index]); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("registration and single-source consumption share the binding commit", func(t *testing.T) {
		source := files[8]
		create := func(code string) *httptest.ResponseRecorder {
			return invoke(packs[2], stickerMutation{Code: code, ImageFileID: source, Status: "active", Translations: names}, f.server.createSticker)
		}
		if _, err := f.db.Exec(f.ctx, `create function w06_reject_sticker() returns trigger language plpgsql as $$begin raise exception 'test rollback';end$$;
 create trigger reject_sticker before insert on sticker_translations for each row execute function w06_reject_sticker()`); err != nil {
			t.Fatal(err)
		}
		if got := create("rollback"); got.Code != 500 || !strings.Contains(got.Body.String(), "translations") {
			t.Fatalf("failed binding %d %s", got.Code, got.Body.String())
		}
		check := func(want int) {
			t.Helper()
			var bound, derived, active int
			if err := f.db.QueryRow(f.ctx, `select (select count(*) from stickers),
 (select count(*) from oss_files where source='sticker_derived' and status='active'),
 (select count(*) from oss_files where public_id=$1 and status='active')`, source).Scan(&bound, &derived, &active); err != nil || bound != want || derived != want || active != 1-want {
				t.Fatalf("bindings=%d active derivatives=%d source=%d err=%v", bound, derived, active, err)
			}
		}
		check(0)
		if _, err := f.db.Exec(f.ctx, `drop trigger reject_sticker on sticker_translations;drop function w06_reject_sticker()`); err != nil {
			t.Fatal(err)
		}
		results := make(chan *httptest.ResponseRecorder, 2)
		for _, code := range []string{"race_a", "race_b"} {
			go func() { results <- create(code) }()
		}
		a, b := <-results, <-results
		if b.Code == 201 {
			a, b = b, a
		}
		if a.Code != 201 || (b.Code != 404 && b.Code != 409) {
			t.Fatalf("one source statuses %d/%s %d/%s", a.Code, a.Body.String(), b.Code, b.Body.String())
		}
		check(1)
		var winner string
		if err := f.db.QueryRow(f.ctx, `select code from stickers`).Scan(&winner); err != nil {
			t.Fatal(err)
		}
		// A second upload with identical bytes belongs only to this sticker.
		var originalID int64
		if err := f.db.QueryRow(f.ctx, `select image_file_id from stickers where code=$1`, winner).Scan(&originalID); err != nil {
			t.Fatal(err)
		}
		replace := func() *httptest.ResponseRecorder {
			return invoke(packs[2], stickerMutation{ImageFileID: files[9], Status: "disabled", Translations: names}, func(w http.ResponseWriter, r *http.Request) {
				r.Method = http.MethodPut
				r.SetPathValue("code", winner)
				f.server.updateSticker(w, r)
			})
		}
		if got := replace(); got.Code != 200 {
			t.Fatalf("identical replacement %d %s", got.Code, got.Body.String())
		}
		var reused, consumed bool
		if err := f.db.QueryRow(f.ctx, `select image_file_id=$1 and status='disabled',
			(select status='deleted' from oss_files where public_id=$2) from stickers where code=$3`, originalID, files[9], winner).Scan(&reused, &consumed); err != nil || !reused || !consumed {
			t.Fatalf("reuse=%t consumed=%t error=%v", reused, consumed, err)
		}
		if got := replace(); got.Code != 404 {
			t.Fatalf("source replay %d %s", got.Code, got.Body.String())
		}
		check(1)
		conflict := invoke(packs[2], nil, func(w http.ResponseWriter, r *http.Request) {
			r.SetPathValue("code", packs[2])
			f.server.deleteUnusedStickerPack(w, r)
		})
		if conflict.Code != 409 || !strings.Contains(conflict.Body.String(), `"remaining":1`) || !strings.Contains(conflict.Body.String(), `"referenced":0`) {
			t.Fatalf("disabled sticker still occupies a slot: %d %s", conflict.Code, conflict.Body.String())
		}
		response := invoke(packs[2], nil, func(w http.ResponseWriter, r *http.Request) {
			r.SetPathValue("code", winner)
			f.server.deleteUnusedSticker(w, r)
		})
		if response.Code != 204 {
			t.Fatalf("cleanup %d %s", response.Code, response.Body.String())
		}
	})
	files = files[:8]
	t.Run("global and per-pack limits fence concurrent image creates", func(t *testing.T) {
		concurrent(t, len(files), func(index int) *httptest.ResponseRecorder {
			return invoke(packs[index%2], stickerMutation{Code: fmt.Sprintf("oct03_sticker_%d", index), ImageFileID: files[index], Status: "active", Translations: names}, f.server.createSticker)
		})
		var total, maximum int
		if err := f.db.QueryRow(f.ctx, `select (select count(*) from stickers),coalesce((select max(n) from (select count(*) n from stickers group by pack_id) counts),0)`).Scan(&total, &maximum); err != nil || total != 3 || maximum > 2 {
			t.Fatalf("persisted catalog total/maxPack=%d/%d error=%v", total, maximum, err)
		}
	})
	t.Run("public response is bounded and over-budget rows have resumable pages", func(t *testing.T) {
		read := func() *httptest.ResponseRecorder {
			w := httptest.NewRecorder()
			f.server.publicStickerCatalog(w, httptest.NewRequest(http.MethodGet, "/api/v1/stickers?locale=en-US", nil).WithContext(f.ctx))
			return w
		}
		good := read()
		if good.Code != http.StatusOK || good.Body.Len() > 4096 {
			t.Fatalf("public response=%d/%d bytes: %s", good.Code, good.Body.Len(), good.Body.String())
		}
		var envelope struct {
			Data struct {
				Packs []struct {
					Stickers []json.RawMessage `json:"stickers"`
				} `json:"packs"`
			} `json:"data"`
		}
		if err := json.Unmarshal(good.Body.Bytes(), &envelope); err != nil {
			t.Fatal(err)
		}
		count := 0
		for _, pack := range envelope.Data.Packs {
			if len(pack.Stickers) > 2 {
				t.Fatal("public pack overflow")
			}
			count += len(pack.Stickers)
		}
		if count != 3 || len(envelope.Data.Packs) > 3 {
			t.Fatalf("public catalog count=%d packs=%d", count, len(envelope.Data.Packs))
		}
		f.server.cfg.Sticker.MaxCatalogItems = 2
		first := read()
		if first.Code != 200 || !strings.Contains(first.Body.String(), `"truncated":true`) {
			t.Fatalf("bounded continuation %d %s", first.Code, first.Body.String())
		}
		type page struct {
			Packs []struct {
				Stickers []struct {
					Code string `json:"code"`
				} `json:"stickers"`
			} `json:"packs"`
			Next string `json:"nextCursor"`
		}
		seen := map[string]bool{}
		for i := 0; i < 2; i++ {
			p := decodeTEST022Data[page](t, first.Body.Bytes())
			n := 0
			for _, pack := range p.Packs {
				for _, item := range pack.Stickers {
					if seen[item.Code] {
						t.Fatalf("duplicate sticker %s", item.Code)
					}
					seen[item.Code] = true
					n++
				}
			}
			if n != 2-i || (i == 0) != (p.Next != "") {
				t.Fatalf("page %d count=%d next=%s", i, n, p.Next)
			}
			if i == 0 {
				first = httptest.NewRecorder()
				f.server.publicStickerCatalog(first, httptest.NewRequest("GET", "/api/v1/stickers?locale=en-US&cursor="+p.Next, nil).WithContext(f.ctx))
			}
		}
		f.server.cfg.Sticker.MaxPacks = 1
		admin := httptest.NewRecorder()
		f.server.adminStickerCatalog(admin, httptest.NewRequest("GET", "/api/v1/admin/stickers", nil).WithContext(f.ctx))
		if admin.Code != 200 || !strings.Contains(admin.Body.String(), `"excessPacks":2`) || !strings.Contains(admin.Body.String(), `"excessItems":1`) {
			t.Fatalf("over-capacity admin %s", admin.Body.String())
		}
	})
}
