package httpapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image/gif"
	"image/png"
	"net/http"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"mcmods-cn-backend/internal/config"
)

const (
	maxStickerBytes         = int64(4 << 20)
	maxStickerEdge          = 1024
	maxStickerPixels        = int64(4_194_304)
	maxStickerGIFFrames     = 120
	maxStickerGIFTotalPixel = int64(64_000_000)
	defaultStickerPacks     = 64
	defaultStickersPerPack  = 128
	defaultStickerCatalog   = 1024
	hardStickerPacks        = 256
	hardStickersPerPack     = 512
	hardStickerCatalog      = 4096
)

func normalizedStickerLimits(value config.StickerConfig) config.StickerConfig {
	if value.MaxBytes <= 0 {
		value.MaxBytes = maxStickerBytes
	}
	if value.MaxEdge <= 0 {
		value.MaxEdge = maxStickerEdge
	}
	if value.MaxPixels <= 0 {
		value.MaxPixels = maxStickerPixels
	}
	if value.MaxGIFFrames <= 0 {
		value.MaxGIFFrames = maxStickerGIFFrames
	}
	if value.MaxGIFDecodedPixels <= 0 {
		value.MaxGIFDecodedPixels = maxStickerGIFTotalPixel
	}
	if value.MaxGIFDuration <= 0 {
		value.MaxGIFDuration = 30 * time.Second
	}
	if value.MaxPacks <= 0 {
		value.MaxPacks = defaultStickerPacks
	} else if value.MaxPacks > hardStickerPacks {
		value.MaxPacks = hardStickerPacks
	}
	if value.MaxStickersPerPack <= 0 {
		value.MaxStickersPerPack = defaultStickersPerPack
	} else if value.MaxStickersPerPack > hardStickersPerPack {
		value.MaxStickersPerPack = hardStickersPerPack
	}
	if value.MaxCatalogItems <= 0 {
		value.MaxCatalogItems = defaultStickerCatalog
	} else if value.MaxCatalogItems > hardStickerCatalog {
		value.MaxCatalogItems = hardStickerCatalog
	}
	return value
}

type stickerTranslationMap map[string]string

type stickerPackMutation struct {
	Code         string                `json:"code"`
	Status       string                `json:"status"`
	SortOrder    int                   `json:"sortOrder"`
	Translations stickerTranslationMap `json:"translations"`
}

type stickerMutation struct {
	Code         string                `json:"code"`
	ImageFileID  string                `json:"imageFileId"`
	Status       string                `json:"status"`
	SortOrder    int                   `json:"sortOrder"`
	Translations stickerTranslationMap `json:"translations"`
}

type stickerImageMeta struct {
	FileID                   int64
	SourceFileID             int64
	SourceSHA256, SourceKind string
	SourceSize               int64
	Config                   ossConfigPayload
	Reuse                    bool
	ContentType              string
	Size                     int64
	SHA256                   string
	Width                    int
	Height                   int
	SanitizedData            []byte
}

type stickerReferenceQueryer interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

var errStickerImageNoLongerActive = errors.New("sticker image is no longer active")

func parseStickerToken(token string) (string, string, bool) {
	value, ok := strings.CutPrefix(token, "[sticker:")
	if !ok || !strings.HasSuffix(value, "]") {
		return "", "", false
	}
	value = strings.TrimSuffix(value, "]")
	packCode, code, ok := strings.Cut(value, ":")
	if !ok || strings.Contains(code, ":") || !validStickerCode(packCode) || !validStickerCode(code) {
		return "", "", false
	}
	return packCode, code, true
}

func editableStickerLocales() []string {
	locales := make([]string, 0, len(supportedEditableContentLocales))
	for locale := range supportedEditableContentLocales {
		locales = append(locales, locale)
	}
	sort.Strings(locales)
	return locales
}

func normalizeStickerTranslations(input stickerTranslationMap) (stickerTranslationMap, error) {
	result := make(stickerTranslationMap, len(supportedEditableContentLocales))
	for _, locale := range editableStickerLocales() {
		name := strings.TrimSpace(input[locale])
		if name == "" || len([]rune(name)) > 80 {
			return nil, errors.New("all enabled language names are required and must not exceed 80 characters")
		}
		result[locale] = name
	}
	if len(input) != len(result) {
		for locale := range input {
			if _, ok := result[normalizeContentLocale(locale)]; !ok {
				return nil, errors.New("translation contains an unsupported locale")
			}
		}
	}
	return result, nil
}

func validStickerCode(value string) bool {
	if len(value) < 1 || len(value) > 48 {
		return false
	}
	for index, char := range value {
		if char >= 'a' && char <= 'z' || char >= '0' && char <= '9' || index > 0 && (char == '_' || char == '-') {
			continue
		}
		return false
	}
	return true
}

func normalizeStickerStatus(value string) (string, bool) {
	value = strings.ToLower(strings.TrimSpace(value))
	if value == "" {
		return "active", true
	}
	return value, value == "active" || value == "disabled"
}

type stickerPageCursor struct {
	Scope     string `json:"scope"`
	PackOrder int32  `json:"packOrder"`
	PackID    int64  `json:"packId"`
	ItemOrder int32  `json:"itemOrder"`
	ItemID    int64  `json:"itemId"`
}

type stickerCatalogPack struct {
	id           int64
	order        int32
	Code         string                 `json:"code"`
	Name         string                 `json:"name,omitempty"`
	Status       string                 `json:"status,omitempty"`
	SortOrder    *int32                 `json:"sortOrder,omitempty"`
	Translations *stickerTranslationMap `json:"translations,omitempty"`
	Stickers     []map[string]any       `json:"stickers"`
}

func (s *Server) publicStickerCatalog(w http.ResponseWriter, r *http.Request) {
	s.stickerCatalog(w, r, false)
}
func (s *Server) adminStickerCatalog(w http.ResponseWriter, r *http.Request) {
	s.stickerCatalog(w, r, true)
}

