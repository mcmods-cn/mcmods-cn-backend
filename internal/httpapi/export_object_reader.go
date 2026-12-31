package httpapi

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	aliyunoss "github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/signer/v4"
)

// This is the only storage-specific operation. The HTTP path consumes an
// opaque byte stream and never forwards provider headers or signed locations.
func openExportObject(ctx context.Context, cfg ossConfigPayload, key, protocol string) (io.ReadCloser, error) {
	if !validOSSKey(key) {
		return nil, errInvalidOSSEndpoint
	}
	switch protocol {
	case "s3", "s3-path":
		return openS3Export(ctx, cfg, key, protocol == "s3-path")
	case "", "aliyun":
	default:
		return nil, errInvalidOSSEndpoint
	}
	client, err := configuredOSSClient(cfg, false)
	if err != nil {
		return nil, err
	}
	result, err := client.GetObject(ctx, &aliyunoss.GetObjectRequest{Bucket: aliyunoss.Ptr(cfg.Bucket), Key: aliyunoss.Ptr(key)})
	if err != nil {
		return nil, err
	}
	if result == nil || result.Body == nil {
		return nil, errors.New("missing object body")
	}
	return result.Body, nil
}

// Reuse the storage origin policy and SigV4 signer used by bucket lifecycle.
// Only the operator chooses the protocol. Never retry credentials at a new host.
func openS3Export(ctx context.Context, cfg ossConfigPayload, key string, pathStyle bool) (io.ReadCloser, error) {
	if cfg.failure != nil || !cfg.Enabled || validateStoredOrigin(cfg, cfg.environment) != nil ||
		cfg.Region == "" || cfg.AccessKeyID == "" || cfg.AccessKeySecret == "" ||
		!lifecycleBucketName.MatchString(cfg.Bucket) || strings.Contains(cfg.Bucket, "..") || net.ParseIP(cfg.Bucket) != nil {
		return nil, errInvalidOSSEndpoint
	}
	u, err := url.Parse(cfg.Endpoint)
	if err != nil || strings.HasSuffix(strings.ToLower(u.Hostname()), ".aliyuncs.com") {
		return nil, errInvalidOSSEndpoint
	}
	if pathStyle {
		u.Path = "/" + cfg.Bucket + "/" + key
	} else {
		if net.ParseIP(u.Hostname()) != nil || strings.Contains(cfg.Bucket, ".") {
			return nil, errInvalidOSSEndpoint
		}
		u.Host = cfg.Bucket + "." + u.Host
		u.Path = "/" + key
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	credentials := aws.Credentials{AccessKeyID: cfg.AccessKeyID, SecretAccessKey: cfg.AccessKeySecret, SessionToken: cfg.SecurityToken}
	digest := sha256Hex(nil)
	req.Header.Set("Accept-Encoding", "identity")
	req.Header.Set("X-Amz-Content-Sha256", digest)
	if err = v4.NewSigner().SignHTTP(ctx, credentials, req, digest, "s3", cfg.Region, time.Now().UTC()); err != nil {
		return nil, err
	}
	client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	if res.StatusCode != http.StatusOK {
		res.Body.Close()
		return nil, errors.New("storage read failed")
	}
	return res.Body, nil
}
