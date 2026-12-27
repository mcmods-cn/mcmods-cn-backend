package httpapi

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"sort"
	"strings"
	"sync"
	"unicode/utf8"

	aliyunoss "github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss"
	"github.com/jackc/pgx/v5"
)

const (
	exportLocaleBundleKind        = "translation_bundle"
	exportLocaleBundleContentType = "application/gzip"
	maxExportLocaleBundleSize     = int64(16 << 20)
)

type modExportLocaleBundleMedia struct {
	RevisionID       string
	Locale           string
	TranslationCount int
	AssetPath        string
	ObjectKey        string
	Original         string
	Digest           string
	ContentType      string
	ByteLength       int64
	FileID           int64
}

// The stored payload is json.Encoder's sorted dictionary plus its newline.
// Check its uncompressed representation before allocating the encoder buffer
// or compressing. Ordinary small dictionaries fit even if every input byte
// needs a six-byte JSON escape, so they need no extra encoding pass.
func exportLocaleBundleFits(values map[string]string, limit int64) bool {
	if values == nil {
		return limit >= int64(len("null\n"))
	}
	if len(values) == 0 {
		return limit >= int64(len("{}\n"))
	}
	// Braces and newline, four quotes and a colon per entry, and N-1 commas.
	remaining := limit - 2 - 6*int64(len(values))
	var plain int64
	for key, value := range values {
		plain += int64(len(key)) + int64(len(value))
		if plain > remaining {
			return false
		}
	}
	if plain <= remaining/6 {
		return true
	}
	for key, value := range values {
		remaining = spendLocaleStringBytes(remaining, key)
		remaining = spendLocaleStringBytes(remaining, value)
		if remaining < 0 {
			return false
		}
	}
	return true
}

// Let encoding/json count escaped contents. Split long strings on UTF-8 rune
// boundaries so the check itself never allocates an unbounded escaped string.
func spendLocaleStringBytes(remaining int64, value string) int64 {
	const chunkBytes = 16 << 10
	for len(value) > 0 && remaining >= 0 {
		end := min(len(value), chunkBytes)
		for end < len(value) && end < chunkBytes+utf8.UTFMax-1 && !utf8.RuneStart(value[end]) {
			end++
		}
		quoted, _ := json.Marshal(value[:end]) // a string always encodes
		remaining -= int64(len(quoted) - 2)
		value = value[end:]
	}
	return remaining
}

func prepareExportLocaleBundles(
	cfg ossConfigPayload,
	projectPublicID string,
	revisions map[string]string,
	translation preparedExportTranslation,
) ([]modExportLocaleBundleMedia, []byte, error) {
	if !exportLocaleBundleFits(translation.Values, maxExportLocaleBundleSize) {
		return nil, nil, catalogImportInputMessage(fmt.Sprintf("%s translations exceed the uncompressed JSON limit of %d MiB (%d bytes). Reduce this locale's dictionary and upload a new export", translation.Locale, maxExportLocaleBundleSize>>20, maxExportLocaleBundleSize))
	}
	var compressed bytes.Buffer
	writer, err := gzip.NewWriterLevel(&compressed, gzip.BestCompression)
	if err != nil {
		return nil, nil, err
	}
	if err = json.NewEncoder(writer).Encode(translation.Values); err != nil {
		_ = writer.Close()
		return nil, nil, fmt.Errorf("encode locale bundle %s: %w", translation.Locale, err)
	}
	if err = writer.Close(); err != nil {
		return nil, nil, fmt.Errorf("compress locale bundle %s: %w", translation.Locale, err)
	}
	payload := compressed.Bytes()
	assetPath := exportLocaleBundleAssetPath(translation.Locale)
	original := strings.ToLower(translation.Locale) + ".json.gz"
	revisionIDs := make([]string, 0, len(revisions))
	seenRevisionIDs := make(map[string]struct{}, len(revisions))
	for _, revisionID := range revisions {
		if _, exists := seenRevisionIDs[revisionID]; exists {
			continue
		}
		seenRevisionIDs[revisionID] = struct{}{}
		revisionIDs = append(revisionIDs, revisionID)
	}
	if len(revisionIDs) == 0 {
		return nil, nil, nil
	}
	sort.Strings(revisionIDs)
	result := make([]modExportLocaleBundleMedia, 0, len(revisionIDs))
	digest := sha256Hex(payload)
	category := ossProjectTextCategory("mod", projectPublicID, revisionIDs[0], "translations")
	for _, revisionID := range revisionIDs {
		result = append(result, modExportLocaleBundleMedia{
			RevisionID: revisionID, Locale: translation.Locale, TranslationCount: len(translation.Values),
			AssetPath: assetPath, ObjectKey: path.Join(ossObjectPrefix(ossRoleRoot(cfg, ossPrivate), category), digest+"-"+original),
			Original: original, Digest: digest, ContentType: exportLocaleBundleContentType,
			ByteLength: int64(len(payload)),
		})
	}
	return result, payload, nil
}

