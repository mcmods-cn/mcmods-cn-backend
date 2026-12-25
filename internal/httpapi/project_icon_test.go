package httpapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	aliyunoss "github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss"
	"mcmods-cn-backend/internal/security"
)

// Real 128-square libwebp encodings of two colored rectangles. The upper
// left rectangle has alpha 72 in both transparent samples.
func projectIconSamples(t *testing.T) map[string][]byte {
	t.Helper()
	samples := map[string][]byte{}
	for key, encoded := range map[string]string{
		"opaque.webp":   "UklGRpQAAABXRUJQVlA4IIgAAAAwCACdASqAAIAAPm02mEikIyKhJQgAgA2JZ27dX6qgGgA/ED8VQBb5o3Kc2tjGWAr8JT5BUn+kolNajzxuAsBYCwFgLAWAsBX2AAD+y9f/PuT2HKX4pwUQG/ysTxrL/q0FAosfaRsRtxcMUlSBExKiDcay/6tBQKLH2kbD5pTi2HqxgAAAAAAA",
		"alpha.webp":    "UklGRtYAAABXRUJQVlA4WAoAAAAQAAAAfwAAfwAAQUxQSBgAAAABD/Ck/4iIICQg/D8tWaBE9H8CTPJ3/wdWUDggmAAAAHAIAJ0BKoAAgAA+bTaXSSQjIiEiFAjQgA2JaW7dX1uq31XQAVP4AG9SWoObJuYavcWkcDNwy4CjBbS3C6Tbw43hLYCwFgLAWAsBX2AA/u8qH/NFvbj4cbmP5Fbv+7Xq5rsrcmdPfRSZ6okDYU6c+olN9HKDaaP5MhY1ml3Ubj30UmeqJA2FBtlqGyXynIfxRLzvgAAAAAAA",
		"lossless.webp": "UklGRi4AAABXRUJQVlA4TCEAAAAvf8AfEA/wCbJn0CztkW6jFEICwv/TkgVKRP8ngDR/938A",
	} {
		data, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil {
			t.Fatal(err)
		}
		samples[key] = data
	}
	crop := image.NewNRGBA(image.Rect(0, 0, 128, 128))
	crop.Set(63, 63, color.NRGBA{R: 154, G: 71, B: 92, A: 91})
	var buf bytes.Buffer
	if err := png.Encode(&buf, crop); err != nil {
		t.Fatal(err)
	}
	samples["crop.png"] = bytes.Clone(buf.Bytes())
	buf.Reset()
	if err := jpeg.Encode(&buf, crop, nil); err != nil {
		t.Fatal(err)
	}
	samples["photo.jpg"] = buf.Bytes()
	return samples
}

func TestProjectIconRasterBytes(t *testing.T) {
	for name, data := range projectIconSamples(t) {
		t.Run(name, func(t *testing.T) {
			mime := http.DetectContentType(data)
			if got, err := validateRasterImageBytes(data, mime); err != nil || got != mime {
				t.Fatal(got, err)
			}
			if _, _, err := externalModIconFormat(data); err != nil {
				t.Fatal(err)
			}
			if mime == "image/webp" {
				img, err := decodeBoundedStaticRaster(data, mime, 128)
				if err != nil || img.Bounds() != image.Rect(0, 0, 128, 128) {
					t.Fatal(err)
				}
				_, _, _, alpha := img.At(2, 2).RGBA()
				if (alpha == 65535) != (name == "opaque.webp") {
					t.Fatalf("alpha=%d", alpha)
				}
			}
			if _, err := validateRasterImageBytes(data[:len(data)/2], mime); err == nil {
				t.Fatal("truncation accepted")
			}
			if _, err := validateRasterImageBytes(data, "image/gif"); err == nil {
				t.Fatal("MIME mismatch accepted")
			}
			corrupt := bytes.Clone(data)
			clear(corrupt[10:])
			if _, err := validateRasterImageBytes(corrupt, mime); err == nil {
				t.Fatal("corruption accepted")
			}
		})
	}
	huge := projectIconSamples(t)["opaque.webp"]
	binary.LittleEndian.PutUint16(huge[26:28], 16383)
	binary.LittleEndian.PutUint16(huge[28:30], 16383)
	if _, err := validateRasterImageBytes(huge, "image/webp"); err == nil {
		t.Fatal("oversize raster accepted")
	}
}

