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
	client             *aliyunoss.Client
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
	receipt, err := s.storeGeneratedObject(ctx, client, cfg, objectKey, originalName, contentType, data, uploaderID, source, nil)
	return receipt.id, err
}

type generatedOSSReceipt struct {
	id       int64
	publicID string
}

func (s *Server) storeGeneratedObject(ctx context.Context, client *aliyunoss.Client, cfg ossConfigPayload, objectKey, originalName, contentType string, data []byte, uploaderID int64, source string, register func(pgx.Tx, generatedOSSReceipt) error) (generatedOSSReceipt, error) {
	if !validOSSKey(objectKey) {
		return generatedOSSReceipt{}, errInvalidCandidateKey
	}
	if safeRasterContentType(contentType) {
		if _, e := validateRasterImageBytes(data, contentType); e != nil {
			return generatedOSSReceipt{}, e
		}
	}
	expiry, err := scheduleOSSUploadExpiry(ctx, s.db, cfg, objectKey, "generated-candidate", nil, int64(len(data)))
	if err != nil {
		return generatedOSSReceipt{}, err
	}
	digest := sha256.Sum256(data)
	sha := hex.EncodeToString(digest[:])
	_, err = client.PutObject(ctx, &aliyunoss.PutObjectRequest{ForbidOverwrite: aliyunoss.Ptr("true"), CacheControl: aliyunoss.Ptr("private, no-store"),
		Bucket: aliyunoss.Ptr(cfg.Bucket), Key: aliyunoss.Ptr(objectKey), ContentType: aliyunoss.Ptr(contentType),
		ContentLength: aliyunoss.Ptr(int64(len(data))), Body: bytes.NewReader(data), Metadata: map[string]string{"sha256": sha},
	})
	if err != nil {
		return generatedOSSReceipt{}, err
	}
	// A successful PUT or caller-supplied metadata is not proof of the
	// stored bytes. Leave the precommitted cleanup intent on any failure.
	if err = verifyOSSUploadedSourceBytes(ctx, client, cfg, objectKey, int64(len(data)), sha); err != nil {
		if errors.Is(err, errOSSByteMismatch) {
			return generatedOSSReceipt{}, fmt.Errorf("generated OSS length or hash mismatch: %w", err)
		}
		return generatedOSSReceipt{}, fmt.Errorf("verify generated OSS bytes: %w", err)
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return generatedOSSReceipt{}, err
	}
	defer tx.Rollback(ctx)
	if cfg.revision != [32]byte{} {
		if err = s.lockOSSSettingsRevision(ctx, tx, cfg); err != nil {
			return generatedOSSReceipt{}, err
		}
	}
	if err = adoptOSSCandidate(ctx, tx, expiry, objectKey); err != nil {
		return generatedOSSReceipt{}, err
	}
	var receipt generatedOSSReceipt
	err = tx.QueryRow(ctx, `insert into oss_files(bucket,endpoint,region,object_key,category,source,original_name,source_original_name,content_type,size_bytes,source_size_bytes,sha256,stored_sha256,uploader_id,status,scan_status,api_endpoint,use_cname,raster_digest)
		values($1,$2,$3,$4,$5,$6,$7,$7,$8,$9,$9,$10,$10,$11,'active','trusted_generated',$12,$13,case when $14 then $10 else '' end)
		returning id,public_id`,
		cfg.Bucket, cfg.displayEndpoint(), cfg.Region, objectKey, ossCategoryFromObjectKey(ossBusinessKey(cfg, objectKey), cfg.Prefix), source, originalName, contentType, len(data), sha, uploaderID, cfg.Endpoint, cfg.UseCName || isCustomOSSEndpoint(cfg.Endpoint), safeRasterContentType(contentType)).Scan(&receipt.id, &receipt.publicID)
	if err == nil && register != nil {
		err = register(tx, receipt)
	}
	if err == nil {
		return receipt, tx.Commit(ctx)
	}
	_ = tx.Rollback(ctx)
	registrationErr := fmt.Errorf("record generated OSS object: %w", err)
	cleanupErr := s.deleteOSSObjectIfUnregistered(ctx, cfg, objectKey, "generated-object-registration-failed")
	if cleanupErr != nil {
		return generatedOSSReceipt{}, errors.Join(registrationErr, fmt.Errorf("queue generated OSS cleanup: %w", cleanupErr))
	}
	return generatedOSSReceipt{}, registrationErr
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
	if !validOSSKey(objectKey) {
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
	client := options.client
	var err error
	if client == nil {
		client, err = configuredOSSClient(cfg, cfg.UseCName)
	}
	if err != nil {
		return ossObjectAccess{}, err
	}
	request := &aliyunoss.GetObjectRequest{ResponseCacheControl: aliyunoss.Ptr("private, no-store"),
		Bucket: aliyunoss.Ptr(cfg.Bucket),
		Key:    aliyunoss.Ptr(objectKey),
	}
	if options.ContentDisposition != "" {
		request.ResponseContentDisposition = aliyunoss.Ptr(options.ContentDisposition)
		if strings.HasPrefix(options.ContentDisposition, "attachment") {
			request.ResponseContentType = aliyunoss.Ptr("application/octet-stream")
		}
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
	cfg, cfgErr := s.ossConfigFromSettingsStrictWithQueryer(r.Context(), s.db)
	if cfgErr != nil {
		writeError(w, http.StatusInternalServerError, "storage unavailable")
		return
	}
	var objectKey string
	err := s.db.QueryRow(r.Context(), `select file.object_key from oss_files file where file.public_id=$1
 and `+trustedRasterFileSQL+` and file.bucket=$2 and file.region=$3 and file.api_endpoint=$4 and file.use_cname=$5 and (
 exists(select from stickers st join sticker_packs p on p.id=st.pack_id where st.image_file_id=file.id and st.status='active' and p.status='active' and file.source='sticker_derived' and file.scan_status='trusted_generated')
 or exists(select from community_posts post where post.cover_file_id=file.id and post.status='active' and post.review_status='approved')
 or exists(select from mod_gallery_images g join mods m on m.id=g.mod_id where g.oss_file_id=file.id and m.review_status='approved')
 or exists(select from content_localizations l join mods m on l.subject_id=m.id and l.subject_type='mod'
 where l.review_status='approved' and m.review_status='approved' and starts_with(lower(file.source),'mod_text:'||lower(m.slug)||':')
 and strpos(l.content_markdown,'](/api/v1/oss/files/'||file.public_id||'/content)')>0)
 or exists(select from community_posts post where post.status='active' and post.review_status='approved' and post.author_id=file.uploader_id and starts_with(lower(file.source),'community')
 and strpos(post.body_markdown,'](/api/v1/oss/files/'||file.public_id||'/content)')>0)
 )`, publicID, cfg.Bucket, cfg.Region, cfg.Endpoint, cfg.UseCName).Scan(&objectKey)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "public OSS file does not exist")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load public OSS file")
		return
	}
	access, err := s.resolveOSSObjectAccessWithConfig(r.Context(), cfg, objectKey, ossObjectAccessOptions{})
	if err != nil {
		writeError(w, 502, "image unavailable")
		return
	}
	w.Header().Set("Cache-Control", "private, no-store")
	http.Redirect(w, r, access.URL, http.StatusFound)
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

// One memo per authorized page. Neither credentials nor capabilities are
// reused across requests, viewers, options or configuration revisions.
func (s *Server) pageImageSigner(ctx context.Context, cfg ossConfigPayload) func(string) string {
	var client *aliyunoss.Client
	done := false
	urls := map[string]string{}
	return func(key string) string {
		if key == "" {
			return ""
		}
		if value, ok := urls[key]; ok {
			return value
		}
		if !done {
			client, _ = configuredOSSClient(cfg, cfg.UseCName)
			done = true
		}
		if client == nil {
			return ""
		}
		access, err := s.resolveOSSObjectAccessWithConfig(ctx, cfg, key, ossObjectAccessOptions{client: client})
		if err == nil {
			urls[key] = access.URL
		} else {
			urls[key] = ""
		}
		return urls[key]
	}
}
