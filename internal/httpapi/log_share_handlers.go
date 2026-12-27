package httpapi

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	aliyunoss "github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss"
	"github.com/jackc/pgx/v5"
	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/transform"
)

const (
	logRedactionVersion    = 4
	maxLogSanitizedBytes   = 2 * maxLogSourceBytes
	maxLogSanitizedBatch   = 2 * maxLogUncompressed
	maxLogSourceBytes      = int64(20 << 20)
	maxLogUncompressed     = int64(100 << 20)
	maxLogArchiveFiles     = 200
	maxLogArchiveDepth     = 12
	maxLogCompressionRatio = 200
	maxPasteLogRunes       = 1_000_000
)

type logShareEntryWrite struct {
	stagePath                         string
	Name, ContentType, Text, Checksum string
	Size, Lines                       int64
}

type createPasteLogShareRequest struct {
	Preview       bool   `json:"preview,omitempty"`
	Title         string `json:"title"`
	Content       string `json:"content"`
	RetentionDays int    `json:"retentionDays"`
}

type createFileLogSharesRequest struct {
	Preview       bool     `json:"preview,omitempty"`
	FileIDs       []string `json:"fileIds"`
	RetentionDays int      `json:"retentionDays"`
}

var logRedactionRules = []struct {
	name    string
	pattern *regexp.Regexp
}{
	{"authorization", regexp.MustCompile(`(?im)(authorization\s*:\s*(?:bearer|basic)\s+)[^\s]+`)},
	{"secret_field", regexp.MustCompile(`(?im)((?:^|[^?&a-z0-9_])["']?\b(?:api[_-]?key|access[_-]?token|refresh[_-]?token|session[_-]?token|client[_-]?secret|password|passwd|redis[_-]?password|nats[_-]?(?:token|creds))\b["']?\s*[:=]\s*)("(?:\\.|[^"\\])*"|'(?:\\.|[^'\\])*'|[^\s,;}\]]+)`)},
	{"connection_userinfo", regexp.MustCompile(`(?i)((?:postgres(?:ql)?|mysql|redis|rediss|nats)://)[^/@\s]+@`)},
	{"jwt", regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\b`)},
	{"github_token", regexp.MustCompile(`\b(?:gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{30,})\b`)},
	{"discord_token", regexp.MustCompile(`\b[A-Za-z0-9_-]{20,}\.[A-Za-z0-9_-]{5,}\.[A-Za-z0-9_-]{20,}\b`)},
	{"email", regexp.MustCompile(`\b[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,63}\b`)},
	{"phone", regexp.MustCompile(`\b(?:\+?86[- ]?)?1[3-9]\d{9}\b`)},
	{"ipv4", regexp.MustCompile(`\b(?:25[0-5]|2[0-4]\d|1?\d?\d)(?:\.(?:25[0-5]|2[0-4]\d|1?\d?\d)){3}\b`)},
	{"ipv6", regexp.MustCompile(`(?i)\b(?:[0-9a-f]{1,4}:){2,7}[0-9a-f]{0,4}\b`)},
	{"mac", regexp.MustCompile(`(?i)\b(?:[0-9a-f]{2}[:-]){5}[0-9a-f]{2}\b`)},
	{"windows_home", regexp.MustCompile(`(?i)([A-Z]:\\Users\\)[^\\\r\n]+`)},
	{"unix_home", regexp.MustCompile(`(?m)(/(?:home|Users)/)[^/\s]+`)},
	{"url_secret", regexp.MustCompile(`(?i)([?&](?:token|api[_-]?key|key|secret|password|passwd|redis[_-]?password|nats[_-]?(?:token|creds)|client[_-]?secret|access[_-]?token|refresh[_-]?token|session[_-]?(?:token|id)|code|state|signature|sig|x-amz-signature|x-goog-signature)=)[^&#\s]+`)},
	{"cookie", regexp.MustCompile(`(?im)(cookie\s*:\s*)[^\r\n]+`)},
}

func redactLogText(input string) (string, map[string]int) {
	input = strings.ToValidUTF8(input, "�")
	input = stripANSIControlSequences(input)
	counts := make(map[string]int)
	for _, rule := range logRedactionRules {
		if rule.pattern.NumSubexp() == 0 {
			input = rule.pattern.ReplaceAllStringFunc(input, func(value string) string {
				if value != "❄" {
					counts[rule.name]++
				}
				return "❄"
			})
			continue
		}
		var out strings.Builder
		pos := 0
		// Keep only one match in memory, even on a 40 MiB credential dump.
		for scan := 0; scan < len(input); {
			idx := rule.pattern.FindStringSubmatchIndex(input[scan:])
			if idx == nil {
				break
			}
			for j := range idx {
				if idx[j] >= 0 {
					idx[j] += scan
				}
			}
			scan = idx[1]
			replacement := input[idx[2]:idx[3]] + "❄"
			if rule.name == "connection_userinfo" {
				replacement += "@"
			}
			if rule.name == "secret_field" && idx[4] >= 0 {
				if quote := input[idx[4]]; quote == '"' || quote == '\'' {
					replacement = input[idx[2]:idx[3]] + string(quote) + "❄" + string(quote)
				}
			}
			if input[idx[0]:idx[1]] == replacement {
				continue
			}
			out.WriteString(input[pos:idx[0]])
			out.WriteString(replacement)
			pos = idx[1]
			counts[rule.name]++
		}
		if pos > 0 {
			out.WriteString(input[pos:])
			input = out.String()
		}
	}
	return input, counts
}

var ansiControlSequence = regexp.MustCompile(`\x1b(?:\[[0-?]*[ -/]*[@-~]|\][^\x07]*(?:\x07|\x1b\\))`)

func stripANSIControlSequences(value string) string {
	value = ansiControlSequence.ReplaceAllString(value, "")
	return strings.Map(func(character rune) rune {
		if character == '\n' || character == '\r' || character == '\t' || character >= 0x20 {
			return character
		}
		return -1
	}, value)
}

func (s *Server) createPasteLogShare(w http.ResponseWriter, r *http.Request) {
	var request createPasteLogShareRequest
	if decodeJSON(r, &request) != nil {
		writeError(w, http.StatusBadRequest, "日志请求格式不正确")
		return
	}
	request.Content = strings.TrimSpace(request.Content)
	if request.Content == "" || utf8.RuneCountInString(request.Content) > maxPasteLogRunes {
		writeError(w, http.StatusBadRequest, "日志内容为空或超过大小限制")
		return
	}
	expiresAt, err := logShareExpiry(time.Now(), request.RetentionDays)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	sanitized, counts := redactLogText(request.Content)
	entry := makeLogShareEntry("pasted.log", "text/plain; charset=utf-8", sanitized)
	if request.Preview {
		skipRequestActivity(r)
		writeJSON(w, 200, logMetadataPreview(request.Title, "", counts, []logShareEntryWrite{entry}, nil))
		return
	}
	claims := currentClaims(r)
	result, err := s.persistReadyLogShare(r.Context(), claims.Subject, "paste", 0, request.Title, "", expiresAt, counts, []logShareEntryWrite{entry})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "保存脱敏日志失败")
		return
	}
	s.writeAppLog(context.Background(), "user_interaction", "info", "log_share.create", result["publicCode"].(string), claims.Subject, r, http.StatusCreated, 0, map[string]any{"sourceType": "paste"})
	writeJSON(w, http.StatusCreated, result)
}

