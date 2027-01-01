package httpapi

import (
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

const maxIconRecord = 2*maxEmbeddedIconEncodedBytes + 65536

type embeddedCatalogReader interface {
	io.Reader
	io.ReaderAt
	io.Seeker
}
type iconExtent struct{ offset, length int64 }
type embeddedCatalogIndex struct {
	format, source string
	entries        []embeddedIconCatalogEntry
	extents        []iconExtent
	icons          map[string]*zip.File
}

func normalizeEmbeddedEntry(e *embeddedIconCatalogEntry, source string) {
	if source == irrImportSource {
		normalizeIRRCatalogEntry(e)
	}
	e.RegisterName = strings.ToLower(strings.TrimSpace(e.RegisterName))
	e.Type = strings.ToLower(strings.TrimSpace(e.Type))
	if source == iconRendererImportSource {
		normalizeIconRendererCatalogEntry(e)
	}
}

// Frame each object before decoding it. json.Decoder alone may grow to the
// entire catalog for a single malformed string. Keep offsets, not Base64.
func indexEmbeddedCatalog(ctx context.Context, r embeddedCatalogReader, source string) (*embeddedCatalogIndex, error) {
	source = normalizeEmbeddedIconImportSource(source)
	if source == "" {
		return nil, errors.New("unsupported embedded icon catalog importer")
	}
	if _, err := r.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	index := &embeddedCatalogIndex{format: "jsonl", source: source}
	b := bufio.NewReaderSize(r, 64<<10)
	var pos int64
	if head, _ := b.Peek(3); bytes.Equal(head, []byte{239, 187, 191}) {
		b.Discard(3)
		pos = 3
	}
	lineNumber := 1
	next := func() (byte, bool, error) {
		line := false
		for {
			c, err := b.ReadByte()
			if err != nil {
				return 0, line, err
			}
			pos++
			if c == '\n' {
				lineNumber++
				line = true
			}
			if c != ' ' && c != '\r' && c != '\t' && c != '\n' {
				return c, line, nil
			}
		}
	}
	c, _, err := next()
	if err == io.EOF {
		return nil, catalogImportInputMessage("catalog import is empty")
	}
	array := c == '['
	if array {
		index.format = "json-array"
		c, _, err = next()
	}
	diagnostic := func(err error) error {
		if array {
			return withCatalogImportHint(fmt.Errorf("decode catalog JSON array: %w", err), "Check the JSON catalog array.")
		}
		return withCatalogImportHint(fmt.Errorf("decode catalog JSON line %d: %w", lineNumber, err), fmt.Sprintf("Check the catalog JSON on line %d.", lineNumber))
	}
	seen := map[string]int{}
	retained := 0
	var raw []byte
	for count := 1; ; count++ {
		if err := context.Cause(ctx); err != nil {
			return nil, err
		}
		if array && c == ']' {
			_, _, err = next()
			if err != io.EOF {
				return nil, errors.New("trailing catalog data")
			}
			break
		}
		if !array && err == io.EOF {
			break
		}
		if count > maxExportFileCount {
			return nil, catalogImportInputMessage("catalog import contains too many entries")
		}
		if c == 'n' {
			return nil, withCatalogImportHint(fmt.Errorf("entry %d has invalid registerName %q", count, ""), fmt.Sprintf("entry %d has invalid registerName", count))
		}
		if err != nil || c != '{' {
			return nil, diagnostic(errors.New("expected catalog object"))
		}
		start := pos - 1
		raw = append(raw[:0], c)
		depth := 1
		quoted, escaped := false, false
		for depth > 0 {
			c, err = b.ReadByte()
			if err != nil {
				return nil, diagnostic(errors.New("unexpected end of JSON input"))
			}
			pos++
			if len(raw) >= maxIconRecord || (!array && c == '\n') {
				return nil, catalogImportInputMessage("invalid or oversized catalog record")
			}
			raw = append(raw, c)
			if escaped {
				escaped = false
				continue
			}
			if quoted && c == '\\' {
				escaped = true
				continue
			}
			if c == '"' {
				quoted = !quoted
				continue
			}
			if !quoted {
				if c == '{' {
					depth++
				}
				if c == '}' {
					depth--
				}
			}
		}
		var e embeddedIconCatalogEntry
		if err = json.Unmarshal(raw, &e); err != nil {
			return nil, diagnostic(err)
		}
		if len(e.OreDictList) > 32768 || strings.Count(e.OreDictList, ",") >= 256 || len(e.Mod)+len(e.CreativeTabName)+len(e.IRREnglishName)+len(e.Type) > 4096 {
			return nil, catalogImportInputMessage("icon metadata exceeds limit")
		}
		for _, v := range parseEmbeddedIconOreDictionary(e.OreDictList) {
			if len(v) > 256 {
				return nil, catalogImportInputMessage("dictionary value exceeds limit")
			}
		}
		retained += 512 + len(e.RegisterName) + len(e.Type) + len(e.OreDictList) + len(e.Mod) + len(e.CreativeTabName) + len(e.IRREnglishName) + len(e.Name) + len(e.EnglishName)
		if retained > 32<<20 {
			return nil, catalogImportInputMessage("icon metadata budget exceeded")
		}
		normalizeEmbeddedEntry(&e, source)
		if len(e.RegisterName) > 1024 || !validExportResourceID(e.RegisterName) {
			return nil, withCatalogImportHint(fmt.Errorf("entry %d has invalid registerName %q", count, e.RegisterName), fmt.Sprintf("entry %d has invalid registerName", count))
		}
		if e.Type != "item" && e.Type != "block" && (e.Type != "entity" || source != irrImportSource && source != iconRendererImportSource) {
			return nil, withCatalogImportHint(fmt.Errorf("entry %d has unsupported type %q", count, e.Type), fmt.Sprintf("entry %d has unsupported type", count))
		}
		key := e.Type + "\x00" + e.RegisterName
		if len(e.Name)+len(e.EnglishName) > 4096 {
			return nil, catalogImportInputMessage("icon name too long")
		}
		if i, ok := seen[key]; ok {
			if source != irrImportSource {
				return nil, catalogImportInputMessage(fmt.Sprintf("entry %d duplicates an earlier resource", count))
			}
			if len(index.entries[i].IRRVariants) >= 64 {
				return nil, catalogImportInputMessage("too many entries for one icon")
			}
			index.entries[i].IRRVariants = append(index.entries[i].IRRVariants, irrCatalogVariant(e))
		} else {
			if strings.TrimSpace(e.SmallIcon) == "" && strings.TrimSpace(e.LargeIcon) == "" && (e.Type != "entity" || source != irrImportSource) {
				return nil, catalogImportInputMessage(fmt.Sprintf("entry %d has no icon", count))
			}
			seen[key] = len(index.entries)
			slim := embeddedIconCatalogEntry{RegisterName: e.RegisterName, Type: e.Type}
			if source == irrImportSource {
				slim.IRRVariants = []embeddedIconIRRVariant{irrCatalogVariant(e)}
			}
			index.entries = append(index.entries, slim)
			index.extents = append(index.extents, iconExtent{start, pos - start})
		}
		var line bool
		c, line, err = next()
		if array && c != ']' {
			if c != ',' {
				return nil, errors.New("missing catalog separator")
			}
			c, _, err = next()
			if c == ']' {
				return nil, errors.New("trailing comma")
			}
		}
		if !array && err == nil && !line {
			return nil, errors.New("expected newline")
		}
	}
	if len(index.entries) == 0 {
		return nil, catalogImportInputMessage("catalog import contains no entries")
	}
	return index, nil
}

func (idx *embeddedCatalogIndex) batch(r io.ReaderAt, start int) ([]embeddedIconCatalogEntry, error) {
	if idx.source == iconExporterImportSource {
		return idx.iconExporterBatch(start)
	}
	var entries []embeddedIconCatalogEntry
	var total int64
	for i := start; i < len(idx.entries) && len(entries) < embeddedIconImportBatch; i++ {
		x := idx.extents[i]
		if total+x.length > maxExportWriteBatchBytes {
			break
		}
		var e embeddedIconCatalogEntry
		if err := json.NewDecoder(io.NewSectionReader(r, x.offset, x.length)).Decode(&e); err != nil {
			return nil, err
		}
		normalizeEmbeddedEntry(&e, idx.source)
		if e.RegisterName != idx.entries[i].RegisterName || e.Type != idx.entries[i].Type {
			return nil, errors.New("icon index mismatch")
		}
		e.IRRVariants = idx.entries[i].IRRVariants
		entries = append(entries, e)
		total += x.length
	}
	return entries, nil
}