func exportLocaleBundleAssetPath(locale string) string {
	if canonical, valid := canonicalExportLocaleTag(locale); valid {
		locale = canonical
	}
	return path.Join("_locales", locale+".json.gz")
}

func persistExportLocaleBundles(
	ctx context.Context,
	tx pgx.Tx,
	bundles []modExportLocaleBundleMedia,
) error {
	if len(bundles) == 0 {
		return nil
	}
	deduplicated := make([]modExportLocaleBundleMedia, 0, len(bundles))
	seen := make(map[string]string, len(bundles))
	for _, item := range bundles {
		key := item.RevisionID + "\x00" + item.Locale
		if digest, exists := seen[key]; exists {
			if digest != item.Digest {
				return fmt.Errorf("conflicting locale bundles for revision %s locale %s", item.RevisionID, item.Locale)
			}
			continue
		}
		seen[key] = item.Digest
		deduplicated = append(deduplicated, item)
	}
	bundles = deduplicated
	sort.Slice(bundles, func(left, right int) bool {
		if bundles[left].RevisionID == bundles[right].RevisionID {
			return bundles[left].Locale < bundles[right].Locale
		}
		return bundles[left].RevisionID < bundles[right].RevisionID
	})
	for _, item := range bundles {
		if item.FileID <= 0 {
			return fmt.Errorf("locale artifact is not registered: %s", item.ObjectKey)
		}
	}
	if _, err := tx.CopyFrom(ctx, pgx.Identifier{"catalog_import_locales"},
		[]string{"revision_id", "locale", "translation_count"},
		pgx.CopyFromSlice(len(bundles), func(index int) ([]any, error) {
			item := bundles[index]
			return []any{item.RevisionID, item.Locale, item.TranslationCount}, nil
		})); err != nil {
		return fmt.Errorf("persist locale bundle metadata: %w", err)
	}
	if _, err := tx.CopyFrom(ctx, pgx.Identifier{"catalog_import_media"},
		[]string{"revision_id", "asset_path", "media_kind", "oss_file_id", "sha256", "content_type", "byte_length", "width", "height", "has_alpha"},
		pgx.CopyFromSlice(len(bundles), func(index int) ([]any, error) {
			item := bundles[index]
			return []any{item.RevisionID, item.AssetPath, exportLocaleBundleKind, item.FileID, item.Digest,
				item.ContentType, item.ByteLength, nil, nil, nil}, nil
		})); err != nil {
		return fmt.Errorf("persist locale bundle objects: %w", err)
	}
	return nil
}