func (s *Server) stickerCatalog(w http.ResponseWriter, r *http.Request, admin bool) {
	q := r.URL.Query()
	locale := normalizeContentLocale(q.Get("locale"))
	if _, ok := supportedEditableContentLocales[locale]; !ok {
		locale = "zh-CN"
	}
	limits := normalizedStickerLimits(s.cfg.Sticker)
	maxPacks, maxItems, maxPerPack := min(limits.MaxPacks, 64), limits.MaxCatalogItems, limits.MaxStickersPerPack
	if admin {
		maxPacks, maxItems, maxPerPack = 8, hardStickerCatalog, hardStickersPerPack
	}
	limit, ok := parsePageLimit(q.Get("limit"), maxPacks, 64)
	if !ok {
		writeError(w, 400, "invalid sticker pack limit")
		return
	}
	limit = min(limit, maxPacks)
	scope := fmt.Sprintf("%t/%s/%d", admin, locale, limit)
	var after stickerPageCursor
	if raw := q.Get("cursor"); raw != "" && (decodeFavoritePageCursor(raw, &after) != nil || after.Scope != scope || after.PackID <= 0 || after.ItemID < 0) {
		writeError(w, 400, "invalid sticker cursor")
		return
	}
	ctx := r.Context()
	tx, err := s.db.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		writeError(w, 500, "failed to open sticker catalog")
		return
	}
	defer tx.Rollback(ctx)
	rows, err := tx.Query(ctx, `select p.id,p.sort_order,p.code,p.status,
        case when $1 then coalesce((select jsonb_object_agg(locale,name) from sticker_pack_translations where pack_id=p.id),'{}'::jsonb) end,
        coalesce(pt.name,zh.name,en.name,p.code)
        from sticker_packs p left join sticker_pack_translations pt on pt.pack_id=p.id and pt.locale=$2
        left join sticker_pack_translations zh on zh.pack_id=p.id and zh.locale='zh-CN'
        left join sticker_pack_translations en on en.pack_id=p.id and en.locale='en-US'
        where ($3::bigint=0 or (p.sort_order,p.id)>($4,$3) or (p.id=$3 and $5::bigint>0)) and
        ($1 or (p.status='active' and exists(select 1 from stickers s join oss_files f on f.id=s.image_file_id
        where s.pack_id=p.id and s.status='active' and f.status='active' and f.scan_status='trusted_generated' and f.source='sticker_derived'
        and (p.id<>$3 or (s.sort_order,s.id)>($6,$5)))))
        order by p.sort_order,p.id limit $7`, admin, locale, after.PackID, after.PackOrder, after.ItemID, after.ItemOrder, limit+1)
	if err != nil {
		writeError(w, 500, "failed to load sticker packs")
		return
	}
	defer rows.Close()
	packs := make([]stickerCatalogPack, 0, limit)
	ids := make([]int64, 0, limit)
	more, partial := false, false
	for rows.Next() {
		if len(packs) == limit {
			more = true
			break
		}
		p := stickerCatalogPack{Stickers: []map[string]any{}}
		var status, name string
		var raw []byte
		if err = rows.Scan(&p.id, &p.order, &p.Code, &status, &raw, &name); err != nil {
			writeError(w, 500, "failed to read pack")
			return
		}
		if admin {
			p.Status, p.SortOrder = status, &p.order
			if err = json.Unmarshal(raw, &p.Translations); err != nil {
				writeError(w, 500, "failed to decode sticker pack translations")
				return
			}
		} else {
			p.Name = name
		}
		packs = append(packs, p)
		ids = append(ids, p.id)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		writeError(w, 500, "failed to load sticker packs")
		return
	}
	// Fetch only the selected packs. An oversized pack can continue from
	// its last visible item without starving later packs.
	rows, err = tx.Query(ctx, `select selected.ord,s.id,s.sort_order,s.code,s.status,coalesce(f.public_id,''),s.mime_type,
        s.width,s.height,s.file_size,s.checksum,coalesce(st.name,zh.name,en.name,s.code),
        case when $2 then coalesce((select jsonb_object_agg(locale,name) from sticker_translations where sticker_id=s.id),'{}'::jsonb) end
        from unnest($1::bigint[]) with ordinality selected(id,ord)
        join stickers s on s.pack_id=selected.id left join oss_files f on f.id=s.image_file_id
        left join sticker_translations st on st.sticker_id=s.id and st.locale=$3
        left join sticker_translations zh on zh.sticker_id=s.id and zh.locale='zh-CN'
        left join sticker_translations en on en.sticker_id=s.id and en.locale='en-US'
        where ($2 or (s.status='active' and f.status='active' and f.scan_status='trusted_generated' and f.source='sticker_derived'))
        and (s.pack_id<>$4 or $5::bigint=0 or (s.sort_order,s.id)>($6,$5))
        order by selected.ord,s.sort_order,s.id limit $7`, ids, admin, locale, after.PackID, after.ItemID, after.ItemOrder, maxItems+1)
	if err != nil {
		writeError(w, 500, "failed to load stickers")
		return
	}
	defer rows.Close()
	var last stickerPageCursor
	total := 0
	for rows.Next() {
		var ord, width, height int
		var id, size int64
		var order int32
		var code, status, file, mime, checksum, name string
		var raw []byte
		if err = rows.Scan(&ord, &id, &order, &code, &status, &file, &mime, &width, &height, &size, &checksum, &name, &raw); err != nil {
			writeError(w, 500, "failed to read sticker")
			return
		}
		p := &packs[ord-1]
		if total >= maxItems || len(p.Stickers) >= maxPerPack {
			more = true
			if len(p.Stickers) > 0 {
				partial = true
				packs = packs[:ord]
			} else {
				packs = packs[:ord-1]
				last.ItemID = 0
			}
			break
		}
		item := map[string]any{"code": code, "mimeType": mime, "width": width, "height": height}
		if admin {
			var names stickerTranslationMap
			if err = json.Unmarshal(raw, &names); err != nil {
				writeError(w, 500, "failed to decode sticker translations")
				return
			}
			item["translations"], item["status"], item["sortOrder"], item["fileSize"], item["checksum"], item["imageFileId"] = names, status, order, size, checksum, file
		} else {
			item["name"], item["imageURL"] = name, "/api/v1/oss/files/"+file+"/content"
		}
		p.Stickers = append(p.Stickers, item)
		total++
		last = stickerPageCursor{Scope: scope, PackOrder: p.order, PackID: p.id, ItemOrder: order, ItemID: id}
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		writeError(w, 500, "failed to read sticker catalog")
		return
	}
	next := ""
	if more && len(packs) > 0 {
		p := packs[len(packs)-1]
		if !partial {
			last = stickerPageCursor{Scope: scope, PackOrder: p.order, PackID: p.id}
		}
		next = encodeFavoritePageCursor(last)
	}
	response := map[string]any{"packs": packs, "limit": limit, "hasMore": more, "nextCursor": next, "truncated": more}
	if admin {
		var count, items, oversized, excess int
		if err = tx.QueryRow(ctx, `select count(*),coalesce(sum(n),0),count(*) filter(where n>$1),coalesce(sum(greatest(0,n-$1)),0)
            from (select p.id,count(s.id) n from sticker_packs p left join stickers s on s.pack_id=p.id group by p.id) sizes`, limits.MaxStickersPerPack).Scan(&count, &items, &oversized, &excess); err != nil {
			writeError(w, 500, "failed to inspect catalog limits")
			return
		}
		response["locales"] = editableStickerLocales()
		response["capacity"] = map[string]int{"packs": count, "items": items, "maxPacks": limits.MaxPacks, "maxItems": limits.MaxCatalogItems, "maxPerPack": limits.MaxStickersPerPack,
			"excessPacks": max(0, count-limits.MaxPacks), "excessItems": max(0, items-limits.MaxCatalogItems), "oversizedPacks": oversized, "excessPerPackItems": excess}
	} else {
		response["locale"] = locale
	}
	if err = tx.Commit(ctx); err != nil {
		writeError(w, 500, "failed to read sticker catalog")
		return
	}
	writeJSON(w, 200, response)
}

