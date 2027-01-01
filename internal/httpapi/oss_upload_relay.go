package httpapi

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	aliyunoss "github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss"
	"github.com/jackc/pgx/v5"
)

// Cap concurrent temporary files independently of user quota. Never expose a
// signed PUT for a relay ticket or forward a caller-supplied URL or metadata.
var uploadRelaySlots = make(chan struct{}, 8)

func validBlueprintRelayTarget(name, contentType, source string, draft bool, size int64) bool {
	_, cover := blueprintCoverPublicID(source)
	if size <= 0 || size > maxBlueprintSourceBytes {
		return false
	}
	if draft {
		return !cover && isBlueprintExtension(filepath.Ext(name))
	}
	if !cover || size > synchronousRasterLimit(source) {
		return false
	}
	mime := normalizeRasterContentType(contentType)
	switch strings.ToLower(filepath.Ext(name)) {
	case ".png":
		return mime == "image/png"
	case ".jpg", ".jpeg":
		return mime == "image/jpeg"
	case ".gif":
		return mime == "image/gif"
	case ".webp":
		return mime == "image/webp"
	}
	return false
}

func copyUploadRelay(dst io.Writer, src io.Reader, size int64, digest string) error {
	if size <= 0 || size > embeddedIconImportMaxBytes {
		return errOSSByteMismatch
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(dst, h), io.LimitReader(src, size+1))
	if err != nil {
		return err
	}
	if n != size || hex.EncodeToString(h.Sum(nil)) != digest {
		return errOSSByteMismatch
	}
	return nil
}

func (s *Server) relayBlueprintUpload(w http.ResponseWriter, r *http.Request) {
	s.relayIssuedUpload(w, r, "user")
}
func (s *Server) relayIconExporterUpload(w http.ResponseWriter, r *http.Request) {
	identity, ok := s.requireModEditor(w, r)
	if ok {
		s.relayIssuedUpload(w, r, ossModCatalogScopePrefix+identity.UniqueID)
	}
}

func (s *Server) relayIssuedUpload(w http.ResponseWriter, r *http.Request, scope string) {
	w.Header().Set("Cache-Control", "private, no-store")
	token := r.Header.Get("X-Upload-Ticket")
	if len(token) == 0 || len(token) > 2048 || r.Header.Get("Content-Encoding") != "" || r.Header.Get("Content-Type") != "application/octet-stream" {
		writeError(w, 400, "invalid upload headers")
		return
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(token)
	if err != nil {
		writeError(w, 400, "invalid upload ticket")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	client, cfg, err := s.ossClient(ctx)
	if err != nil {
		writeUploadStorageFailure(w, cfg, err)
		return
	}
	key, owner := string(raw), currentClaims(r).Subject
	if !validOSSTicketKey(cfg, key) || strings.ContainsRune(key, 0) {
		writeError(w, 400, "invalid upload key")
		return
	}
	var name, source, contentType, draft, hash string
	var size int64
	var expiry time.Time
	err = s.db.QueryRow(ctx, `select i.original_name,i.source,i.content_type,i.draft_public_id,i.sha256,i.size_bytes,c.max_expires_at
 from oss_upload_intents i join oss_upload_capabilities c using(bucket,endpoint,object_key)
 where i.object_key=$1 and i.owner_id=$2 and i.scope=$7 and i.state='issued' and i.upload_id=''
 and i.bucket=$3 and i.endpoint=$4 and i.region=$5 and i.use_cname=$6 and i.transform_version=2
 and c.last_actor_id=i.owner_id and c.grant_kind='put' and c.max_expires_at>clock_timestamp()
 and (($7<>'user' and i.source='iconexporter' and i.draft_public_id='' and i.category=$8)
 or ($7='user' and exists(select from blueprints b where b.owner_id=i.owner_id and (
 (i.draft_public_id<>'' and b.public_id=i.draft_public_id and b.status='uploading' and b.original_object_key=i.object_key)
 or (i.draft_public_id='' and lower(i.source)='blueprint_cover:'||b.public_id and b.status<>'deleted')))))`,
		key, owner, cfg.Bucket, cfg.Endpoint, cfg.Region, cfg.UseCName || isCustomOSSEndpoint(cfg.Endpoint), scope, ossModImportCategory(strings.TrimPrefix(scope, ossModCatalogScopePrefix), iconExporterImportSource, "catalog")).Scan(&name, &source, &contentType, &draft, &hash, &size, &expiry)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, 404, "upload ticket not found or expired")
		return
	}
	if err != nil {
		writeError(w, 503, "cannot verify upload ticket")
		return
	}
	ext := strings.ToLower(filepath.Ext(name))
	valid := scope == "user" && allowedUploadExtension(ext, cfg.AllowedExtensions) && validBlueprintRelayTarget(name, contentType, source, draft != "", size)
	if strings.HasPrefix(scope, ossModCatalogScopePrefix) {
		valid = source == iconExporterImportSource && ext == ".zip" && size > 0 && size <= embeddedIconImportMaxBytes
	}
	if !valid {
		writeError(w, 403, "invalid upload target")
		return
	}
	if r.ContentLength >= 0 && r.ContentLength != size {
		writeError(w, 422, "upload length mismatch")
		return
	}
	select {
	case uploadRelaySlots <- struct{}{}:
		defer func() { <-uploadRelaySlots }()
	default:
		writeError(w, 503, "upload relay busy")
		return
	}
	root, release, err := reserveTemp(size + 1)
	if err != nil {
		writeError(w, 503, "upload staging unavailable")
		return
	}
	defer release()
	f, err := os.CreateTemp(root, "mcmods-relay-*")
	if err != nil {
		writeError(w, 503, "upload staging unavailable")
		return
	}
	defer os.Remove(f.Name())
	defer f.Close()
	if err = copyUploadRelay(f, r.Body, size, hash); err != nil {
		writeError(w, 422, "upload bytes do not match ticket")
		return
	}
	if _, err = f.Seek(0, io.SeekStart); err != nil {
		writeError(w, 503, "upload staging unavailable")
		return
	}
	uploadCtx, stop := context.WithDeadline(ctx, expiry)
	defer stop()
	if uploadCtx.Err() != nil {
		writeError(w, 409, "upload ticket expired")
		return
	}
	_, err = client.PutObject(uploadCtx, &aliyunoss.PutObjectRequest{Bucket: &cfg.Bucket, Key: &key, Body: f, ContentLength: &size, ContentType: &contentType, CacheControl: aliyunoss.Ptr("private, no-store"), ForbidOverwrite: aliyunoss.Ptr("true"), Metadata: map[string]string{"sha256": hash}})
	if err != nil {
		var service *aliyunoss.ServiceError
		if !errors.As(err, &service) || service.StatusCode != 409 || verifyOSSUploadedSourceBytes(uploadCtx, client, cfg, key, size, hash) != nil {
			writeAPIError(w, 502, "OSS_RELAY_PUT_FAILED", "文件上传失败，请重试上传", 0, nil)
			return
		}
	}
	// Only /complete may seal and adopt the object, charge quota and queue work.
	w.WriteHeader(http.StatusNoContent)
}
