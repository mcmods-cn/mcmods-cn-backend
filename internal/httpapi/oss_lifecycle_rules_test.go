package httpapi

import (
	"bytes"
	"crypto/md5"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
)

const (
	nativeAbortXML = "<AbortMultipartUpload><Days>7</Days></AbortMultipartUpload>"
	s3AbortXML     = "<AbortIncompleteMultipartUpload><DaysAfterInitiation>7</DaysAfterInitiation></AbortIncompleteMultipartUpload>"
)

func lifecycleDocument(rules string) string {
	return `<LifecycleConfiguration xmlns="http://s3.amazonaws.com/doc/2006-03-01/">` + rules + "</LifecycleConfiguration>"
}

func TestBucketLifecycleWireRules(t *testing.T) {
	rule := func(filter, action string) string {
		return "<Rule><ID>provider-id</ID>" + filter + "<Status>Enabled</Status>" + action + "</Rule>"
	}
	exact := "<Prefix>tenant/prod/</Prefix>"
	good := rule(exact, nativeAbortXML)
	exp := rule("<Filter><Prefix>tenant/prod/content/</Prefix></Filter>", "<Expiration><Days>1</Days></Expiration>")
	for _, tc := range []struct {
		name, rules string
		apply       bool
		want        string
	}{
		{"legacy", rule("<Prefix>tenant/</Prefix>", s3AbortXML), false, ""},
		{"native", good, true, ""},
		{"empty-filter", rule("<Filter/>", s3AbortXML), false, ""},
		{"nested", rule("<Filter>"+exact+"</Filter>", s3AbortXML), true, ""},
		{"other-prefix", rule("<Filter><Prefix>tenant/prod2/</Prefix></Filter>", s3AbortXML), false, "prefix"},
		{"filtered", rule("<Filter><And>"+exact+"<Tag><Key>a</Key></Tag></And></Filter>", s3AbortXML), false, "filtered"},
		{"not", rule("<Filter><Not><Prefix>x</Prefix></Not></Filter>", nativeAbortXML), false, "filtered"},
		{"size", rule("<Filter><ObjectSizeGreaterThan>0</ObjectSizeGreaterThan></Filter>", nativeAbortXML), false, "filtered"},
		{"tag", rule("<Tag><Key>x</Key></Tag>", nativeAbortXML), false, "filtered"},
		{"disabled", strings.Replace(good, "Enabled", "Disabled", 1), false, "disabled"},
		{"date", strings.Replace(good, "<Days>7</Days>", "<Date>2029-01-01</Date>", 1), false, "days"},
		{"too-long", strings.Replace(good, ">7<", ">8<", 1), false, "days"},
		{"zero", strings.Replace(good, ">7<", ">0<", 1), false, "days"},
		{"conflicting", rule(exact+"<Filter><Prefix>x</Prefix></Filter>", s3AbortXML), false, "malformed_policy"},
		{"duplicate", rule(exact+exact, s3AbortXML), false, "malformed_policy"},
		{"nested-predicate", rule("<Filter><Prefix><Tag/></Prefix></Filter>", s3AbortXML), false, "malformed_policy"},
		{"mixed", rule(exact, s3AbortXML+nativeAbortXML), false, "malformed_policy"},
		{"expiration-first", exp + good, false, "expiration"},
		{"expiration-last", good + exp, true, "expiration"},
		{"unrelated", strings.Replace(exp, "tenant/prod/", "unrelated/", 1) + good, true, ""},
		{"disabled-expiration", good + strings.Replace(exp, "Enabled", "Disabled", 1), true, ""},
		{"broader-readback", rule("<Filter/>", s3AbortXML), true, "readback_mismatch"},
		{"shorter-readback", strings.Replace(good, ">7<", ">3<", 1), true, "readback_mismatch"},
		{"empty", "", false, "missing"},
		{"malformed", "<Rule>", false, "malformed_policy"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := verifyLifecycleXML(io.NopCloser(strings.NewReader(lifecycleDocument(tc.rules))), "tenant/prod", tc.apply)
			if err == nil && tc.want != "" || err != nil && err != lifecycleViolation(tc.want) {
				t.Fatalf("policy %v, want %s", err, tc.want)
			}
		})
	}
	for _, input := range []string{lifecycleDocument(good) + lifecycleDocument(exp), "<Error/>", strings.Repeat(" ", 2<<20) + lifecycleDocument(good)} {
		if verifyLifecycleXML(io.NopCloser(strings.NewReader(input)), "tenant/prod", false) == nil {
			t.Fatal("invalid lifecycle response passed")
		}
	}
}