func saveStickerNames(ctx context.Context, tx pgx.Tx, pack bool, id int64, names stickerTranslationMap) error {
	raw, err := json.Marshal(names)
	if err != nil {
		return err
	}
	query := `insert into sticker_translations(sticker_id,locale,name) select $1,key,value from jsonb_each_text($2::jsonb)
        on conflict(sticker_id,locale) do update set name=excluded.name where sticker_translations.name is distinct from excluded.name`
	if pack {
		query = `insert into sticker_pack_translations(pack_id,locale,name) select $1,key,value from jsonb_each_text($2::jsonb)
        on conflict(pack_id,locale) do update set name=excluded.name where sticker_pack_translations.name is distinct from excluded.name`
	}
	_, err = tx.Exec(ctx, query, id, raw)
	return err
}

func (s *Server) createStickerPack(w http.ResponseWriter, r *http.Request) {
	var request stickerPackMutation
	if decodeJSON(r, &request) != nil {
		writeError(w, http.StatusBadRequest, "invalid sticker pack request")
		return
	}
	if !validStickerOrder(w, request.SortOrder) {
		return
	}
	request.Code = strings.ToLower(strings.TrimSpace(request.Code))
	status, ok := normalizeStickerStatus(request.Status)
	names, err := normalizeStickerTranslations(request.Translations)
	if !validStickerCode(request.Code) || !ok || err != nil {
		writeAPIError(w, http.StatusBadRequest, "STICKER_PACK_INVALID", "sticker pack fields are invalid", 0, nil)
		return
	}
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, 500, "failed to start sticker pack update")
		return
	}
	defer func() { _ = tx.Rollback(r.Context()) }()
	limits := normalizedStickerLimits(s.cfg.Sticker)
	if err = lockStickerCatalogBudgetTx(r.Context(), tx); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to lock sticker catalog budget")
		return
	}
	var packBudgetAvailable bool
	if err = tx.QueryRow(r.Context(), `select count(*)<$1 from sticker_packs`, limits.MaxPacks).Scan(&packBudgetAvailable); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to inspect sticker pack budget")
		return
	}
	if !packBudgetAvailable {
		writeAPIError(w, http.StatusConflict, "STICKER_CATALOG_LIMIT", "the configured sticker pack limit has been reached", 0, nil)
		return
	}
	var packID int64
	err = tx.QueryRow(r.Context(), `insert into sticker_packs(code,status,sort_order,created_by) values($1,$2,$3,$4) returning id`, request.Code, status, request.SortOrder, currentClaims(r).Subject).Scan(&packID)
	if err != nil {
		writeStickerPackCreateDatabaseError(w, err)
		return
	}
	if err = saveStickerNames(r.Context(), tx, true, packID, names); err != nil {
		writeError(w, 500, "failed to save sticker pack translations")
		return
	}
	if err = tx.Commit(r.Context()); err != nil {
		writeError(w, 500, "failed to save sticker pack")
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"code": request.Code})
}