func (s *Server) createFileLogShares(w http.ResponseWriter, r *http.Request) {
	var request createFileLogSharesRequest
	if decodeJSON(r, &request) != nil || len(request.FileIDs) == 0 || len(request.FileIDs) > 10 {
		writeError(w, http.StatusBadRequest, "请选择 1 至 10 个日志文件")
		return
	}
	expiresAt, err := logShareExpiry(time.Now(), request.RetentionDays)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	items, err := s.createFileLogShareBatch(r, request.FileIDs, expiresAt, request.Preview)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "LOG_SHARE_BATCH_PERSIST_FAILED", "保存脱敏日志及活动失败，请稍后重试", 0, nil)
		return
	}
	writeJSON(w, http.StatusMultiStatus, map[string]any{"items": items})
}

func (s *Server) readLogOSSObject(ctx context.Context, objectKey string, expectedSize int64, expectedDigest string) ([]byte, error) {
	client, cfg, err := s.ossClient(ctx)
	if err != nil {
		return nil, errors.New("对象存储暂时不可用")
	}
	return readLogObject(ctx, client, cfg, objectKey, expectedSize, expectedDigest)
}
func (s *Server) batchLogReader() logSourceReader {
	var client *aliyunoss.Client
	var cfg ossConfigPayload
	return func(ctx context.Context, key string, size int64, digest string) ([]byte, error) {
		var err error
		if client != nil && s.cfg.OSSGate != nil {
			if h := s.cfg.OSSGate.Health(); h.State != "ready" || h.Revision != cfg.revision {
				client = nil
			}
		}
		if client == nil {
			client, cfg, err = s.ossClient(ctx)
			if err != nil {
				return nil, errors.New("对象存储暂时不可用")
			}
		}
		return readLogObject(ctx, client, cfg, key, size, digest)
	}
}
func readLogObject(ctx context.Context, client *aliyunoss.Client, cfg ossConfigPayload, objectKey string, expectedSize int64, expectedDigest string) ([]byte, error) {
	result, err := client.GetObject(ctx, &aliyunoss.GetObjectRequest{Bucket: aliyunoss.Ptr(cfg.Bucket), Key: aliyunoss.Ptr(objectKey)})
	if err != nil {
		return nil, errors.New("读取日志文件失败")
	}
	defer result.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(result.Body, maxLogSourceBytes+1))
	if err != nil || int64(len(raw)) > maxLogSourceBytes || int64(len(raw)) != expectedSize {
		return nil, errors.New("日志文件大小校验失败")
	}
	if expectedDigest != "" {
		digest := sha256.Sum256(raw)
		if hex.EncodeToString(digest[:]) != expectedDigest {
			return nil, errors.New("日志文件摘要校验失败")
		}
	}
	return raw, nil
}