type lifecycleTransport func(*http.Request) (*http.Response, error)

func (f lifecycleTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestBucketLifecycleProviderInitialization(t *testing.T) {
	for _, tc := range []struct {
		provider, host, region, signingRegion string
		pathStyle                             bool
	}{
		{"aliyun", "", "oss-cn-hangzhou", "cn-hangzhou", false},
		{"aws", "s3.eu-west-1.amazonaws.com", "eu-west-1", "eu-west-1", false},
		{"cos", "cos.ap-guangzhou.myqcloud.com", "ap-guangzhou", "ap-guangzhou", false},
		{"r2", "owned.r2.cloudflarestorage.com", "", "auto", true},
		{"minio", "storage.example.test", "", "us-east-1", true},
		{"s3", "gateway.example.test", "custom-1", "custom-1", false},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			const bucket = "catalog-12345678"
			native := tc.provider == "aliyun"
			var writes, reads atomic.Int32
			mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/xml")
				if !r.URL.Query().Has("lifecycle") || len(r.URL.Query()) != 1 {
					t.Error("unexpected query")
				}
				auth := r.Header.Get("Authorization")
				if native {
					if !strings.HasPrefix(auth, "OSS4-HMAC-SHA256 ") || !strings.Contains(auth, "/"+tc.signingRegion+"/oss/") {
						t.Error("incorrect OSS signing scope")
					}
				} else {
					host, path := bucket+"."+tc.host, "/"
					if tc.pathStyle {
						host, path = tc.host, "/"+bucket
					}
					if r.Host != host || r.URL.Path != path || !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 ") || !strings.Contains(auth, "/"+tc.signingRegion+"/s3/aws4_request") {
						t.Error("incorrect S3 signing scope or address")
					}
				}
				switch r.Method {
				case http.MethodGet:
					reads.Add(1)
					if writes.Load() == 0 {
						code := "NoSuchLifecycleConfiguration"
						if native {
							code = "NoSuchLifecycle"
						}
						w.WriteHeader(404)
						io.WriteString(w, "<Error><Code>"+code+"</Code><Message>private-provider-detail</Message></Error>")
						return
					}
					// Deliberately switch prefix forms, IDs and field order.
					io.WriteString(w, lifecycleDocument("<Rule><Status>Enabled</Status><ID>normalized</ID>"+s3AbortXML+"<Prefix>tenant/prod/</Prefix></Rule>"))
				case http.MethodPut:
					writes.Add(1)
					body, err := io.ReadAll(r.Body)
					digest := md5.Sum(body)
					if err != nil || r.Header.Get("Content-MD5") != base64.StdEncoding.EncodeToString(digest[:]) || r.Header.Get("X-Amz-Sdk-Checksum-Algorithm") != "" || r.Header.Get("X-Amz-Checksum-Crc32") != "" || len(r.Trailer) > 0 {
						t.Error("missing or incorrect wire checksum")
						w.WriteHeader(400)
						io.WriteString(w, "<Error><Code>InvalidDigest</Code></Error>")
						return
					}
					if !native && (!strings.Contains(auth, "content-md5") || r.Header.Get("X-Amz-Content-Sha256") != sha256Hex(body)) {
						t.Error("unsigned payload checksum")
					}
					want := s3AbortXML
					if native {
						want = nativeAbortXML
					}
					if !bytes.Contains(body, []byte(want)) || bytes.Contains(body, []byte("Expiration")) || (!native && !bytes.Contains(body, []byte("<Filter><Prefix>tenant/prod/</Prefix></Filter>"))) || verifyLifecycleXML(io.NopCloser(bytes.NewReader(body)), "tenant/prod", true) != nil {
						t.Error("invalid lifecycle PUT")
					}
					w.WriteHeader(http.StatusOK)
				default:
					t.Error("unexpected request")
				}
			}))
			defer mock.Close()
			local, _ := url.Parse(mock.URL)
			transport := lifecycleTransport(func(r *http.Request) (*http.Response, error) {
				clone := r.Clone(r.Context())
				clone.Host = r.URL.Host
				clone.URL.Host, clone.URL.Scheme = local.Host, local.Scheme
				return mock.Client().Transport.RoundTrip(clone)
			})
			t.Setenv("MCMODS_OSS_API_HOSTS", tc.host)
			env := "production"
			p := bucketLifecycleRequest{Provider: tc.provider, Endpoint: tc.host, Region: tc.region, UsePathStyle: tc.pathStyle, Bucket: bucket, Prefix: "tenant/prod", AccessKeyID: newExportID(), AccessKeySecret: newExportID()}
			if native {
				p.Endpoint = mock.URL
				env = "test"
			}
			c, err := p.client(env, transport)
			if err != nil {
				t.Fatal("valid provider rejected")
			}
			if reason, _ := lifecycleDiagnostic(checkBucketRules(t.Context(), c, p.Prefix, false)); reason != "missing" || writes.Load() != 0 {
				t.Fatalf("read-only result %s", reason)
			}
			for range 2 {
				if err := checkBucketRules(t.Context(), c, p.Prefix, true); err != nil {
					reason, _ := lifecycleDiagnostic(err)
					t.Fatalf("initialization failed: %s", reason)
				}
			}
			if reads.Load() != 4 || writes.Load() != 1 {
				t.Fatalf("unexpected requests GET %d PUT %d", reads.Load(), writes.Load())
			}
		})
	}
}