func (s *Server) updateStickerPack(w http.ResponseWriter, r *http.Request) {
	code := strings.ToLower(strings.TrimSpace(r.PathValue("code")))
	var request stickerPackMutation
	if decodeJSON(r, &request) != nil {
		writeError(w, 400, "invalid sticker pack request")
		return
	}
	if !validStickerOrder(w, request.SortOrder) {
		return
	}
	status, ok := normalizeStickerStatus(request.Status)
	names, err := normalizeStickerTranslations(request.Translations)
	if !validStickerCode(code) || !ok || err != nil {
		writeAPIError(w, 400, "STICKER_PACK_INVALID", "sticker pack fields are invalid", 0, nil)
		return
	}
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, 500, "failed to start sticker pack update")
		return
	}
	defer func() { _ = tx.Rollback(r.Context()) }()
	var packID int64
	if err = tx.QueryRow(r.Context(), `update sticker_packs set status=$2,sort_order=$3,updated_at=now() where code=$1 returning id`, code, status, request.SortOrder).Scan(&packID); errors.Is(err, pgx.ErrNoRows) {
		writeError(w, 404, "sticker pack does not exist")
		return
	} else if err != nil {
		writeError(w, 500, "failed to update sticker pack")
		return
	}
	if err = saveStickerNames(r.Context(), tx, true, packID, names); err != nil {
		writeError(w, 500, "failed to save sticker pack translations")
		return
	}
	if err = tx.Commit(r.Context()); err != nil {
		writeError(w, 500, "failed to save sticker pack")
		return
	}
	writeJSON(w, 200, map[string]any{"code": code})
}

func (s *Server) createSticker(w http.ResponseWriter, r *http.Request) { s.mutateSticker(w, r, false) }
func (s *Server) updateSticker(w http.ResponseWriter, r *http.Request) { s.mutateSticker(w, r, true) }

func isTemporaryStickerUploadSource(source string) bool {
	source = strings.TrimSpace(source)
	return source == "sticker-upload" || strings.HasPrefix(source, "sticker-upload:") && len(source) > len("sticker-upload:")
}

func (s *Server) discardStickerUpload(w http.ResponseWriter, r *http.Request) {
	publicID := strings.ToLower(strings.TrimSpace(r.PathValue("fileId")))
	if !validCatalogPublicID(publicID) {
		writeError(w, http.StatusBadRequest, "sticker upload file is invalid")
		return
	}
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to start sticker upload cleanup")
		return
	}
	defer tx.Rollback(r.Context())
	var fileID int64
	var status, source string
	err = tx.QueryRow(r.Context(), `select id,status,source from oss_files
		where public_id=$1 and uploader_id=$2 for update`, publicID, currentClaims(r).Subject).Scan(&fileID, &status, &source)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "sticker upload file does not exist")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load sticker upload file")
		return
	}
	if !isTemporaryStickerUploadSource(source) {
		writeError(w, http.StatusNotFound, "sticker upload file does not exist")
		return
	}
	if status == "active" {
		if err = s.tombstoneUnreferencedStickerFileTx(r.Context(), tx, fileID, "sticker_upload_discarded"); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to discard sticker upload file")
			return
		}
		if err = tx.QueryRow(r.Context(), `select status from oss_files where id=$1`, fileID).Scan(&status); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to verify sticker upload cleanup")
			return
		}
	}
	if err = tx.Commit(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to discard sticker upload file")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"discarded": status == "deleted"})
}

func (s *Server) mutateSticker(w http.ResponseWriter, r *http.Request, update bool) {
	packCode := strings.ToLower(strings.TrimSpace(r.PathValue("packCode")))
	code := strings.ToLower(strings.TrimSpace(r.PathValue("code")))
	var request stickerMutation
	if decodeJSON(r, &request) != nil {
		writeError(w, 400, "invalid sticker request")
		return
	}
	if !validStickerOrder(w, request.SortOrder) {
		return
	}
	if !update {
		code = strings.ToLower(strings.TrimSpace(request.Code))
	}
	status, ok := normalizeStickerStatus(request.Status)
	names, err := normalizeStickerTranslations(request.Translations)
	if !validStickerCode(packCode) || !validStickerCode(code) || !ok || err != nil {
		writeAPIError(w, 400, "STICKER_INVALID", "sticker fields are invalid", 0, nil)
		return
	}
	var image stickerImageMeta
	if !update && strings.TrimSpace(request.ImageFileID) == "" {
		writeAPIError(w, 400, "STICKER_IMAGE_REQUIRED", "a validated PNG or GIF is required", 0, nil)
		return
	}
	if strings.TrimSpace(request.ImageFileID) != "" {
		if !claimsAllow(currentClaims(r), "sticker.upload") {
			writeError(w, http.StatusForbidden, "sticker upload permission is required to replace an image")
			return
		}
		previous, ok := s.preflightSticker(w, r, packCode, code, update)
		if !ok {
			return
		}
		image, err = s.validateStickerOSSFile(r.Context(), request.ImageFileID, currentClaims(r).Subject)
		if err != nil {
			if errors.Is(err, errMediaRead) {
				writeMediaReadFailure(w, err)
				return
			}
			if errors.Is(err, pgx.ErrNoRows) {
				writeAPIError(w, 404, "STICKER_NOT_FOUND", "uploaded sticker is unavailable", 0, nil)
				return
			}
			writeAPIError(w, 422, "STICKER_IMAGE_INVALID", err.Error(), 0, nil)
			return
		}
		if previous.id > 0 && previous.hash == image.SHA256 && previous.mime == image.ContentType && previous.version == stickerSanitizerVersion && previous.available {
			image.FileID, image.Reuse = previous.id, true
		}
	}
	bind := func(tx pgx.Tx, receipt generatedOSSReceipt) error {
		if receipt.id > 0 {
			image.FileID = receipt.id
		}
		if !s.bindStickerTx(w, r, tx, update, packCode, code, status, request.SortOrder, names, image) {
			return errStickerBindRejected
		}
		return nil
	}
	if len(image.SanitizedData) > 0 && !image.Reuse {
		err = s.persistSanitizedStickerImage(r.Context(), image, currentClaims(r).Subject, packCode, code, bind)
		if errors.Is(err, errStickerBindRejected) {
			return
		}
		if err != nil {
			writeError(w, 502, "failed to persist sanitized sticker image")
			return
		}
	} else {
		tx, err := s.db.Begin(r.Context())
		if err != nil {
			writeError(w, 500, "failed to start sticker update")
			return
		}
		defer tx.Rollback(r.Context())
		if bind(tx, generatedOSSReceipt{}) != nil {
			return
		}
		if err = tx.Commit(r.Context()); err != nil {
			writeError(w, 500, "failed to save sticker")
			return
		}
	}
	writeJSON(w, map[bool]int{true: 200, false: 201}[update], map[string]any{"packCode": packCode, "code": code})
}