func (s *Server) loadExportLocaleBundle(ctx context.Context, revisionID, locale string) (map[string]string, error) {
	var valid bool
	locale, valid = canonicalExportLocaleTag(locale)
	if !valid {
		return map[string]string{}, nil
	}
	var bucket, objectKey, digest, endpoint, region string
	var cname bool
	var n int64
	queryErr := s.db.QueryRow(ctx, `select file.bucket,file.object_key,file.sha256,file.size_bytes,file.api_endpoint,file.region,file.use_cname
			from catalog_import_locales imported_locale
			join catalog_import_media media on media.revision_id=imported_locale.revision_id
			 and media.asset_path=('_locales/'||imported_locale.locale||'.json.gz')
			 and media.media_kind=$3
			join oss_files file on file.id=media.oss_file_id
			where imported_locale.revision_id=$1
			  and imported_locale.locale=$2 and file.status='active' and file.scan_status in ('clean','trusted_generated')
 and file.stored_sha256=media.sha256 and file.sha256=media.sha256 and file.content_type=media.content_type and file.size_bytes=media.byte_length
 and media.content_type='application/gzip' and media.byte_length between 1 and 33554432`,
		revisionID, locale, exportLocaleBundleKind).Scan(&bucket, &objectKey, &digest, &n, &endpoint, &region, &cname)
	if errors.Is(queryErr, pgx.ErrNoRows) {
		return nil, nil
	}
	if queryErr != nil {
		return nil, queryErr
	}
	cfg, e := s.ossConfigFromSettingsStrictWithQueryer(ctx, s.db)
	if e != nil {
		return nil, e
	}
	if !cfg.Enabled {
		return nil, errOSSConfigurationUnavailable
	}
	if bucket != cfg.Bucket || endpoint != cfg.Endpoint || region != cfg.Region || cname != cfg.UseCName {
		return nil, nil
	}
	if hit := s.localeBundles.get(digest); hit != nil {
		return hit, nil
	}
	raw, err := s.cache.GetOrLoad(ctx, "export-locale-bundle:v3:"+digest, func(loadContext context.Context) ([]byte, error) {
		client, clientErr := configuredOSSClient(cfg, cfg.UseCName)
		if clientErr != nil {
			return nil, clientErr
		}
		result, getErr := client.GetObject(loadContext, &aliyunoss.GetObjectRequest{
			Bucket: aliyunoss.Ptr(bucket), Key: aliyunoss.Ptr(objectKey),
		})
		if getErr != nil {
			return nil, getErr
		}
		defer result.Body.Close()
		compressed, err := readVerifiedExportMedia(result.Body, n, digest)
		if err != nil {
			return nil, err
		}
		reader, gzipErr := gzip.NewReader(bytes.NewReader(compressed))
		if gzipErr != nil {
			return nil, gzipErr
		}
		defer reader.Close()
		value, readErr := io.ReadAll(io.LimitReader(reader, maxExportLocaleBundleSize+1))
		if readErr != nil {
			return nil, readErr
		}
		if int64(len(value)) > maxExportLocaleBundleSize {
			return nil, fmt.Errorf("stored translations for %s/%s exceed the %d-byte uncompressed JSON limit", revisionID, locale, maxExportLocaleBundleSize)
		}
		if !json.Valid(value) {
			return nil, fmt.Errorf("invalid locale bundle %s/%s", revisionID, locale)
		}
		return value, nil
	})
	if err != nil {
		return nil, err
	}
	values := map[string]string{}
	if err = json.Unmarshal(raw, &values); err != nil {
		return nil, err
	}
	s.localeBundles.add(digest, values, len(raw))
	return values, nil
}

func (s *Server) decorateExportTranslationNames(ctx context.Context, revisionID, locale string, items []map[string]any) error {
	canonical, valid := canonicalExportLocaleTag(locale)
	if !valid || len(items) == 0 {
		return nil
	}
	locale = canonical
	needed := false
	for _, item := range items {
		if key, _ := item["translationKey"].(string); strings.TrimSpace(key) != "" {
			needed = true
			break
		}
	}
	if !needed {
		return nil
	}
	values, err := s.loadExportLocaleBundle(ctx, revisionID, locale)
	if err != nil {
		return err
	}
	for _, item := range items {
		translationKey, _ := item["translationKey"].(string)
		name := strings.TrimSpace(values[translationKey])
		if name == "" {
			continue
		}
		names, _ := item["names"].(map[string]any)
		if names == nil {
			switch current := item["names"].(type) {
			case map[string]string:
				names = make(map[string]any, len(current)+1)
				for key, value := range current {
					names[key] = value
				}
			default:
				names = map[string]any{}
			}
		}
		names[locale] = name
		item["names"] = names
	}
	return nil
}

// Values are immutable and shared only after rechecking the live file binding.
type exportLocaleCache struct {
	mu      sync.Mutex
	entries map[string]map[string]string
	bytes   int
}

func (c *exportLocaleCache) get(digest string) map[string]string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.entries[digest]
}
func (c *exportLocaleCache) add(digest string, m map[string]string, n int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries[digest] != nil {
		return
	}
	size := n + len(m)*80
	if size > 64<<20 {
		return
	}
	if c.entries == nil || c.bytes+size > 64<<20 || len(c.entries) >= 32 {
		c.entries = map[string]map[string]string{}
		c.bytes = 0
	}
	c.entries[digest] = m
	c.bytes += size
}
func (s *Server) writeTranslatedExportPage(w http.ResponseWriter, r *http.Request, revisionID, locale string, payload []byte) {
	// Cache the page independently from the revocable dictionary.
	var page struct {
		Data struct {
			Items  []map[string]any `json:"items"`
			Total  int              `json:"total"`
			Limit  int              `json:"limit"`
			Offset int              `json:"offset"`
		} `json:"data"`
	}
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.UseNumber()
	if decoder.Decode(&page) != nil || s.decorateExportTranslationNames(r.Context(), revisionID, locale, page.Data.Items) != nil {
		writeError(w, 500, "failed to read translated entries")
		return
	}
	setPublicCacheControlIfAllowed(w, "private, no-cache, must-revalidate")
	writeJSON(w, http.StatusOK, page.Data)
}
