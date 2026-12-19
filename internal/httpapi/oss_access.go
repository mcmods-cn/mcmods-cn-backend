package httpapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	aliyunoss "github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss"
	"github.com/jackc/pgx/v5"

	"mcmods-cn-backend/internal/security"
)

type ossObjectAccessOptions struct {
	Expires            time.Duration
	NotAfter           time.Time
	ContentDisposition string
}

type ossObjectAccess struct {
	URL       string
	Mode      string
	ExpiresAt time.Time
}

// writeGeneratedOSSObject is the shared boundary for trusted files generated
// by backend workers. Business workers provide bytes and ownership metadata;
// OSS configuration and the persistent file record stay centralized here.
func (s *Server) writeGeneratedOSSObject(ctx context.Context, objectKey, originalName, contentType string, data []byte, uploaderID int64, source string) (int64, error) {
	client, cfg, err := s.ossClient(ctx)
	if err != nil {
		return 0, err
	}
	expiry, err := scheduleOSSUploadExpiry(ctx, s.db, cfg, objectKey, "generated-candidate", nil)
	if err != nil {
		return 0, err
	}
	digest := sha256.Sum256(data)
	sha := hex.EncodeToString(digest[:])
	_, err = client.PutObject(ctx, &aliyunoss.PutObjectRequest{
		Bucket: aliyunoss.Ptr(cfg.Bucket), Key: aliyunoss.Ptr(objectKey), ContentType: aliyunoss.Ptr(contentType),
		ContentLength: aliyunoss.Ptr(int64(len(data))), Body: bytes.NewReader(data), Metadata: map[string]string{"sha256": sha},
	})
	if err != nil {
		return 0, err
	}
	// A successful PUT or caller-supplied metadata is not proof of the
	// stored bytes. Leave the precommitted cleanup intent on any failure.
	if err = verifyOSSUploadedSourceBytes(ctx, client, cfg, objectKey, int64(len(data)), sha); err != nil {
		return 0, fmt.Errorf("verify generated OSS bytes: %w", err)
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	if err = adoptOSSCandidate(ctx, tx, expiry, objectKey); err != nil {
		return 0, err
	}
	var fileID int64
	err = tx.QueryRow(ctx, `insert into oss_files(bucket,endpoint,region,object_key,category,source,original_name,source_original_name,content_type,size_bytes,source_size_bytes,sha256,stored_sha256,uploader_id,status,scan_status)
		values($1,$2,$3,$4,$5,$6,$7,$7,$8,$9,$9,$10,$10,$11,'active','trusted_generated')
		returning id`,
		cfg.Bucket, cfg.displayEndpoint(), cfg.Region, objectKey, ossCategoryFromObjectKey(objectKey, cfg.Prefix), source, originalName, contentType, len(data), sha, uploaderID).Scan(&fileID)
	if err == nil {
		return fileID, tx.Commit(ctx)
	}
	_ = tx.Rollback(ctx)
	registrationErr := fmt.Errorf("record generated OSS object: %w", err)
	cleanupErr := s.deleteOSSObjectIfUnregistered(ctx, cfg, objectKey, "generated-object-registration-failed")
	if cleanupErr != nil {
		return 0, errors.Join(registrationErr, fmt.Errorf("queue generated OSS cleanup: %w", cleanupErr))
	}
	return 0, registrationErr
}

// resolveOSSObjectAccess is the single policy boundary for URLs that read an
// OSS object. It intentionally does not handle upload (PUT/multipart) signing.
func (s *Server) resolveOSSObjectAccess(ctx context.Context, objectKey string, options ossObjectAccessOptions) (ossObjectAccess, error) {
	cfg := s.ossConfigFromSettings(ctx)
	return s.resolveOSSObjectAccessWithConfig(ctx, cfg, objectKey, options)
}

func (s *Server) resolveOSSObjectAccessWithConfig(
	ctx context.Context,
	cfg ossConfigPayload,
	objectKey string,
	options ossObjectAccessOptions,
) (ossObjectAccess, error) {
	objectKey = strings.TrimSpace(objectKey)
	if objectKey == "" {
		return ossObjectAccess{}, fmt.Errorf("missing OSS ObjectKey")
	}
	expires := options.Expires
	if expires <= 0 {
		expires = time.Duration(cfg.DownloadURLTTLMinutes) * time.Minute
	}
	if expires <= 0 {
		expires = 10 * time.Minute
	}
	if expires > maxOSSDownloadURLTTLMinutes*time.Minute {
		expires = maxOSSDownloadURLTTLMinutes * time.Minute
	}
	access := ossObjectAccess{
		Mode:      ossDownloadModePresigned,
		ExpiresAt: time.Now().Add(expires),
	}
	if !options.NotAfter.IsZero() && options.NotAfter.Before(access.ExpiresAt) {
		access.ExpiresAt = options.NotAfter
	}
	client, err := configuredOSSClient(cfg, false)
	if err != nil {
		return ossObjectAccess{}, err
	}
	request := &aliyunoss.GetObjectRequest{
		Bucket: aliyunoss.Ptr(cfg.Bucket),
		Key:    aliyunoss.Ptr(objectKey),
	}
	if options.ContentDisposition != "" {
		request.ResponseContentDisposition = aliyunoss.Ptr(options.ContentDisposition)
	}
	result, err := client.Presign(ctx, request, aliyunoss.PresignExpiration(access.ExpiresAt))
	if err != nil {
		return ossObjectAccess{}, fmt.Errorf("presign OSS object access: %w", err)
	}
	access.URL = result.URL
	return access, nil
}

func (s *Server) redirectOSSObjectAccess(w http.ResponseWriter, r *http.Request, objectKey string, options ossObjectAccessOptions) bool {
	access, err := s.resolveOSSObjectAccess(r.Context(), objectKey, options)
	if err != nil {
		writeError(w, http.StatusBadGateway, "failed to generate OSS access URL")
		return false
	}
	if err = s.commitRequestActivity(r); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to persist download activity")
		return false
	}
	w.Header().Set("Cache-Control", "private, no-store")
	http.Redirect(w, r, access.URL, http.StatusTemporaryRedirect)
	return true
}