const stickerSanitizerVersion = 1

var errStickerBindRejected = errors.New("sticker binding rejected")

type stickerPriorImage struct {
	id         int64
	hash, mime string
	version    int
	available  bool
}

func (s *Server) preflightSticker(w http.ResponseWriter, r *http.Request, pack, code string, update bool) (stickerPriorImage, bool) {
	limits := normalizedStickerLimits(s.cfg.Sticker)
	var previous stickerPriorImage
	var full bool
	err := s.db.QueryRow(r.Context(), `select coalesce(s.image_file_id,0),coalesce(s.checksum,''),coalesce(s.mime_type,''),coalesce(s.sanitizer_version,0),
        coalesce(f.status='active' and f.scan_status='trusted_generated' and f.source='sticker_derived' and f.stored_sha256=s.checksum,false),
        case when $3 then false else (select count(*) from stickers where pack_id=p.id)>=$4 or (select count(*) from stickers)>=$5 end
        from sticker_packs p left join stickers s on s.pack_id=p.id and s.code=$2 left join oss_files f on f.id=s.image_file_id
        where p.code=$1`, pack, code, update, limits.MaxStickersPerPack, limits.MaxCatalogItems).Scan(&previous.id, &previous.hash, &previous.mime, &previous.version, &previous.available, &full)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		writeError(w, 404, "sticker pack does not exist")
	case err != nil:
		writeError(w, 500, "failed to inspect sticker")
	case update && previous.id == 0:
		writeError(w, 404, "sticker does not exist")
	case !update && previous.id != 0:
		writeAPIError(w, 409, "STICKER_CODE_EXISTS", "sticker code already exists in this pack", 0, nil)
	case full:
		writeAPIError(w, 409, "STICKER_CATALOG_LIMIT", "the configured sticker catalog limit has been reached", 0, nil)
	default:
		return previous, true
	}
	return previous, false
}

// The generated-object registration callback owns this transaction. A failed
// bind rolls back both the active file and adoption of the cleanup intent.
func (s *Server) bindStickerTx(w http.ResponseWriter, r *http.Request, tx pgx.Tx, update bool, packCode, code, status string, sortOrder int, names stickerTranslationMap, image stickerImageMeta) bool {
	var err error
	limits := normalizedStickerLimits(s.cfg.Sticker)
	if !update {
		if err = lockStickerCatalogBudgetTx(r.Context(), tx); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to lock sticker catalog budget")
			return false
		}
	}
	var packID, stickerID, previousImageFileID int64
	if err = tx.QueryRow(r.Context(), `select id from sticker_packs where code=$1 for update`, packCode).Scan(&packID); errors.Is(err, pgx.ErrNoRows) {
		writeError(w, 404, "sticker pack does not exist")
		return false
	} else if err != nil {
		writeError(w, 500, "failed to load sticker pack")
		return false
	}
	if !update {
		var packBudgetAvailable, catalogBudgetAvailable bool
		if err = tx.QueryRow(r.Context(), `select (select count(*) from stickers where pack_id=$1)<$2,
			(select count(*) from stickers)<$3`, packID, limits.MaxStickersPerPack, limits.MaxCatalogItems).Scan(&packBudgetAvailable, &catalogBudgetAvailable); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to inspect sticker catalog budget")
			return false
		}
		if !packBudgetAvailable || !catalogBudgetAvailable {
			writeAPIError(w, http.StatusConflict, "STICKER_CATALOG_LIMIT", "the configured sticker catalog limit has been reached", 0, nil)
			return false
		}
	}
	if update {
		err = tx.QueryRow(r.Context(), `select id,image_file_id from stickers where pack_id=$1 and code=$2`, packID, code).Scan(&stickerID, &previousImageFileID)
		if errors.Is(err, pgx.ErrNoRows) {
			writeError(w, 404, "sticker does not exist")
			return false
		}
		if err != nil {
			writeError(w, 500, "failed to lock sticker")
			return false
		}
	}
	if err = lockStickerImageFilesTx(r.Context(), tx, image.FileID, previousImageFileID, image.FileID, image.SourceFileID); err != nil {
		if errors.Is(err, errStickerImageNoLongerActive) {
			writeAPIError(w, http.StatusConflict, "STICKER_IMAGE_INVALID", "the uploaded image is no longer active", 0, nil)
		} else {
			writeError(w, http.StatusInternalServerError, "failed to lock sticker image")
		}
		return false
	}
	if image.SourceFileID != 0 {
		var current bool
		err = tx.QueryRow(r.Context(), `select exists(select 1 from oss_files where id=$1 and status='active' and uploader_id=$2
            and stored_sha256=$3 and size_bytes=$4 and source=$5 and scan_status in ('pending','clean','trusted_generated'))`, image.SourceFileID, currentClaims(r).Subject, image.SourceSHA256, image.SourceSize, image.SourceKind).Scan(&current)
		if err != nil {
			writeError(w, 500, "failed to inspect source image")
			return false
		}
		if !current || !isTemporaryStickerUploadSource(image.SourceKind) || image.Reuse && previousImageFileID != image.FileID {
			writeAPIError(w, 409, "STICKER_IMAGE_INVALID", "source or bound image has changed", 0, nil)
			return false
		}
		if err = s.lockOSSSettingsRevision(r.Context(), tx, image.Config); err != nil {
			writeError(w, 503, "storage settings changed")
			return false
		}
	}
	if update {
		var lockedStickerID, lockedImageFileID int64
		err = tx.QueryRow(r.Context(), `select id,image_file_id from stickers where pack_id=$1 and code=$2 for update`, packID, code).Scan(&lockedStickerID, &lockedImageFileID)
		if errors.Is(err, pgx.ErrNoRows) {
			writeError(w, 404, "sticker does not exist")
			return false
		}
		if err != nil || lockedStickerID != stickerID || lockedImageFileID != previousImageFileID {
			writeError(w, 409, "sticker changed while its image was being locked")
			return false
		}
	}
	actor, ok := requireCurrentWritePermission(w, r, tx, "sticker.manage")
	if !ok {
		return false
	}
	if (!update || image.FileID > 0) && !claimsAllow(actor, "sticker.upload") {
		writeError(w, 403, "sticker upload permission is required")
		return false
	}
	if update {
		if image.FileID > 0 {
			_, err = tx.Exec(r.Context(), `update stickers set image_file_id=$2,mime_type=$3,width=$4,height=$5,file_size=$6,checksum=$7,status=$8,sort_order=$9,sanitizer_version=$10,updated_at=now() where id=$1`, stickerID, image.FileID, image.ContentType, image.Width, image.Height, image.Size, image.SHA256, status, sortOrder, stickerSanitizerVersion)
		} else {
			_, err = tx.Exec(r.Context(), `update stickers set status=$2,sort_order=$3,updated_at=now() where id=$1`, stickerID, status, sortOrder)
		}
	} else {
		if image.FileID == 0 {
			writeAPIError(w, 400, "STICKER_IMAGE_REQUIRED", "a validated PNG or GIF is required", 0, nil)
			return false
		}
		err = tx.QueryRow(r.Context(), `insert into stickers(pack_id,code,image_file_id,mime_type,width,height,file_size,checksum,status,sort_order,created_by,sanitizer_version) values($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12) returning id`, packID, code, image.FileID, image.ContentType, image.Width, image.Height, image.Size, image.SHA256, status, sortOrder, actor.Subject, stickerSanitizerVersion).Scan(&stickerID)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, 404, "sticker does not exist")
		return false
	} else if err != nil {
		writeStickerMutationDatabaseError(w, err)
		return false
	}
	if err = saveStickerNames(r.Context(), tx, false, stickerID, names); err != nil {
		writeError(w, 500, "failed to save sticker translations")
		return false
	}
	if err = s.retireStickerImages(r.Context(), tx, image, previousImageFileID); err != nil {
		writeError(w, 500, "failed to retire sticker images")
		return false
	}
	return true
}