// Count all advertised bytes (including filtered entries) before opening any
// member. One budget covers the entire request, including plain text files.
type skippedLogEntry struct {
	Index  int    `json:"index"`
	Reason string `json:"reason"`
}
type logExpansionBudget struct {
	preview   bool
	sanitized int64
	skipped   []skippedLogEntry
	bytes     uint64
	entries   int
}

func (b *logExpansionBudget) charge(size uint64) error {
	limit, err := tempLimit("TMP_MAX_EXPANDED_BYTES", maxLogUncompressed)
	if err != nil {
		return err
	}
	limit = min(limit, maxLogUncompressed)
	if b.entries >= maxLogArchiveFiles || b.bytes > uint64(limit) || size > uint64(limit)-b.bytes {
		return errors.New("log batch expansion budget exceeded")
	}
	b.entries++
	b.bytes += size
	return nil
}

func (b *logExpansionBudget) sanitizeLogFile(name, contentType string, raw []byte) ([]logShareEntryWrite, map[string]int, error) {
	b.skipped = nil
	extension := strings.ToLower(filepath.Ext(filepath.Base(name)))
	switch extension {
	case ".log", ".txt":
		if err := b.charge(uint64(len(raw))); err != nil {
			return nil, nil, err
		}
		text, err := decodeLogText(raw)
		if err != nil {
			return nil, nil, err
		}
		sanitized, counts := redactLogText(text)
		if err = b.chargeSanitized(sanitized); err != nil {
			return nil, nil, err
		}
		return []logShareEntryWrite{makeLogShareEntry(filepath.Base(name), "text/plain; charset=utf-8", sanitized)}, counts, nil
	case ".zip":
		if len(raw) < 4 || !bytes.Equal(raw[:4], []byte{'P', 'K', 3, 4}) || !(strings.Contains(strings.ToLower(contentType), "zip") || strings.Contains(strings.ToLower(contentType), "octet-stream")) {
			return nil, nil, errors.New("文件不是有效 ZIP")
		}
		return b.sanitizeLogZip(raw)
	default:
		return nil, nil, errors.New("仅支持 .zip、.log 和 .txt")
	}
}

func sanitizeLogZip(raw []byte) ([]logShareEntryWrite, map[string]int, error) {
	return new(logExpansionBudget).sanitizeLogZip(raw)
}

func (b *logExpansionBudget) sanitizeLogZip(raw []byte) ([]logShareEntryWrite, map[string]int, error) {
	archive, err := boundedZIP(context.Background(), bytes.NewReader(raw), int64(len(raw)), maxLogArchiveFiles)
	if err != nil || len(archive.File) > maxLogArchiveFiles {
		return nil, nil, errors.New("ZIP 无效或文件数量过多")
	}
	if err = checkArchiveExpansion(archive.File); err != nil {
		return nil, nil, err
	}
	for _, file := range archive.File {
		if err = b.charge(file.UncompressedSize64); err != nil {
			return nil, nil, err
		}
	}
	entries := make([]logShareEntryWrite, 0, len(archive.File))
	counts := map[string]int{}
	seenNames := make(map[string]struct{}, len(archive.File))
	var total int64
	for index, file := range archive.File {
		clean, safePath := portableArchiveEntryName(file.Name, maxLogArchiveDepth)
		unsafeMode := file.Mode() & (os.ModeSymlink | os.ModeDevice | os.ModeCharDevice | os.ModeNamedPipe | os.ModeSocket)
		if !safePath || unsafeMode != 0 {
			return nil, nil, errors.New("ZIP 包含不安全路径或符号链接")
		}
		if file.Flags&0x1 != 0 {
			return nil, nil, errors.New("不支持加密 ZIP")
		}
		if file.FileInfo().IsDir() {
			continue
		}
		nameKey := portableArchiveKey(clean)
		if _, duplicate := seenNames[nameKey]; duplicate {
			return nil, nil, errors.New("ZIP 包含重复文件名")
		}
		seenNames[nameKey] = struct{}{}
		if strings.EqualFold(filepath.Ext(clean), ".zip") {
			return nil, nil, errors.New("不支持嵌套 ZIP")
		}
		extension := strings.ToLower(filepath.Ext(clean))
		if !logVisibleExtensions[extension] {
			b.skipped = append(b.skipped, skippedLogEntry{index, "non_text"})
			continue
		}
		if file.UncompressedSize64 > uint64(maxLogSourceBytes) || file.CompressedSize64 > uint64(maxLogSourceBytes) {
			return nil, nil, errors.New("ZIP 文件大小超过安全限制")
		}
		uncompressed := int64(file.UncompressedSize64)
		compressed := max(int64(file.CompressedSize64), 1)
		if uncompressed > maxLogSourceBytes || uncompressed > compressed*maxLogCompressionRatio {
			return nil, nil, errors.New("ZIP 文件大小或压缩比超过安全限制")
		}
		total += uncompressed
		if total > maxLogUncompressed {
			return nil, nil, errors.New("ZIP 解压总大小超过安全限制")
		}
		reader, openErr := file.Open()
		if openErr != nil {
			return nil, nil, errors.New("ZIP 条目无法读取")
		}
		data, readErr := io.ReadAll(io.LimitReader(reader, maxLogSourceBytes+1))
		reader.Close()
		if readErr != nil || int64(len(data)) != uncompressed {
			return nil, nil, errors.New("ZIP 条目读取不完整")
		}
		text, decodeErr := decodeLogText(data)
		if decodeErr != nil {
			b.skipped = append(b.skipped, skippedLogEntry{index, "decode_failed"})
			continue
		}
		sanitized, entryCounts := redactLogText(text)
		if err = b.chargeSanitized(sanitized); err != nil {
			return nil, nil, err
		}
		for key, count := range entryCounts {
			counts[key] += count
		}
		entry := makeLogShareEntry(clean, mime.TypeByExtension(extension), sanitized)
		entry.Name = clean
		entries = append(entries, entry)
	}
	if len(entries) == 0 {
		return nil, nil, errors.New("ZIP 中没有可安全分享的文本日志")
	}
	return entries, counts, nil
}

