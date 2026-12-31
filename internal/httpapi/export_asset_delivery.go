package httpapi

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	maxExportResponseBytes = 16 << 20
	exportRAMThreshold     = 256 << 10
	exportImmutableCache   = "public, max-age=31536000, immutable"
)

// Bound simultaneous storage GETs separately from the larger typed DB payloads.
var (
	exportObjectSlots   = make(chan struct{}, 24)
	exportDocumentSlots = make(chan struct{}, 3)
)

func takeExportSlot(w http.ResponseWriter, r *http.Request, slots chan struct{}) bool {
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	select {
	case slots <- struct{}{}:
		return true
	case <-r.Context().Done():
		return false
	case <-timer.C:
		writeAPIError(w, 503, "EXPORT_ASSET_BUSY", "asset delivery busy", 2, nil)
		return false
	}
}

func (s *Server) serveVerifiedExport(w http.ResponseWriter, r *http.Request, body io.ReadCloser, mime string, size int64, digest string, authorize func() bool) {
	if size <= 0 || size > maxExportResponseBytes {
		body.Close()
		writeError(w, 413, "invalid asset size")
		return
	}
	// Verify before sending: a truncated or replaced object must never enter
	// an immutable cache. Spool larger assets to a private temporary file.
	var memory bytes.Buffer
	var sink io.Writer = &memory
	var source io.Reader = &memory
	var tmp *os.File
	if size > exportRAMThreshold {
		var err error
		tmp, err = os.CreateTemp("", "mcmods-asset-*")
		if err != nil {
			body.Close()
			writeError(w, 503, "asset buffer unavailable")
			return
		}
		defer os.Remove(tmp.Name())
		defer tmp.Close()
		sink, source = tmp, tmp
	} else {
		memory.Grow(int(size) + 1)
	}
	hash := sha256.New()
	n, err := io.Copy(io.MultiWriter(sink, hash), io.LimitReader(body, size+1))
	closeErr := body.Close()
	if err != nil || closeErr != nil || n != size || hex.EncodeToString(hash.Sum(nil)) != digest {
		w.Header().Set("Cache-Control", "private, no-store")
		writeError(w, 502, "invalid export asset")
		return
	}
	if tmp != nil {
		if _, err = tmp.Seek(0, io.SeekStart); err != nil {
			writeError(w, 503, "asset buffer unavailable")
			return
		}
	}
	if r.Context().Err() != nil || !authorize() {
		return
	}
	if err = s.commitRequestActivity(r); err != nil {
		writeError(w, 500, "failed to persist download activity")
		return
	}
	writeExportResponse(w, r, mime, digest, size, source)
}

func exportNotModified(r *http.Request, digest string) bool {
	tag := strconv.Quote(digest)
	for _, field := range r.Header.Values("If-None-Match") {
		for _, candidate := range strings.Split(field, ",") {
			candidate = strings.TrimSpace(candidate)
			if candidate == "*" || strings.TrimPrefix(candidate, "W/") == tag {
				return true
			}
		}
	}
	return false
}

func writeCheckedExportBytes(w http.ResponseWriter, r *http.Request, mime, digest string, data []byte) {
	writeExportResponse(w, r, mime, digest, int64(len(data)), bytes.NewReader(data))
}

func writeExportResponse(w http.ResponseWriter, r *http.Request, mime, digest string, size int64, source io.Reader) {
	h := w.Header()
	cache := exportImmutableCache
	// Catalog aliases can be rebound by a later publication.
	if strings.HasPrefix(r.URL.Path, "/api/v1/catalog/") {
		cache = "public, max-age=300, must-revalidate"
	}
	setPublicCacheControlIfAllowed(w, cache)
	h.Set("ETag", strconv.Quote(digest))
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cross-Origin-Resource-Policy", "same-site")
	h.Set("Content-Type", mime)
	if exportNotModified(r, digest) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	h.Set("Content-Length", strconv.FormatInt(size, 10))
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return
	}
	// net/http sees a short Content-Length on write failure, so a disconnected
	// client cannot cause a partial success to be reused as a complete body.
	_, _ = io.Copy(w, io.LimitReader(source, size))
}