func (s *Server) retireStickerImages(ctx context.Context, tx pgx.Tx, image stickerImageMeta, previous int64) error {
	if image.SourceFileID == 0 {
		return nil
	}
	if err := s.tombstoneOSSFileTx(ctx, tx, image.SourceFileID, "sticker_source_consumed"); err != nil {
		return err
	}
	if previous > 0 && previous != image.FileID {
		return s.tombstoneUnreferencedStickerFileTx(ctx, tx, previous, "sticker_image_replaced")
	}
	return nil
}

func writeStickerMutationDatabaseError(w http.ResponseWriter, err error) {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		if pgErr.ConstraintName == "uq_stickers_image_file" {
			writeAPIError(w, http.StatusConflict, "STICKER_IMAGE_IN_USE", "the uploaded image already belongs to another sticker", 0, nil)
			return
		}
		writeAPIError(w, http.StatusConflict, "STICKER_CODE_EXISTS", "sticker code already exists in this pack", 0, nil)
		return
	}
	writeError(w, http.StatusInternalServerError, "failed to save sticker")
}

func writeStickerPackCreateDatabaseError(w http.ResponseWriter, err error) {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == "sticker_packs_code_key" {
		writeAPIError(w, http.StatusConflict, "STICKER_PACK_CODE_EXISTS", "sticker pack code already exists", 0, nil)
		return
	}
	writeError(w, http.StatusInternalServerError, "failed to save sticker pack")
}

func lockStickerImageFilesTx(ctx context.Context, tx pgx.Tx, requiredActiveFileID int64, fileIDs ...int64) error {
	unique := make(map[int64]struct{}, len(fileIDs))
	ordered := make([]int64, 0, len(fileIDs))
	for _, fileID := range fileIDs {
		if fileID <= 0 {
			continue
		}
		if _, exists := unique[fileID]; exists {
			continue
		}
		unique[fileID] = struct{}{}
		ordered = append(ordered, fileID)
	}
	sort.Slice(ordered, func(left, right int) bool { return ordered[left] < ordered[right] })
	for _, fileID := range ordered {
		var fileStatus string
		if err := tx.QueryRow(ctx, `select status from oss_files where id=$1 for update`, fileID).Scan(&fileStatus); err != nil {
			return err
		}
		if fileID == requiredActiveFileID && fileStatus != "active" {
			return errStickerImageNoLongerActive
		}
	}
	return nil
}

func lockStickerCatalogBudgetTx(ctx context.Context, tx pgx.Tx) error {
	_, err := tx.Exec(ctx, `select pg_advisory_xact_lock(hashtext('sticker-catalog-budget'))`)
	return err
}