func decodeLogText(raw []byte) (string, error) {
	if bytes.IndexByte(raw, 0) >= 0 {
		return "", errors.New("日志包含二进制内容")
	}
	if utf8.Valid(raw) {
		return string(raw), nil
	}
	decoded, _, err := transform.Bytes(simplifiedchinese.GBK.NewDecoder(), raw)
	if err != nil || !utf8.Valid(decoded) || bytes.Contains(decoded, []byte("�")) {
		return "", errors.New("日志编码不受支持")
	}
	return string(decoded), nil
}

func makeLogShareEntry(name, contentType, text string) logShareEntryWrite {
	digest := sha256.Sum256([]byte(text))
	return logShareEntryWrite{Name: filepath.Base(name), ContentType: contentType, Text: text,
		Checksum: hex.EncodeToString(digest[:]), Size: int64(len(text)), Lines: int64(strings.Count(text, "\n") + 1)}
}

func (s *Server) persistReadyLogShare(ctx context.Context, ownerID int64, sourceType string, sourceFileID int64, title, originalName string, expiresAt time.Time, counts map[string]int, entries []logShareEntryWrite) (map[string]any, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	result, err := persistReadyLogShareTx(ctx, tx, ownerID, sourceType, sourceFileID, nil, title, originalName, expiresAt, counts, entries)
	if err != nil {
		return nil, err
	}
	if err = tx.Commit(ctx); err != nil {
		return nil, err
	}
	return result.response, nil
}

func persistReadyLogShareTx(ctx context.Context, tx pgx.Tx, ownerID int64, sourceType string, sourceFileID int64, commentScopeID *int64, title, originalName string, expiresAt time.Time, counts map[string]int, entries []logShareEntryWrite, skips ...[]skippedLogEntry) (publishedLogShare, error) {
	code, err := randomLogShareCode()
	if err != nil {
		return publishedLogShare{}, err
	}
	var shareID int64
	var owner, sourceFile any
	if ownerID > 0 {
		owner = ownerID
	}
	if sourceFileID > 0 {
		sourceFile = sourceFileID
	}
	var skipped []skippedLogEntry
	if len(skips) > 0 {
		skipped = skips[0]
	}
	title, originalName, entries = publicLogNames(title, originalName, entries)
	var createdAt time.Time
	err = tx.QueryRow(ctx, `insert into log_shares(public_code,owner_user_id,source_type,source_file_id,comment_scope_id,title,original_name,status,redaction_version,redaction_applied_version,redaction_counts,expires_at,skipped_entries)
 values($1,$2,$3,$4,$5,$6,$7,'ready',$8,$8,$9,$10,$11) returning id,created_at,expires_at`, code, owner, sourceType, sourceFile, commentScopeID, title, originalName, logRedactionVersion, counts, expiresAt, append([]skippedLogEntry{}, skipped...)).Scan(&shareID, &createdAt, &expiresAt)
	if err != nil {
		return publishedLogShare{}, err
	}
	metadata := publicLogShareResponse{PublicCode: code, SourceType: sourceType, Title: title, OriginalName: originalName, Status: "ready", RedactionVersion: logRedactionVersion, RedactionCounts: counts, CreatedAt: createdAt, ExpiresAt: expiresAt, Downloadable: sourceType == "file"}
	var total int64
	for i, e := range entries {
		total += e.Size
		if e.Size > maxLogSanitizedBytes || total > maxLogSanitizedBatch || (e.stagePath == "" && e.Size != int64(len(e.Text))) {
			return publishedLogShare{}, errors.New("sanitized log size invalid")
		}
		metadata.Entries = append(metadata.Entries, e.metadata(i))
	}
	if _, err = encodeLogMetadata(metadata); err != nil {
		return publishedLogShare{}, err
	}
	for i, entry := range entries {
		if entry.stagePath != "" {
			staged := preparedFileLogShare{Entries: []logShareEntryWrite{entry}, TextPaths: []string{entry.stagePath}}
			loaded, e := staged.loadEntries(ctx)
			if e != nil {
				return publishedLogShare{}, e
			}
			entry = loaded[0]
		}
		if _, err = tx.Exec(ctx, `insert into log_share_entries(log_share_id,entry_index,original_name,safe_display_name,content_type,sanitized_text,byte_size,line_count,checksum,applied_version) values($1,$2,$3,$3,$4,$5,$6,$7,$8,$9)`, shareID, i, entry.Name, entry.ContentType, entry.Text, entry.Size, entry.Lines, entry.Checksum, logRedactionVersion); err != nil {
			return publishedLogShare{}, err
		}
		if err = copyLogChunks(ctx, tx, shareID, i, []logShareEntryWrite{entry}); err != nil {
			return publishedLogShare{}, err
		}
	}
	return publishedLogShare{id: shareID, created: true, response: map[string]any{"publicCode": code, "url": "/log/s/" + code, "status": "ready", "expiresAt": expiresAt, "createdAt": createdAt,
		"redactionVersion": logRedactionVersion, "redactionCounts": counts, "entryCount": len(entries), "skippedCount": len(skipped), "skippedEntries": append([]skippedLogEntry{}, skipped...), "partial": len(skipped) > 0}}, nil
}