func TestBucketLifecycleRejectsUntrustedEndpoints(t *testing.T) {
	t.Setenv("MCMODS_OSS_API_HOSTS", "s3.eu-west-1.amazonaws.com,cos.ap-guangzhou.myqcloud.com,owned.r2.cloudflarestorage.com")
	for _, tc := range []struct{ provider, endpoint, region string }{
		{"aws", "s3.eu-west-1.amazonaws.com", "us-east-1"},
		{"cos", "cos.ap-guangzhou.myqcloud.com", "ap-beijing"},
		{"r2", "owned.r2.cloudflarestorage.com", "cn-test"},
		{"minio", "http://127.0.0.1:9000", "us-east-1"},
		{"s3", "gateway.invalid", "us-east-1"},
		{"aliyun", "oss-cn-hangzhou.aliyuncs.com", "cn-beijing"},
		{"s3", "https://s3.eu-west-1.amazonaws.com/?ignore", "eu-west-1"},
	} {
		p := bucketLifecycleRequest{Provider: tc.provider, Endpoint: tc.endpoint, Region: tc.region, UsePathStyle: false, Bucket: "test-bucket", Prefix: "tenant", AccessKeyID: newExportID(), AccessKeySecret: newExportID()}
		if _, err := p.client("production", nil); err == nil {
			t.Errorf("unexpected %s endpoint", tc.provider)
		}
	}
}