func (s *Server) deleteUnusedStickerPack(w http.ResponseWriter, r *http.Request) {
	code := strings.ToLower(strings.TrimSpace(r.PathValue("code")))
	if !validStickerCode(code) {
		writeError(w, http.StatusBadRequest, "invalid sticker pack code")
		return
	}
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to delete sticker pack")
		return
	}
	defer tx.Rollback(r.Context())
	var packID int64
	if err = tx.QueryRow(r.Context(), `select id from sticker_packs where code=$1 for update`, code).Scan(&packID); errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "sticker pack does not exist")
		return
	} else if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to lock sticker pack")
		return
	}
	var remaining, referenced int
	if err = tx.QueryRow(r.Context(), `select count(*),count(*) filter(where exists(select 1 from sticker_content_references ref where ref.pack_code=$2 and ref.sticker_code=s.code)) from stickers s where s.pack_id=$1`, packID, code).Scan(&remaining, &referenced); err != nil {
		writeError(w, 500, "failed to inspect sticker pack")
		return
	}
	if remaining > 0 {
		writeAPIError(w, 409, "STICKER_PACK_NOT_EMPTY", "Only empty packs can be deleted. Remove unused stickers or disable the pack to preserve historical references.", 0, map[string]any{"remaining": remaining, "referenced": referenced, "canDisablePack": true})
		return
	}
	tag, err := tx.Exec(r.Context(), `delete from sticker_packs where id=$1`, packID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to delete sticker pack")
		return
	}
	if tag.RowsAffected() == 0 {
		writeError(w, http.StatusNotFound, "sticker pack does not exist")
		return
	}
	if err = tx.Commit(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to delete sticker pack")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) deleteUnusedSticker(w http.ResponseWriter, r *http.Request) {
	packCode := strings.ToLower(strings.TrimSpace(r.PathValue("packCode")))
	code := strings.ToLower(strings.TrimSpace(r.PathValue("code")))
	if !validStickerCode(packCode) || !validStickerCode(code) {
		writeError(w, http.StatusBadRequest, "invalid sticker code")
		return
	}
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to delete sticker")
		return
	}
	defer tx.Rollback(r.Context())
	var packID int64
	if err = tx.QueryRow(r.Context(), `select id from sticker_packs where code=$1 for update`, packCode).Scan(&packID); errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "sticker does not exist")
		return
	} else if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to lock sticker pack")
		return
	}
	var stickerID, fileID int64
	err = tx.QueryRow(r.Context(), `select id,image_file_id from stickers where pack_id=$1 and code=$2 for update`, packID, code).Scan(&stickerID, &fileID)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "sticker does not exist")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to delete sticker")
		return
	}
	if err = lockStickerImageFilesTx(r.Context(), tx, 0, fileID); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to lock sticker image")
		return
	}
	if err = lockStickerReferenceTx(r.Context(), tx, packCode, code); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to lock sticker usage")
		return
	}
	used, err := stickerMarkdownIsUsed(r.Context(), tx, "[sticker:"+packCode+":"+code+"]")
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to inspect sticker usage")
		return
	}
	if used {
		writeAPIError(w, http.StatusConflict, "STICKER_IN_USE", "the sticker is referenced by published or historical content; disable it instead", 0, nil)
		return
	}
	if _, err = tx.Exec(r.Context(), `delete from stickers where id=$1`, stickerID); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to delete sticker")
		return
	}
	if err = s.tombstoneUnreferencedStickerFileTx(r.Context(), tx, fileID, "unused_sticker_deleted"); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to queue sticker image deletion")
		return
	}
	if err = tx.Commit(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to delete sticker")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func stickerMarkdownIsUsed(ctx context.Context, queryer stickerReferenceQueryer, token string) (bool, error) {
	packCode, code, ok := parseStickerToken(token)
	if !ok {
		return false, errors.New("invalid sticker token")
	}
	return stickerMarkdownIsUsedWithQueryer(ctx, queryer, packCode, code)
}

func stickerMarkdownIsUsedWithQueryer(ctx context.Context, queryer stickerReferenceQueryer, packCode, code string) (bool, error) {
	var used bool
	err := queryer.QueryRow(ctx, `select exists(select 1 from sticker_content_references where pack_code=$1 and sticker_code=$2)`, packCode, code).Scan(&used)
	return used, err
}

func lockStickerReferenceTx(ctx context.Context, tx pgx.Tx, packCode, code string) error {
	_, err := tx.Exec(ctx, `select pg_advisory_xact_lock(hashtext('sticker-reference'),hashtext($1||':'||$2))`, packCode, code)
	return err
}

func (s *Server) tombstoneUnreferencedStickerFileTx(ctx context.Context, tx pgx.Tx, fileID int64, reason string) error {
	var referenced bool
	if err := tx.QueryRow(ctx, `select exists(select 1 from stickers where image_file_id=$1)`, fileID).Scan(&referenced); err != nil {
		return err
	}
	if referenced {
		return nil
	}
	return s.tombstoneOSSFileTx(ctx, tx, fileID, reason)
}

func (s *Server) persistSanitizedStickerImage(ctx context.Context, image stickerImageMeta, uploaderID int64, packCode, code string, bind func(pgx.Tx, generatedOSSReceipt) error) error {
	extension := ".png"
	if image.ContentType == "image/gif" {
		extension = ".gif"
	}
	cfg := image.Config
	client, err := configuredOSSClient(cfg, cfg.UseCName)
	if err != nil {
		return err
	}
	key := buildOSSObjectKeyForFile(ossRoleRoot(cfg, ossPrivate), path.Join("stickers", "derived", packCode, code), code+extension)
	_, err = s.storeGeneratedObject(ctx, client, cfg, key, code+extension, image.ContentType, image.SanitizedData, uploaderID, "sticker_derived", bind)
	return err
}