func (b *logExpansionBudget) chargeSanitized(text string) error {
	n := int64(len(text))
	if n > maxLogSanitizedBytes || b.sanitized+n > maxLogSanitizedBatch {
		return errors.New("清洗后的日志超过 UTF-8 大小限制")
	}
	b.sanitized += n
	return nil
}

func publicLogNames(title, name string, input []logShareEntryWrite) (string, string, []logShareEntryWrite) {
	title, _ = redactLogText(strings.TrimSpace(title))
	if name != "" {
		name = safeLogEntryName(filepath.Base(name), 0, false)
	}
	entries := slices.Clone(input)
	seen := map[string]bool{}
	for i, e := range entries {
		n := safeLogEntryName(e.Name, i, false)
		if seen[portableArchiveKey(n)] {
			n = safeLogEntryName(e.Name, i, true)
		}
		for seen[portableArchiveKey(n)] {
			n = "x-" + n
		}
		entries[i].Name = n
		entries[i].ContentType = truncateRunes(e.ContentType, 128)
		seen[portableArchiveKey(n)] = true
	}
	return truncateRunes(title, 200), name, entries
}

var logVisibleExtensions = stringSet(".zip", ".log", ".txt", ".json", ".cfg", ".properties", ".toml", ".yml", ".yaml", ".xml", ".md")

func safeLogEntryName(raw string, index int, force bool) string {
	ext := filepath.Ext(raw)
	if !logVisibleExtensions[strings.ToLower(ext)] {
		ext = ".log"
	}
	name, _ := redactLogText(raw)
	if valid, ok := portableArchiveEntryName(name, maxLogArchiveDepth); ok && !force && len(valid) <= 192 && filepath.Ext(valid) == ext {
		return valid
	}
	base, _ := redactLogText(strings.TrimSuffix(filepath.Base(raw), filepath.Ext(raw)))
	base = boundedAccessLogText(base, 128)
	suffix := fmt.Sprintf("-%03d-%s%s", index, sha256Hex([]byte(raw))[:12], ext)
	if safe, ok := portableArchiveEntryName(base+suffix, 0); ok {
		return safe
	}
	return "entry" + suffix
}

func (e logShareEntryWrite) metadata(index int) logShareEntryMetadata {
	return logShareEntryMetadata{Index: index, Name: e.Name, ContentType: e.ContentType, ByteSize: e.Size, Checksum: e.Checksum, LineCount: e.Lines}
}

func logMetadataPreview(title, name string, counts map[string]int, entries []logShareEntryWrite, skipped []skippedLogEntry) map[string]any {
	title, name, entries = publicLogNames(title, name, entries)
	metadata := make([]logShareEntryMetadata, len(entries))
	for i, e := range entries {
		metadata[i] = e.metadata(i)
	}
	return map[string]any{"preview": true, "title": title, "originalName": name, "entries": metadata,
		"redactionVersion": logRedactionVersion, "redactionCounts": counts, "skippedCount": len(skipped),
		"skippedEntries": append([]skippedLogEntry{}, skipped...), "partial": len(skipped) > 0}
}

func encodeLogMetadata(share publicLogShareResponse) ([]byte, error) {
	payload, err := json.Marshal(apiResponse{Data: share})
	if err != nil || len(payload)+1 > maxLogShareMetadataResponseBytes || len(share.Entries) == 0 || len(share.Entries) > maxLogArchiveFiles {
		return nil, fileLogShareConflict("日志分享元数据超过限制")
	}
	return payload, nil
}

