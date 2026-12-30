package httpapi

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/base64"
	"encoding/xml"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	aliyunoss "github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/signer/v4"
)

// This operation is independent of oss.aliyun. Never reuse sealed credentials
// with a different signing protocol or mark the upload gate ready from it.
type bucketLifecycleRequest struct {
	Provider            string `json:"provider"`
	Endpoint            string `json:"endpoint"`
	Region              string `json:"region"`
	Bucket              string `json:"bucket"`
	Prefix              string `json:"prefix"`
	UsePathStyle        bool   `json:"usePathStyle"`
	InitializeIfMissing bool   `json:"initializeIfMissing"`
	AccessKeyID         string `json:"accessKeyId"`
	AccessKeySecret     string `json:"accessKeySecret"`
	SecurityToken       string `json:"securityToken"`
}

var lifecycleBucketName = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)

func (p *bucketLifecycleRequest) client(env string, transport http.RoundTripper) (lifecycleClient, error) {
	p.Endpoint = normalizeOSSEndpoint(p.Endpoint)
	p.Region = strings.TrimSpace(p.Region)
	p.Bucket = strings.TrimSpace(p.Bucket)
	p.AccessKeyID = strings.TrimSpace(p.AccessKeyID)
	p.AccessKeySecret = strings.TrimSpace(p.AccessKeySecret)
	p.SecurityToken = strings.TrimSpace(p.SecurityToken)
	invalid := lifecycleClient{}
	if !lifecycleBucketName.MatchString(p.Bucket) || strings.Contains(p.Bucket, "..") || net.ParseIP(p.Bucket) != nil ||
		!validOSSRoot(p.Prefix) || strings.Trim(p.Prefix, "/ ") != ossRoot(p.Prefix) ||
		p.AccessKeyID == "" || p.AccessKeyID == maskedOSSIdentity || p.AccessKeySecret == "" || strings.ContainsAny(p.AccessKeyID+p.AccessKeySecret+p.SecurityToken, "\r\n") {
		return invalid, errInvalidOSSEndpoint
	}
	if p.Provider == "aliyun" {
		p.Region, p.Endpoint = nativeOSSAddress(strings.TrimPrefix(p.Region, "oss-"), p.Endpoint, p.Bucket)
		if p.UsePathStyle || !aliyunoss.IsValidBucketName(&p.Bucket) {
			return invalid, errInvalidOSSEndpoint
		}
		cfg := ossConfigPayload{Enabled: true, environment: env, Bucket: p.Bucket, Endpoint: p.Endpoint, Region: p.Region, Prefix: p.Prefix,
			AccessKeyID: p.AccessKeyID, AccessKeySecret: p.AccessKeySecret, SecurityToken: p.SecurityToken}
		c, err := configuredOSSClient(cfg, isCustomOSSEndpoint(p.Endpoint))
		if err != nil {
			return invalid, err
		}
		return nativeLifecycleClient(c, p.Bucket), nil
	}
	if p.Provider == "r2" && p.Region == "" {
		p.Region = "auto"
	}
	if p.Provider == "minio" && p.Region == "" {
		p.Region = "us-east-1"
	}
	if p.Region == "" || len(p.Region) > 63 || normalizeObjectSegment(p.Region) != p.Region || !validStorageOrigin(p.Endpoint, p.Region, env, true) {
		return invalid, errInvalidOSSEndpoint
	}
	origin, err := url.Parse(p.Endpoint)
	if err != nil {
		return invalid, errInvalidOSSEndpoint
	}
	host := origin.Hostname()
	if strings.HasSuffix(host, ".aliyuncs.com") {
		return invalid, errInvalidOSSEndpoint
	}
	switch p.Provider {
	case "aws":
		if host != "s3."+p.Region+".amazonaws.com" && host != "s3."+p.Region+".amazonaws.com.cn" && !(p.Region == "us-east-1" && host == "s3.amazonaws.com") {
			return invalid, errInvalidOSSEndpoint
		}
	case "cos":
		if host != "cos."+p.Region+".myqcloud.com" || p.UsePathStyle {
			return invalid, errInvalidOSSEndpoint
		}
	case "r2":
		if !strings.HasSuffix(host, ".r2.cloudflarestorage.com") || p.Region != "auto" {
			return invalid, errInvalidOSSEndpoint
		}
	case "minio", "s3":
	default:
		return invalid, errInvalidOSSEndpoint
	}
	if p.UsePathStyle {
		origin.Path = "/" + p.Bucket
	} else {
		if net.ParseIP(host) != nil || strings.Contains(p.Bucket, ".") {
			return invalid, errInvalidOSSEndpoint
		}
		origin.Host = p.Bucket + "." + origin.Host
		origin.Path = "/"
	}
	origin.RawQuery = "lifecycle="
	return s3LifecycleClient(origin.String(), p.Region, aws.Credentials{AccessKeyID: p.AccessKeyID, SecretAccessKey: p.AccessKeySecret, SessionToken: p.SecurityToken}, transport), nil
}

// Sign the final byte representation, without an SDK-selected flexible
// checksum or streaming trailer. MD5 here is the wire protocol checksum.
func s3LifecycleClient(target, region string, credentials aws.Credentials, transport http.RoundTripper) lifecycleClient {
	sign := v4.NewSigner()
	client := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	send := func(ctx context.Context, method string, body []byte) (io.ReadCloser, error) {
		req, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		if method == http.MethodPut {
			digest := md5.Sum(body)
			req.Header.Set("Content-MD5", base64.StdEncoding.EncodeToString(digest[:]))
			req.Header.Set("Content-Type", "application/xml")
		}
		hash := sha256Hex(body)
		req.Header.Set("X-Amz-Content-Sha256", hash)
		if err = sign.SignHTTP(ctx, credentials, req, hash, "s3", region, time.Now().UTC()); err != nil {
			return nil, err
		}
		res, err := client.Do(req)
		if err != nil {
			return nil, err
		}
		if res.StatusCode == http.StatusOK || method == http.MethodPut && res.StatusCode == http.StatusNoContent {
			return res.Body, nil
		}
		defer res.Body.Close()
		code := "unknown"
		raw, readErr := io.ReadAll(io.LimitReader(res.Body, 65537))
		if readErr == nil {
			code = lifecycleErrorCode(raw)
		}
		return nil, &aliyunoss.ServiceError{StatusCode: res.StatusCode, Code: code}
	}
	return lifecycleClient{
		get: func(ctx context.Context) (io.ReadCloser, error) { return send(ctx, http.MethodGet, nil) },
		put: func(ctx context.Context, prefix string) error {
			// A single, root-scoped rule. Never configure Expiration.
			doc := struct {
				XMLName xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ LifecycleConfiguration"`
				ID      string   `xml:"Rule>ID"`
				Prefix  string   `xml:"Rule>Filter>Prefix"`
				Status  string   `xml:"Rule>Status"`
				Days    int      `xml:"Rule>AbortIncompleteMultipartUpload>DaysAfterInitiation"`
			}{ID: "mcmods-abort-incomplete", Prefix: prefix, Status: "Enabled", Days: 7}
			body, err := xml.Marshal(doc)
			if err != nil {
				return err
			}
			res, err := send(ctx, http.MethodPut, body)
			if err != nil {
				return err
			}
			return res.Close()
		},
	}
}