func sanitizeStickerImage(data []byte, declaredContentType string, limits config.StickerConfig) ([]byte, int, int, error) {
	limits = normalizedStickerLimits(limits)
	if len(data) == 0 || int64(len(data)) > limits.MaxBytes {
		return nil, 0, 0, errors.New("sticker file exceeds the configured size limit")
	}
	declaredContentType = normalizeRasterContentType(declaredContentType)
	if detected := normalizeRasterContentType(http.DetectContentType(data)); detected != declaredContentType ||
		(declaredContentType != "image/png" && declaredContentType != "image/gif") {
		return nil, 0, 0, errors.New("sticker MIME and magic bytes do not match")
	}
	var output bytes.Buffer
	var width, height int
	if declaredContentType == "image/png" {
		header, err := png.DecodeConfig(bytes.NewReader(data))
		if err != nil {
			return nil, 0, 0, errors.New("PNG image is invalid or truncated")
		}
		width, height = header.Width, header.Height
		if width <= 0 || height <= 0 || width > limits.MaxEdge || height > limits.MaxEdge || int64(width)*int64(height) > limits.MaxPixels {
			return nil, 0, 0, errors.New("sticker dimensions exceed the safety limit")
		}
		release, e := reserveRaster(context.Background(), header.Width, header.Height, 0)
		if e != nil {
			return nil, 0, 0, e
		}
		defer release()
		decoded, err := png.Decode(bytes.NewReader(data))
		if err != nil {
			return nil, 0, 0, errors.New("PNG image is invalid or truncated")
		}
		if err = png.Encode(&output, decoded); err != nil {
			return nil, 0, 0, errors.New("failed to encode sanitized PNG")
		}
	} else {
		config, err := gif.DecodeConfig(bytes.NewReader(data))
		if err != nil {
			return nil, 0, 0, errors.New("GIF header is invalid")
		}
		width, height = config.Width, config.Height
		if width <= 0 || height <= 0 || width > limits.MaxEdge || height > limits.MaxEdge || int64(width)*int64(height) > limits.MaxPixels {
			return nil, 0, 0, errors.New("sticker dimensions exceed the safety limit")
		}
		animation, err := decodeGIFAnimationWithBudget(data, limits.MaxGIFFrames, limits.MaxGIFDecodedPixels, limits.MaxGIFDuration)
		if err != nil {
			return nil, 0, 0, fmt.Errorf("%w (max frames %d, decoded pixels %d, duration %s)", err, limits.MaxGIFFrames, limits.MaxGIFDecodedPixels, limits.MaxGIFDuration)
		}
		totalPixels, duration := int64(0), 0
		for index, frame := range animation.Image {
			bounds := frame.Bounds()
			if bounds.Dx() <= 0 || bounds.Dy() <= 0 || bounds.Dx() > limits.MaxEdge || bounds.Dy() > limits.MaxEdge {
				return nil, 0, 0, errors.New("GIF frame dimensions are invalid")
			}
			totalPixels += int64(bounds.Dx()) * int64(bounds.Dy())
			if index < len(animation.Delay) {
				duration += animation.Delay[index]
			}
		}
		if totalPixels > limits.MaxGIFDecodedPixels || time.Duration(duration)*10*time.Millisecond > limits.MaxGIFDuration {
			return nil, 0, 0, errors.New("GIF animation exceeds the decoded size or duration limit")
		}
		if err = gif.EncodeAll(&output, animation); err != nil {
			return nil, 0, 0, errors.New("failed to encode sanitized GIF")
		}
	}
	if int64(output.Len()) > limits.MaxBytes {
		return nil, 0, 0, errors.New("sanitized sticker exceeds the configured size limit")
	}
	return output.Bytes(), width, height, nil
}

func (s *Server) validateStickerOSSFile(ctx context.Context, publicID string, uploaderID int64) (stickerImageMeta, error) {
	limits := normalizedStickerLimits(s.cfg.Sticker)
	var result stickerImageMeta
	var bucket, endpoint, region string
	var originalName, sourceObjectKey, sourceContentType, sourceSHA256, source string
	var sourceSize int64
	err := s.db.QueryRow(ctx, `select id,object_key,content_type,size_bytes,stored_sha256,original_name,source,bucket,`+userFileStorageEndpoint+`,region from oss_files file
		where public_id=$1 and uploader_id=$2 and status='active' and scan_status in ('pending','clean','trusted_generated') and length(stored_sha256)=64`, strings.TrimSpace(publicID), uploaderID).
		Scan(&result.SourceFileID, &sourceObjectKey, &sourceContentType, &sourceSize, &sourceSHA256, &originalName, &source, &bucket, &endpoint, &region)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return result, fmt.Errorf("%w: %w", errMediaRead, err)
	}
	if err != nil || !isTemporaryStickerUploadSource(source) {
		return result, pgx.ErrNoRows
	}
	ext := strings.ToLower(filepath.Ext(originalName))
	if ext != ".png" && ext != ".gif" {
		return result, errors.New("stickers only support PNG or GIF")
	}
	if sourceSize <= 0 || sourceSize > limits.MaxBytes {
		return result, errors.New("sticker file exceeds the configured size limit")
	}
	client, cfg, err := s.ossClient(ctx)
	if err != nil || !fileMatchesConfig(cfg, bucket, endpoint, region) {
		return result, errMediaRead
	}
	data, err := readBoundedOSSRaster(ctx, client, cfg, sourceObjectKey, sourceSize, sourceSHA256, limits.MaxBytes)
	if errors.Is(err, errOSSByteMismatch) {
		return result, errors.New("sticker file hash does not match upload")
	}
	if err != nil {
		return result, fmt.Errorf("%w: %w", errMediaRead, err)
	}
	declared := normalizeRasterContentType(sourceContentType)
	if ext == ".png" && declared != "image/png" || ext == ".gif" && declared != "image/gif" {
		return result, errors.New("sticker extension and MIME do not match")
	}
	result.SanitizedData, result.Width, result.Height, err = sanitizeStickerImage(data, declared, limits)
	if err != nil {
		return result, err
	}
	result.SourceSHA256, result.SourceSize, result.SourceKind, result.Config = sourceSHA256, sourceSize, source, cfg
	result.ContentType = declared
	result.Size = int64(len(result.SanitizedData))
	sanitizedDigest := sha256.Sum256(result.SanitizedData)
	result.SHA256 = hex.EncodeToString(sanitizedDigest[:])
	return result, nil
}

func validStickerOrder(w http.ResponseWriter, order int) bool {
	if int(int32(order)) != order {
		writeAPIError(w, 400, "STICKER_SORT_ORDER_INVALID", "sortOrder must be a signed 32-bit integer", 0, map[string]any{"field": "sortOrder"})
		return false
	}
	return true
}