func copyLogChunks(ctx context.Context, tx pgx.Tx, shareID int64, first int, entries []logShareEntryWrite) error {
	// Projection slices reference the already-validated text without a second
	// full-size rune array. Byte boundaries always fall at UTF-8 rune starts.
	var rows [][]any
	for i, e := range entries {
		part, start, n := 0, 0, 0
		for j := range e.Text {
			if n == maxLogShareChunkRunes {
				rows = append(rows, []any{shareID, first + i, part, e.Text[start:j]})
				start = j
				part++
				n = 0
			}
			n++
		}
		rows = append(rows, []any{shareID, first + i, part, e.Text[start:]})
	}
	_, err := tx.CopyFrom(ctx, pgx.Identifier{"log_share_chunks"}, []string{"log_share_id", "entry_index", "part", "body"}, pgx.CopyFromRows(rows))
	return err
}

func (s *Server) publicLogShare(w http.ResponseWriter, r *http.Request) {
	setPrivateLogShareReadHeaders(w)
	if !s.allowLogShareRead(w, r, "log-share-metadata", 30) {
		return
	}
	if len(r.URL.Query()) != 0 {
		writeAPIError(w, http.StatusBadRequest, "LOG_SHARE_METADATA_QUERY_INVALID", "log share metadata does not accept query parameters", 0, nil)
		return
	}
	share, _, err := s.loadLogShareMetadata(r.Context(), r.PathValue("code"), currentClaims(r))
	if err != nil {
		writeLogShareReadError(w, err)
		return
	}
	payload, err := encodeLogMetadata(share)
	if err != nil || len(payload)+1 > maxLogShareMetadataResponseBytes {
		writeAPIError(w, http.StatusRequestEntityTooLarge, "LOG_SHARE_METADATA_RESPONSE_BUDGET", "log share metadata exceeds response budget", 0, nil)
		return
	}
	writeJSONBytes(w, http.StatusOK, append(payload, '\n'))
}

var errLogShareGone = errors.New("log share gone")

func writeLogShareReadError(w http.ResponseWriter, err error) {
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "日志不存在或已失效")
		return
	}
	if errors.Is(err, errLogShareGone) {
		writeError(w, http.StatusGone, "日志已失效")
		return
	}
	writeAPIError(w, http.StatusServiceUnavailable, "LOG_SHARE_READ_UNAVAILABLE", "无法读取安全脱敏日志，请稍后重试", 1, nil)
}