// resolveStoredOSSObjectAccessURL upgrades a stable URL stored in a business
// record to the currently configured access mode. External URLs are returned
// unchanged.
func (s *Server) resolveStoredOSSObjectAccessURL(ctx context.Context, storedURL string) (string, error) {
	cfg := s.ossConfigFromSettings(ctx)
	return s.resolveStoredOSSObjectAccessURLWithConfig(ctx, cfg, storedURL)
}

func (s *Server) resolveStoredOSSObjectAccessURLWithConfig(ctx context.Context, cfg ossConfigPayload, storedURL string) (string, error) {
	storedURL = strings.TrimSpace(storedURL)
	if storedURL == "" {
		return "", nil
	}
	resolved, err := s.resolveStoredOSSImageURLsWithConfig(ctx, cfg, []string{storedURL})
	if err != nil {
		return "", err
	}
	return resolved[0], nil
}

func (s *Server) redirectStoredRasterURL(w http.ResponseWriter, r *http.Request, storedURL string) {
	s.redirectStoredRasterURLWithPublicEmbedding(w, r, storedURL, false)
}

func (s *Server) redirectStoredRasterURLWithPublicEmbedding(w http.ResponseWriter, r *http.Request, storedURL string, parentAllowsAnonymous bool) {
	storedURL = strings.TrimSpace(storedURL)
	if storedURL == "" {
		writeError(w, http.StatusNotFound, "image does not exist")
		return
	}
	cfg := s.ossConfigFromSettings(r.Context())
	resolved, err := s.resolveStoredOSSObjectAccessURLWithConfig(r.Context(), cfg, storedURL)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to resolve stored image")
		return
	}
	if resolved == "" || !validHTTPURL(resolved) {
		writeError(w, http.StatusNotFound, "image does not exist")
		return
	}
	if parentAllowsAnonymous && currentClaims(r).Subject != 0 {
		// The uploader shortcut can authorize a private blob even when a
		// legacy/malicious public parent points to it. Reuse the complete
		// existing resolver with anonymous claims and the same exact config.
		anonymousCtx := context.WithValue(r.Context(), claimsContextKey, security.Claims{})
		anonymousURL, anonymousErr := s.resolveStoredOSSObjectAccessURLWithConfig(anonymousCtx, cfg, storedURL)
		sameTarget := anonymousURL == resolved
		if _, internal := storedOSSObjectKey(cfg, storedURL); internal && !sameTarget {
			// Only signatures/expiry may differ for the same OSS target.
			sameTarget = strings.SplitN(anonymousURL, "?", 2)[0] == strings.SplitN(resolved, "?", 2)[0]
		}
		parentAllowsAnonymous = anonymousErr == nil && validHTTPURL(anonymousURL) && sameTarget
	}
	w = anonymousPublicRasterRedirect(w, parentAllowsAnonymous)
	w.Header().Set("Cache-Control", "private, no-store")
	http.Redirect(w, r, resolved, http.StatusTemporaryRedirect)
}

func (s *Server) publicInlineOSSFile(w http.ResponseWriter, r *http.Request) {
	publicID := strings.ToLower(strings.TrimSpace(r.PathValue("publicId")))
	if publicID == "" {
		writeError(w, http.StatusBadRequest, "OSS file ID is invalid")
		return
	}
	var objectKey, source string
	err := s.db.QueryRow(r.Context(), `select object_key,source from oss_files
		where public_id=$1 and status='active' and scan_status in ('clean','trusted_generated')`, publicID).
		Scan(&objectKey, &source)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && !isPublicInlineOSSFileSource(source)) {
		writeError(w, http.StatusNotFound, "public OSS file does not exist")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load public OSS file")
		return
	}
	s.redirectOSSObjectAccess(w, r, objectKey, ossObjectAccessOptions{})
}

func isPublicInlineOSSFileSource(source string) bool {
	source = strings.ToLower(strings.TrimSpace(source))
	return source == "playground" || source == "server-content" ||
		source == "sticker_derived" ||
		strings.Contains(source, "_text:") || strings.HasPrefix(source, "mod_text:")
}

// ossStoredObjectURL is only a stable storage reference. Code serving or
// downloading the object must use resolveOSSObjectAccess instead so that the
// configured download URL mode is respected at request time.
func ossStoredObjectURL(cfg ossConfigPayload, objectKey string) string {
	endpoint := strings.TrimRight(cfg.PublicEndpoint, "/")
	if endpoint == "" {
		endpoint = strings.TrimRight(cfg.Endpoint, "/")
	}
	if endpoint == "" {
		return strings.TrimLeft(objectKey, "/")
	}
	return endpoint + "/" + strings.TrimLeft(objectKey, "/")
}
