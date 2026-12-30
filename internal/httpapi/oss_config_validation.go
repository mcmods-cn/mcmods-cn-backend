package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	aliyunoss "github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss"
	"golang.org/x/sync/singleflight"
)

var lifecycleChecks singleflight.Group
var errInvalidOSSEndpoint = errors.New("invalid or unauthorized OSS endpoint")

func checkOSSLifecycleOnce(ctx context.Context, cfg ossConfigPayload) error {
	encoded, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	result := lifecycleChecks.DoChan(sha256Hex(encoded), func() (any, error) { return nil, verifyOSSLifecycle(context.WithoutCancel(ctx), cfg) })
	select {
	case <-ctx.Done():
		return ctx.Err()
	case v := <-result:
		return v.Err
	}
}

func validStorageOrigin(origin, region, env string, api bool) bool {
	u, err := url.Parse(origin)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || strings.Contains(origin, "#") || u.Path != "" && u.Path != "/" || u.Opaque != "" {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if ip := net.ParseIP(host); ip != nil {
		return !strings.EqualFold(env, "production") && ip.IsLoopback() && (u.Scheme == "http" || u.Scheme == "https")
	}
	if u.Scheme != "https" || u.Port() != "" && u.Port() != "443" || strings.Trim(host, "abcdefghijklmnopqrstuvwxyz0123456789.-") != "" || strings.Contains(host, "..") || !strings.Contains(host, ".") || strings.HasSuffix(host, ".") {
		return false
	}
	if !api {
		return true
	}
	if region == "" || normalizeObjectSegment(region) != region {
		return false
	}
	if host == "oss-"+region+".aliyuncs.com" || host == "oss-"+region+"-internal.aliyuncs.com" {
		return true
	}
	for _, v := range strings.Split(os.Getenv("MCMODS_OSS_API_HOSTS"), ",") {
		if strings.EqualFold(strings.TrimSpace(v), host) {
			return true
		}
	}
	return false
}

// Canonicalize only exact regional OSS hostnames. The SDK prepends the
// bucket itself. Do not strip a label from a gateway or a different bucket.
func nativeOSSAddress(region, endpoint, bucket string) (string, string) {
	region = strings.TrimSpace(region)
	endpoint = normalizeOSSEndpoint(endpoint)
	signingRegion := strings.TrimPrefix(region, "oss-")
	if endpoint == "" {
		return signingRegion, defaultOSSEndpoint(signingRegion)
	}
	for _, suffix := range []string{".aliyuncs.com", "-internal.aliyuncs.com"} {
		host := "oss-" + signingRegion + suffix
		if endpoint == "https://"+host || endpoint == "https://"+strings.TrimSpace(bucket)+"."+host {
			return signingRegion, "https://" + host
		}
	}
	return region, endpoint
}

func prepareOSSSettings(p *ossConfigPayload, old ossConfigPayload, env string) error {
	if !validOSSRoot(p.Prefix) {
		return errors.New("invalid OSS root")
	}
	p.environment = env
	p.Region, p.Endpoint = nativeOSSAddress(p.Region, p.Endpoint, p.Bucket)
	if strings.TrimSpace(p.AccessKeyID) == maskedOSSIdentity {
		p.AccessKeyID = old.AccessKeyID
	}
	// Older admin forms submit the historical site placeholder even on
	// first setup. Never use it for delivery without operator attestation.
	// Existing enabled configurations and other explicit origins keep
	// their original meaning and must pass checkPrivateDelivery.
	if !old.Enabled && normalizeOSSEndpoint(p.PublicEndpoint) == legacyOSSDisplayOrigin && !privateDeliveryAttested(legacyOSSDisplayOrigin) {
		p.PublicEndpoint = ""
	}
	*p = normalizeOSSConfig(*p)
	// Aliases come exclusively from the previously sealed setting.
	p.DeliveryAliases = append([]string(nil), old.DeliveryAliases...)
	if old.Enabled && old.PublicEndpoint != "" && p.PublicEndpoint != old.PublicEndpoint {
		seen := false
		for _, a := range p.DeliveryAliases {
			if a == old.PublicEndpoint {
				seen = true
			}
		}
		if !seen {
			p.DeliveryAliases = append(p.DeliveryAliases, old.PublicEndpoint)
		}
	}
	if p.RestoreDefaultExtensions {
		if len(p.AllowedExtensions) > 0 {
			return errors.New("restoreDefaultExtensions conflicts with allowedExtensions")
		}
		p.AllowedExtensions = defaultOSSAllowedExtensions
	} else if p.AllowedExtensions == nil {
		p.AllowedExtensions = old.AllowedExtensions
	}
	var bad []string
	for _, v := range p.AllowedExtensions {
		if normalizeExtension(v) == "" {
			bad = append(bad, v)
		}
	}
	if len(bad) > 0 {
		return fmt.Errorf("invalid allowedExtensions: %q", bad)
	}
	p.AllowedExtensions = normalizeAllowedExtensions(p.AllowedExtensions)
	if p.Enabled && (!aliyunoss.IsValidBucketName(&p.Bucket) || !validStorageOrigin(p.Endpoint, p.Region, env, true) || !validStorageOrigin(p.PublicEndpoint, p.Region, env, false)) {
		return errInvalidOSSEndpoint
	}
	changed := old.AccessKeyID != "" && (p.AccessKeyID != old.AccessKeyID || p.Endpoint != old.Endpoint || p.Bucket != old.Bucket || p.Region != old.Region)
	if changed && p.AccessKeySecret == "" {
		return errors.New("re-enter OSS credentials when changing storage or identity")
	}
	if p.AccessKeySecret == "" {
		p.AccessKeySecret = old.AccessKeySecret
	}
	if p.ClearSecurityToken && p.SecurityToken != "" {
		return errors.New("cannot clear and replace SecurityToken")
	}
	if !p.ClearSecurityToken && p.SecurityToken == "" && !changed {
		p.SecurityToken = old.SecurityToken
	}
	if changed && old.SecurityToken != "" && p.SecurityToken == "" && !p.ClearSecurityToken {
		return errors.New("replace or explicitly clear SecurityToken")
	}
	if p.Enabled && (p.Region == "" || p.Bucket == "" || p.AccessKeyID == "" || p.AccessKeySecret == "" || requiresSecurityToken(p.AccessKeyID) && p.SecurityToken == "") {
		return errors.New("incomplete OSS credentials")
	}
	p.ClearSecurityToken = false
	p.RestoreDefaultExtensions = false
	p.HasAccessKeySecret = false
	p.HasSecurityToken = false
	return nil
}

// Never infer privacy from a configured URL or an unsupported bucket API.
func inspectBucketAccess(ctx context.Context, cfg ossConfigPayload, env string) map[string]any {
	view, _ := probeBucketAccess(ctx, cfg, env)
	return view
}

func probeBucketAccess(ctx context.Context, cfg ossConfigPayload, env string) (map[string]any, error) {
	view := map[string]any{"state": "unknown", "reason": "unavailable", "checkedAt": time.Now().UTC()}
	if !cfg.Enabled || !validStorageOrigin(cfg.Endpoint, cfg.Region, env, true) {
		return view, lifecycleViolation("unknown")
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	client, err := configuredOSSClient(cfg, cfg.UseCName)
	if err != nil {
		return view, lifecycleViolation("unknown")
	}
	acl, err := client.GetBucketAcl(ctx, &aliyunoss.GetBucketAclRequest{Bucket: &cfg.Bucket})
	if err != nil || acl == nil || acl.ACL == nil {
		view["reason"] = "acl_unavailable"
		return view, probeFailure("acl", err)
	}
	switch *acl.ACL {
	case "private", "public-read", "public-read-write":
		view["acl"] = *acl.ACL
	default:
		view["reason"] = "acl_unavailable"
		return view, probeFailure("acl", nil)
	}
	if *acl.ACL != "private" {
		view["state"] = "unsafe"
		view["reason"] = "public_acl"
		return view, lifecycleViolation("public_acl")
	}
	block, err := client.GetBucketPublicAccessBlock(ctx, &aliyunoss.GetBucketPublicAccessBlockRequest{Bucket: &cfg.Bucket})
	if err != nil || block == nil || block.PublicAccessBlockConfiguration == nil || block.PublicAccessBlockConfiguration.BlockPublicAccess == nil {
		view["reason"] = "block_unavailable"
		return view, probeFailure("public_access_block", err)
	}
	enabled := *block.PublicAccessBlockConfiguration.BlockPublicAccess
	view["blockPublicAccess"] = enabled
	if !enabled {
		view["state"] = "unsafe"
		view["reason"] = "block_disabled"
		return view, lifecycleViolation("block_disabled")
	}
	probe, err := client.Presign(ctx, &aliyunoss.GetObjectRequest{Bucket: &cfg.Bucket, Key: aliyunoss.Ptr(ossRoot(cfg.Prefix) + "/.access-check")})
	if err != nil {
		return view, probeFailure("anonymous_head", err)
	}
	u, err := url.Parse(probe.URL)
	if err != nil {
		return view, probeFailure("anonymous_head", err)
	}
	u.RawQuery = ""
	request, err := http.NewRequestWithContext(ctx, http.MethodHead, u.String(), nil)
	if err != nil {
		return view, probeFailure("anonymous_head", err)
	}
	resp, err := (&http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}).Do(request)
	if err != nil {
		return view, probeFailure("anonymous_head", err)
	}
	resp.Body.Close()
	view["anonymousStatus"] = resp.StatusCode
	switch resp.StatusCode {
	case 403:
		view["state"] = "private"
		view["reason"] = ""
		return view, nil
	case 200:
		view["state"] = "unsafe"
		view["reason"] = "anonymous_read"
		return view, lifecycleViolation("anonymous_read")
	default:
		view["reason"] = "anonymous_probe_inconclusive"
		return view, lifecycleViolation("anonymous_probe_inconclusive")
	}
}

// The display hostname is also used for persisted references. A separate
// delivery origin must be explicitly attested as private by the operator.
func validateStoredOrigin(cfg ossConfigPayload, env string) error {
	if !cfg.Enabled {
		return nil
	}
	if !validOSSRoot(cfg.Prefix) || !validStorageOrigin(cfg.Endpoint, cfg.Region, env, true) || cfg.revision != [32]byte{} && !validStorageOrigin(cfg.PublicEndpoint, cfg.Region, env, false) {
		return &OSSConfigError{"origin_policy_error", errInvalidOSSEndpoint}
	}
	return nil
}
func checkPrivateDelivery(cfg ossConfigPayload) error {
	if cfg.PublicEndpoint == cfg.Endpoint || privateDeliveryAttested(cfg.PublicEndpoint) {
		return nil
	}
	// The exact bucket-qualified regional OSS host is already the origin
	// used by the signed client and its anonymous privacy probe.
	if cfg.PublicEndpoint != "" && !cfg.UseCName && aliyunoss.IsValidBucketName(&cfg.Bucket) {
		region, endpoint := nativeOSSAddress(cfg.Region, cfg.PublicEndpoint, cfg.Bucket)
		if region == cfg.Region && endpoint == cfg.Endpoint {
			return nil
		}
	}
	return lifecycleViolation("unattested_delivery_origin")
}

func privateDeliveryAttested(origin string) bool {
	for _, v := range strings.Split(os.Getenv("MCMODS_OSS_PRIVATE_ORIGINS"), ",") {
		if strings.TrimSpace(v) != "" && normalizeOSSEndpoint(v) == origin {
			return true
		}
	}
	return false
}
func storagePolicyError(err error) string {
	var v lifecycleViolation
	if errors.As(err, &v) {
		switch v {
		case "unsafe", "public_acl", "block_disabled", "anonymous_read", "versioned", "expiration", "unattested_delivery_origin":
			return "unsafe_storage"
		case "unknown", "anonymous_probe_inconclusive":
			return "storage_probe_unavailable"
		}
	}
	var probe *bucketProbeError
	if errors.As(err, &probe) && probe.op != "get_lifecycle" && probe.op != "put_lifecycle" && probe.op != "readback" {
		return "storage_probe_unavailable"
	}
	return OSSFailureState(err)
}