func (s *Server) downloadLogShare(w http.ResponseWriter, r *http.Request) {
	setPrivateLogShareReadHeaders(w)
	release, ok := s.acquireLogShareBodyRead(w, r, "log-share-download", 5)
	if !ok {
		return
	}
	defer release()
	share, record, err := s.loadLogShareMetadata(r.Context(), r.PathValue("code"), currentClaims(r))
	if err != nil {
		writeLogShareReadError(w, err)
		return
	}
	if record.SourceType != "file" {
		writeError(w, http.StatusNotFound, "该日志不能下载")
		return
	}
	if !share.Downloadable {
		writeLogShareReadError(w, errors.New("sanitized log body unavailable"))
		return
	}
	name := record.OriginalName
	if strings.EqualFold(filepath.Ext(name), ".zip") || len(share.Entries) > 1 {
		if err = s.sendLogArchive(w, r, share, record); err != nil {
			writeLogShareReadError(w, err)
		}
		return
	}
	extension := strings.ToLower(filepath.Ext(name))
	if extension != ".log" && extension != ".txt" {
		extension = ".log"
	}
	var text string
	if err = s.db.QueryRow(r.Context(), `select sanitized_text from log_share_entries
		where log_share_id=$1 and entry_index=$2 and status='ready' and sanitized_text is not null and checksum=$3
 and exists(select from log_shares where id=$1 and status='ready' and expires_at>now() and deleted_at is null and greatest(redaction_version,redaction_applied_version)=$4)`, record.ID, share.Entries[0].Index, share.Entries[0].Checksum, record.RedactionVersion).Scan(&text); err != nil {
		writeError(w, http.StatusInternalServerError, "读取脱敏日志下载内容失败")
		return
	}
	if int64(len(text)) != share.Entries[0].ByteSize || len(share.Entries[0].Checksum) == 64 && sha256Hex([]byte(text)) != share.Entries[0].Checksum {
		writeLogShareReadError(w, errors.New("content changed"))
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Content-Disposition", contentDispositionAttachment(safeLogDownloadName(name, extension)))
	_, _ = io.WriteString(w, text)
}

func (s *Server) myLogShares(w http.ResponseWriter, r *http.Request) {
	claims := currentClaims(r)
	limit := boundedLimit(r.URL.Query().Get("limit"), 30, 100)
	if r.URL.Query().Has("offset") {
		writeError(w, 400, "use cursor")
		return
	}
	sourceType := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("sourceType")))
	if sourceType != "" && !stringSet("file", "paste")[sourceType] {
		writeError(w, http.StatusBadRequest, "invalid log source type")
		return
	}
	status := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("status")))
	if status != "" && !stringSet("processing", "ready", "failed", "expired")[status] {
		writeError(w, http.StatusBadRequest, "invalid log status")
		return
	}
	query := strings.TrimSpace(r.URL.Query().Get("q"))
	direction := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("direction")))
	if direction != "asc" {
		direction = "desc"
	}
	v := r.URL.Query()
	backward := v.Get("before") != ""
	if backward && v.Get("cursor") != "" {
		writeError(w, 400, "conflicting cursors")
		return
	}
	raw := v.Get("cursor")
	if backward {
		raw = v.Get("before")
	}
	v.Del("before")
	v.Del("cursor")
	v.Del("includeTotal")
	scope := sha256Hex([]byte(fmt.Sprint(claims.Subject) + ":" + v.Encode()))
	args := []any{claims.Subject, sourceType, status, query, time.Now()}
	const effectiveStatus = `case when status='ready' and expires_at<=$5 then 'expired' else status end`
	where := ` from log_shares where owner_user_id=$1 and deleted_at is null and ($2='' or source_type=$2) and ($3='' or ` + effectiveStatus + `=$3)
 and ($4='' or title ilike '%'||$4||'%' or original_name ilike '%'||$4||'%')`
	order, op := "desc", "<"
	if (direction == "asc") != backward {
		order, op = "asc", ">"
	}
	result := map[string]any{"limit": limit}
	if v := r.URL.Query().Get("includeTotal"); v == "true" {
		var total int64
		if err := s.db.QueryRow(r.Context(), "select count(*)"+where, args...).Scan(&total); err != nil {
			writeError(w, 500, "读取日志历史数量失败")
			return
		}
		result["total"] = total
	}
	if raw != "" {
		c, err := decodeLogPageCursor(raw, scope)
		if err != nil {
			writeError(w, 400, err.Error())
			return
		}
		args = append(args, c.CreatedAt, c.ID)
		where += " and (created_at,id)" + op + "($6,$7)"
	}
	args = append(args, limit+1)
	items, err := s.querySimpleRows(r, `select id,public_code,source_type,title,original_name,`+effectiveStatus+` as status,greatest(redaction_version,redaction_applied_version) as redaction_version,created_at,expires_at`+where+" order by created_at "+order+",id "+order+" limit $"+strconv.Itoa(len(args)), args...)
	if err != nil {
		writeError(w, 500, "读取日志历史失败")
		return
	}
	more := len(items) > limit
	if more {
		items = items[:limit]
	}
	if backward {
		slices.Reverse(items)
	}
	result["items"], result["hasMore"] = items, more
	if len(items) > 0 {
		cursor := func(i int) string {
			return encodeLogPageCursor(logPageCursor{Version: logPageCursorVersion, Scope: scope, CreatedAt: items[i]["created_at"].(time.Time), ID: items[i]["id"].(int64)})
		}
		if !backward && more || backward {
			result["nextCursor"] = cursor(len(items) - 1)
		}
		if backward && more || !backward && raw != "" {
			result["previousCursor"] = cursor(0)
		}
	}
	for _, i := range items {
		delete(i, "id")
	}
	writeJSON(w, 200, result)
}

func (s *Server) changeLogExpiry(w http.ResponseWriter, r *http.Request) {
	var req struct {
		RetentionDays int       `json:"retentionDays"`
		ExpiresAt     time.Time `json:"expiresAt"`
	}
	if decodeJSON(r, &req) != nil || req.RetentionDays <= 0 || req.ExpiresAt.IsZero() {
		writeError(w, 400, "invalid retention request")
		return
	}
	expires, err := logShareExpiry(time.Now(), req.RetentionDays)
	if err != nil {
		writeError(w, 400, err.Error())
		return
	}
	err = s.db.QueryRow(r.Context(), `update log_shares set expires_at=$4 where owner_user_id=$1 and public_code=$2 and expires_at=$3 and expires_at>now() and status='ready' and deleted_at is null and comment_scope_id is null returning expires_at`, currentClaims(r).Subject, r.PathValue("code"), req.ExpiresAt, expires).Scan(&expires)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, 409, "日志已失效、不可修改或期限已变化")
		return
	}
	if err != nil {
		writeError(w, 500, "更新日志有效期失败")
		return
	}
	writeJSON(w, 200, map[string]any{"expiresAt": expires})
}

func (s *Server) deleteLogShare(w http.ResponseWriter, r *http.Request) {
	claims := currentClaims(r)
	tag, err := s.db.Exec(r.Context(), `update log_shares set status='deleted',deleted_at=now(),title='',original_name=''
		where public_code=$1 and owner_user_id=$2 and deleted_at is null`, r.PathValue("code"), claims.Subject)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "删除日志分享失败")
		return
	}
	if tag.RowsAffected() == 0 {
		writeError(w, http.StatusNotFound, "日志分享不存在")
		return
	}
	s.writeAppLog(context.Background(), "user_interaction", "info", "log_share.delete", r.PathValue("code"), claims.Subject, r, http.StatusOK, 0, nil)
	writeJSON(w, http.StatusOK, map[string]bool{"deleted": true})
}