func TestBucketLifecycleFailuresStayClosed(t *testing.T) {
	const absent = "<Error><Code>NoSuchLifecycleConfiguration</Code></Error>"
	const rejected = "<Error><Code>AccessDenied</Code><Message>private-provider-detail</Message></Error>"
	good := lifecycleDocument("<Rule><Prefix>tenant/</Prefix><Status>Enabled</Status>" + s3AbortXML + "</Rule>")
	for _, tc := range []struct {
		name                 string
		status               int
		body                 string
		writeStatus          int
		readback, reason, op string
	}{
		{"generic-404", 404, "not found", 0, "", "provider_unavailable", "get_lifecycle"},
		{"ambiguous-404", 404, absent + rejected, 0, "", "provider_unavailable", "get_lifecycle"},
		{"duplicate-code", 404, strings.Replace(absent, "<Code>", "<Code>AccessDenied</Code><Code>", 1), 0, "", "provider_unavailable", "get_lifecycle"},
		{"no-bucket", 404, "<Error><Code>NoSuchBucket</Code></Error>", 0, "", "endpoint", "get_lifecycle"},
		{"denied", 403, rejected, 0, "", "access_denied", "get_lifecycle"},
		{"false-absence", 403, absent, 0, "", "access_denied", "get_lifecycle"},
		{"private-code", 403, "<Error><Code>private-provider-detail</Code></Error>", 0, "", "access_denied", "get_lifecycle"},
		{"wrong-signature", 403, "<Error><Code>SignatureDoesNotMatch</Code></Error>", 0, "", "credentials", "get_lifecycle"},
		{"existing-rules", 200, lifecycleDocument("<Rule><Status>Disabled</Status>" + nativeAbortXML + "</Rule>"), 0, "", "disabled", "policy"},
		{"empty-policy", 200, lifecycleDocument(""), 0, "", "missing", "policy"},
		{"put-denied", 404, absent, 403, "", "access_denied", "put_lifecycle"},
		{"bad-checksum", 404, absent, 400, "", "checksum", "put_lifecycle"},
		{"bad-readback", 404, absent, 204, strings.Replace(good, "tenant/", "other/", 1), "prefix", "readback"},
		{"broader-readback", 404, absent, 204, strings.Replace(good, "tenant/", "", 1), "readback_mismatch", "readback"},
		{"unreadable-readback", 404, absent, 204, rejected, "access_denied", "readback"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var writes atomic.Int32
			mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/xml")
				if r.Method == http.MethodPut {
					writes.Add(1)
					if tc.writeStatus == 0 {
						t.Error("overwrote policy")
						w.WriteHeader(500)
						return
					}
					w.WriteHeader(tc.writeStatus)
					switch tc.writeStatus {
					case 403:
						io.WriteString(w, rejected)
					case 400:
						io.WriteString(w, "<Error><Code>BadDigest</Code></Error>")
					}
					return
				}
				if writes.Load() > 0 {
					if tc.readback == rejected {
						w.WriteHeader(403)
					}
					io.WriteString(w, tc.readback)
					return
				}
				w.WriteHeader(tc.status)
				io.WriteString(w, tc.body)
			}))
			defer mock.Close()
			p := bucketLifecycleRequest{Provider: "minio", Endpoint: mock.URL, Bucket: "files", Prefix: "tenant", UsePathStyle: true, AccessKeyID: newExportID(), AccessKeySecret: newExportID()}
			c, err := p.client("test", nil)
			if err != nil {
				t.Fatal("fixture rejected")
			}
			err = checkBucketRules(t.Context(), c, p.Prefix, true)
			if err == nil || (writes.Load() != 0) != (tc.writeStatus != 0) {
				t.Fatal("unexpected success or write")
			}
			w := httptest.NewRecorder()
			writeLifecycleFailure(w, err, false)
			body := w.Body.String()
			if w.Code != 503 || !strings.Contains(body, `"reason":"`+tc.reason+`"`) || !strings.Contains(body, `"operation":"`+tc.op+`"`) ||
				strings.Contains(body, "private-provider-detail") || strings.Contains(body, p.AccessKeyID) || strings.Contains(body, p.AccessKeySecret) || strings.Contains(body, "unchanged") {
				t.Fatal("unexpected or unsafe diagnostic")
			}
		})
	}
}
