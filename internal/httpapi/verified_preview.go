package httpapi

import (
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	aliyunoss "github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss"
)

type verifiedPreview struct {
	key, kind, hash, bucket, endpoint, region string
	size                                      int64
}

// The caller authorizes the exact current binding, including conditional
// requests. A short body after headers must abort the HTTP stream.
func (s *Server) streamVerifiedPreview(w http.ResponseWriter, r *http.Request, a verifiedPreview) {
	client, cfg, err := s.ossClient(r.Context())
	if err != nil || !fileMatchesConfig(cfg, a.bucket, a.endpoint, a.region) || a.size <= 0 || len(a.hash) != 64 {
		w.Header().Set("Cache-Control", "private, no-store")
		writeError(w, 503, "preview storage unavailable")
		return
	}
	etag := `"` + a.hash + `"`
	if respondNotModified(w, r, etag) {
		return
	}
	obj, err := client.GetObject(r.Context(), &aliyunoss.GetObjectRequest{Bucket: aliyunoss.Ptr(cfg.Bucket), Key: aliyunoss.Ptr(a.key)})
	if err == nil {
		defer obj.Body.Close()
		if obj.ContentLength != a.size {
			err = io.ErrUnexpectedEOF
		}
	}
	if err != nil {
		w.Header().Del("ETag")
		recordOSSRead(r.Context(), a.size, 0, true)
		slog.Warn("preview fetch failed", "object", a.key, "request", r.URL.Path, "error", err)
		w.Header().Set("Cache-Control", "private, no-store")
		writeError(w, 502, "preview unavailable")
		return
	}
	w.Header().Set("Content-Length", strconv.FormatInt(a.size, 10))
	w.Header().Set("Content-Type", a.kind)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if r.Method == http.MethodHead {
		w.WriteHeader(200)
		return
	}
	n, err := io.CopyN(w, obj.Body, a.size)
	recordOSSRead(r.Context(), a.size, n, err != nil || n != a.size)
	if err != nil || n != a.size {
		slog.Warn("incomplete preview", "object", a.key, "request", r.URL.Path, "bytes", n, "expected", a.size, "cancelled", r.Context().Err() != nil, "error", err)
		panic(http.ErrAbortHandler)
	}
}

// Only call after authenticating and authorizing the current representation.
func respondNotModified(w http.ResponseWriter, r *http.Request, etag string) bool {
	w.Header().Set("ETag", etag)
	for _, v := range strings.Split(r.Header.Get("If-None-Match"), ",") {
		if tag := strings.TrimPrefix(strings.TrimSpace(v), "W/"); tag == etag || tag == "*" {
			w.WriteHeader(304)
			return true
		}
	}
	return false
}