func logShareExpiry(now time.Time, days int) (time.Time, error) {
	if days == 0 {
		days = 30
	}
	expires := now.UTC().AddDate(0, 0, days)
	if days < 1 || days > 1096 || expires.After(now.UTC().AddDate(3, 0, 0)) {
		return time.Time{}, errors.New("保留时间必须在 1 天到 3 年之间")
	}
	return expires, nil
}

func randomLogShareCode() (string, error) {
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

func safeLogDownloadName(name, extension string) string {
	base := strings.TrimSuffix(filepath.Base(name), filepath.Ext(name))
	base = regexp.MustCompile(`[^\pL\pN._-]+`).ReplaceAllString(base, "_")
	if base == "" {
		base = "sanitized-log"
	}
	return base + "-sanitized" + extension
}

func contentDispositionAttachment(name string) string {
	value := mime.FormatMediaType("attachment", map[string]string{"filename": name})
	if value == "" {
		return "attachment"
	}
	return value
}

func jsonMarshal(value any) (string, error) {
	raw, err := json.Marshal(value)
	return string(raw), err
}

// Assemble a complete archive before sending headers. Each query releases its
// connection before compression; the slow reader holds only the disk reservation.
func (s *Server) sendLogArchive(w http.ResponseWriter, r *http.Request, share publicLogShareResponse, record logShareRecord) error {
	var size int64
	for _, e := range share.Entries {
		if e.ByteSize < 0 || e.ByteSize > maxLogSanitizedBytes {
			return errTempBudget
		}
		size += e.ByteSize
	}
	if size > maxLogSanitizedBatch {
		return errTempBudget
	}
	root, release, err := reserveTemp(size + (size >> 4) + int64(len(share.Entries))*4096 + 8192)
	if err != nil {
		return err
	}
	defer release()
	dir, err := newLogStage(root)
	if err != nil {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || !privateLogStage(dir, info) {
		return errors.New("private stage unavailable")
	}
	path := filepath.Join(dir, "sanitized.zip")
	defer func() {
		if now, e := os.Lstat(dir); e == nil && os.SameFile(info, now) && privateLogStage(dir, now) {
			if e = os.Remove(path); e == nil || errors.Is(e, os.ErrNotExist) {
				_ = os.Remove(dir)
			}
		}
	}()
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	zw := zip.NewWriter(f)
	names := map[string]bool{}
	for start := 0; start < len(share.Entries); {
		end := start
		var bytes int64
		var ids []int32
		var checks []string
		for end < len(share.Entries) && end-start < 32 {
			e := share.Entries[end]
			if end > start && bytes+e.ByteSize > 2<<20 {
				break
			}
			bytes += e.ByteSize
			ids = append(ids, int32(e.Index))
			checks = append(checks, e.Checksum)
			end++
		}
		rows, err := s.db.Query(r.Context(), `select e.sanitized_text from unnest($2::int[],$3::text[]) with ordinality p(idx,digest,pos)
 join log_share_entries e on e.log_share_id=$1 and e.entry_index=p.idx and e.checksum=p.digest
 join log_shares s on s.id=e.log_share_id
 where e.status='ready' and s.status='ready' and s.expires_at>now() and s.deleted_at is null
 and greatest(s.redaction_version,s.redaction_applied_version)=$4 order by p.pos`, record.ID, ids, checks, record.RedactionVersion)
		if err != nil {
			return err
		}
		bodies, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return err
		}
		if len(bodies) != end-start {
			return errors.New("log entries changed")
		}
		for i, e := range share.Entries[start:end] {
			body := bodies[i]
			name, ok := portableArchiveEntryName(e.Name, maxLogArchiveDepth)
			if !ok || names[portableArchiveKey(name)] {
				return errors.New("invalid export name")
			}
			names[portableArchiveKey(name)] = true
			if int64(len(body)) != e.ByteSize || e.Checksum != "" && sha256Hex([]byte(body)) != e.Checksum {
				return errors.New("log content changed")
			}
			part, err := zw.Create(name)
			if err != nil {
				return err
			}
			if _, err = io.WriteString(part, body); err != nil {
				return err
			}
		}
		start = end
	}
	if err = zw.Close(); err != nil {
		return err
	}
	n, err := f.Seek(0, io.SeekCurrent)
	if err != nil {
		return err
	}
	if _, err = f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	if _, err = s.loadLogShareRecord(r.Context(), record.PublicCode, currentClaims(r)); err != nil {
		return err
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Length", strconv.FormatInt(n, 10))
	w.Header().Set("Content-Disposition", contentDispositionAttachment(safeLogDownloadName(record.OriginalName, ".zip")))
	if _, err = io.CopyN(w, f, n); err != nil {
		panic(http.ErrAbortHandler)
	}
	return nil
}