func TestProjectImportPolicyAndPermissions(t *testing.T) {
	for _, raw := range []string{"http://cdn.modrinth.com/i", "https://cdn.modrinth.com.evil.test/i", "https://user@cdn.modrinth.com/i", "https://cdn.modrinth.com:443/i", "https://127.0.0.1/i"} {
		u, _ := url.Parse(raw)
		if allowedIconURL(u) {
			t.Fatal(raw)
		}
	}
	for _, kind := range append(simpleProjectTypeValues(), "mod", "modpack") {
		node := projectCreatePermission(kind)
		for _, grant := range []string{"admin.*", "*", node} {
			actor := security.Claims{PermissionRules: []security.PermissionRule{{Code: grant, Allow: true}}}
			if !claimsAllow(actor, node) {
				t.Fatal(kind, grant)
			}
			actor.PermissionRules = append(actor.PermissionRules, security.PermissionRule{Code: node, Allow: false})
			if claimsAllow(actor, node) {
				t.Fatal("explicit deny lost", kind, grant)
			}
		}
		if claimsAllow(security.Claims{}, node) {
			t.Fatal("missing grant", kind)
		}
	}
	for _, method := range []string{"POST", "PUT", "DELETE"} {
		r := httptest.NewRequest(method, "/api/v1/users/me/favorites/summary", nil)
		if (antiAbusePolicy(r, nil).action == "favorite.summary") != (method == "POST") {
			t.Fatal(method)
		}
	}
	for _, path := range []string{"/api/v1/users/me/favorites", "/api/v1/users/me/favorites/summary/write"} {
		if antiAbusePolicy(httptest.NewRequest("POST", path, nil), nil).action != "favorite.write" {
			t.Fatal(path)
		}
	}
}

func TestOSSAdminSafeLifecycleDiagnostics(t *testing.T) {
	rule := aliyunoss.LifecycleRule{Status: aliyunoss.Ptr("Enabled"), AbortMultipartUpload: &aliyunoss.LifecycleRuleAbortMultipartUpload{Days: aliyunoss.Ptr(int32(3))}}
	if err := checkMultipartRules([]aliyunoss.LifecycleRule{rule}, "root"); err != nil {
		t.Fatal(err)
	}
	check := func(want string, err error) {
		t.Helper()
		reason, message := lifecycleDiagnostic(err)
		rr := httptest.NewRecorder()
		rr.Header().Set("X-Request-ID", "trace-safe")
		writeOSSConfigFailure(rr, 503, "lifecycle_policy_error", "lifecycle", reason, message)
		if reason != want || !strings.Contains(rr.Body.String(), "trace-safe") || !strings.Contains(rr.Body.String(), `"unchanged":true`) || strings.Contains(rr.Body.String(), "secret-marker") {
			t.Fatal(reason, rr.Body.String())
		}
	}
	check("timeout", context.DeadlineExceeded)
	check("access_denied", &aliyunoss.ServiceError{StatusCode: 403, Message: "secret-marker"})
	check("endpoint", &aliyunoss.ServiceError{Code: "NoSuchBucket"})
	check("provider_unavailable", errors.New("secret-marker"))
	check("missing", checkMultipartRules(nil, "root"))
	verify := func(want string) { check(want, checkMultipartRules([]aliyunoss.LifecycleRule{rule}, "root")) }
	rule.AbortMultipartUpload.Days = aliyunoss.Ptr(int32(21))
	verify("days")
	rule.Filter = &aliyunoss.LifecycleRuleFilter{}
	verify("filtered")
	rule.Prefix = aliyunoss.Ptr("other")
	verify("prefix")
	rule.Status = aliyunoss.Ptr("Disabled")
	verify("disabled")
}

func TestWaveTwoUploadHeadDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		status    int
		code      string
		multipart bool
		want      string
	}{
		{404, "NoSuchKey", false, "OSS_UPLOAD_OBJECT_MISSING"},
		{404, "NoSuchBucket", false, "OSS_READ_RETRY"},
		{404, "BadErrorResponse", true, "OSS_READ_RETRY"},
		{403, "AccessDenied", false, "OSS_UPLOAD_READ_DENIED"},
		{500, "InternalError", false, "OSS_READ_RETRY"},
	} {
		w := httptest.NewRecorder()
		writeUploadHeadFailure(w, &aliyunoss.ServiceError{StatusCode: tc.status, Code: tc.code, Message: "secret-marker"}, tc.multipart)
		if !strings.Contains(w.Body.String(), tc.want) || strings.Contains(w.Body.String(), "secret-marker") {
			t.Errorf("%s %s", tc.code, w.Body.String())
		}
	}
}
