package httpapi

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"

	aliyunoss "github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss"
)

func writeUploadStorageFailure(w http.ResponseWriter, cfg ossConfigPayload, err error) {
	details := map[string]any{"stage": "configuration", "requestId": w.Header().Get("X-Request-ID")}
	if storageDisabled(cfg, err) {
		details["state"] = "disabled"
		if cfg.revision == [32]byte{} {
			details["state"] = "unconfigured"
		}
		writeAPIError(w, 503, "OSS_STORAGE_DISABLED", "本站未启用文件存储，请联系管理员或暂不上传", 0, details)
		return
	}
	details["state"] = "unavailable"
	writeAPIError(w, 503, "OSS_STORAGE_UNAVAILABLE", "文件存储暂时不可用，请稍后重试", 15, details)
}

type lifecycleViolation string

func (e lifecycleViolation) Error() string { return "OSS lifecycle: " + string(e) }

// The SDK error can contain signed URLs, XML or request headers. Preserve
// the cause for classification without including it in the error string.
type bucketProbeError struct {
	op    string
	cause error
}

func (e *bucketProbeError) Error() string { return "bucket check failed: " + e.op }
func (e *bucketProbeError) Unwrap() error { return e.cause }
func probeFailure(op string, err error) error {
	return &bucketProbeError{op, err}
}

func providerCode(code string) string {
	switch code {
	case "NoSuchLifecycle", "NoSuchLifecycleConfiguration", "NoSuchBucket", "PermanentRedirect", "InvalidRegion",
		"InvalidBucketName", "AuthorizationHeaderMalformed", "InvalidAccessKeyId", "SignatureDoesNotMatch", "InvalidSecurityToken",
		"InvalidToken", "ExpiredToken", "RequestTimeTooSkewed", "AccessDenied", "InvalidDigest", "BadDigest", "MissingContentMD5",
		"MalformedXML", "InvalidRequest", "InvalidArgument", "NotImplemented", "MethodNotAllowed", "SlowDown", "ServiceUnavailable":
		return code
	}
	return "unknown"
}

func writeLifecycleFailure(w http.ResponseWriter, err error, save bool) {
	reason, message := lifecycleDiagnostic(err)
	op, code, status := "policy", "", 0
	var probe *bucketProbeError
	if errors.As(err, &probe) {
		op = probe.op
	}
	var api *aliyunoss.ServiceError
	if errors.As(err, &api) {
		code, status = providerCode(api.Code), api.StatusCode
	}
	requestID := w.Header().Get("X-Request-ID")
	slog.Warn("bucket lifecycle rejected", "request_id", requestID, "stage", "lifecycle", "operation", op, "reason", reason, "provider_status", status, "provider_code", code)
	details := map[string]any{"stage": "lifecycle", "operation": op, "reason": reason, "requestId": requestID}
	if status != 0 {
		details["providerStatus"] = status
		details["providerCode"] = code
	}
	if save {
		details["unchanged"] = true
		message += "。本次未保存更改"
	} else if op == "put_lifecycle" || op == "readback" {
		message += "。请重新读取存储桶规则确认结果"
	}
	writeAPIError(w, http.StatusServiceUnavailable, storagePolicyError(err), message, 0, details)
}

// Return only allowlisted reasons, never provider payloads, signed endpoints,
// credentials or arbitrary values from the settings form.
func lifecycleDiagnostic(err error) (string, string) {
	var violation lifecycleViolation
	var api *aliyunoss.ServiceError
	var network net.Error
	var probe *bucketProbeError
	operation := "读取生命周期规则"
	if errors.As(err, &probe) {
		switch probe.op {
		case "acl":
			operation = "读取存储桶 ACL"
		case "public_access_block":
			operation = "读取阻止公共访问设置"
		case "anonymous_head":
			operation = "验证匿名访问"
		case "versioning":
			operation = "读取版本控制状态"
		case "put_lifecycle":
			operation = "写入生命周期规则"
		case "readback":
			operation = "回读生命周期规则"
		}
	}
	switch {
	case errors.As(err, &violation):
		switch violation {
		case "unattested_delivery_origin":
			return string(violation), "分发域名未经私有访问确认。请留空或使用与 API 相同的端点。独立域名须由运维确认私有后加入 MCMODS_OSS_PRIVATE_ORIGINS"
		case "public_acl", "anonymous_read", "unsafe":
			return string(violation), "请将存储桶设为私有并禁止匿名读取"
		case "block_disabled":
			return string(violation), "请启用存储桶的阻止公共访问设置"
		case "anonymous_probe_inconclusive":
			return string(violation), "匿名读取探测未返回 403，无法确认私有访问"
		case "versioned":
			return string(violation), "请选择从未启用版本控制的存储桶"
		case "expiration":
			return string(violation), "请移除覆盖存储根目录或其子目录的自动过期规则"
		case "malformed_policy":
			return string(violation), "无法安全解析生命周期规则，请核对服务端点和规则 XML"
		case "readback_mismatch":
			return string(violation), "回读的清理范围或天数与提交的规则不一致"
		case "missing", "disabled", "prefix", "filtered", "days":
			return string(violation), "请启用覆盖存储根目录且无额外筛选条件的未完成分片清理规则，期限为 1–7 天"
		}
		return "probe_unavailable", "无法确认存储访问权限或版本状态"
	case errors.Is(err, context.DeadlineExceeded) || errors.As(err, &network) && network.Timeout():
		return "timeout", operation + "超时，请检查网络后重试"
	case errors.As(err, &api):
		switch api.Code {
		case "SignatureDoesNotMatch", "InvalidAccessKeyId", "InvalidSecurityToken", "InvalidToken", "ExpiredToken", "RequestTimeTooSkewed":
			return "credentials", operation + "失败，请核对凭据、临时令牌、签名区域和系统时间"
		}
		if api.StatusCode == 401 || api.StatusCode == 403 {
			return "access_denied", operation + "被拒绝，请核对凭据和对应的存储桶权限"
		}
		switch api.Code {
		case "NoSuchLifecycle", "NoSuchLifecycleConfiguration":
			if api.StatusCode == 404 {
				return "missing", "存储桶尚未配置生命周期，请设置 1–7 天的未完成分片清理规则"
			}
		case "InvalidDigest", "BadDigest", "MissingContentMD5":
			return "checksum", "服务拒绝了生命周期请求的 Content-MD5，请核对网关和协议"
		case "MalformedXML":
			return "malformed_policy", "服务拒绝了生命周期 XML，请核对存储提供商和协议"
		case "NotImplemented", "MethodNotAllowed":
			return "unsupported", "当前端点不支持" + operation
		case "NoSuchBucket", "PermanentRedirect", "InvalidRegion", "InvalidBucketName", "AuthorizationHeaderMalformed":
			return "endpoint", "请核对存储桶、区域与服务端点"
		}
	case errors.As(err, &network):
		return "connection", "请检查服务端点、网络及证书"
	}
	return "provider_unavailable", operation + "失败，请检查端点及服务状态后重试"
}

func writeOSSConfigFailure(w http.ResponseWriter, status int, code, stage, reason, message string) {
	details := map[string]any{"requestId": w.Header().Get("X-Request-ID"), "stage": stage, "reason": reason, "unchanged": true}
	if stage == "commit" {
		details["unchanged"] = nil
		message = "保存结果未知，请重新读取当前配置后再试"
	} else {
		message += "。本次未保存更改"
	}
	writeAPIError(w, status, code, message, 0, details)
}

// A missing unconfirmed PUT (e.g. blocked by browser policy) cannot be
// recovered by repeatedly completing the same ticket. Leave quota and raw
// cleanup fenced until the original signed PUT expires.
func writeUploadHeadFailure(w http.ResponseWriter, err error, multipart bool) {
	var service *aliyunoss.ServiceError
	if !multipart && errors.As(err, &service) {
		if isOSSRawObjectAbsent(err) || service.StatusCode == 404 && service.Code == "BadErrorResponse" {
			writeAPIError(w, http.StatusConflict, "OSS_UPLOAD_OBJECT_MISSING", "未找到上传文件，请检查上传连接和浏览器拦截提示后重新上传", 0, map[string]any{"action": "reupload"})
			return
		}
		if service.StatusCode == 403 || service.StatusCode == 401 {
			writeAPIError(w, http.StatusServiceUnavailable, "OSS_UPLOAD_READ_DENIED", "无法核对已上传文件，请检查上传是否成功，并联系管理员核对存储读取权限", 0, map[string]any{"action": "check_upload"})
			return
		}
	}
	writeOSSVerificationError(w, err)
}

func writeOSSVerificationError(w http.ResponseWriter, err error) {
	if errors.Is(err, errOSSByteMismatch) {
		writeError(w, http.StatusUnprocessableEntity, "OSS source bytes do not match the declared size and SHA256")
		return
	}
	writeAPIError(w, 503, "OSS_READ_RETRY", "暂时无法读取上传对象，请用原票据重试完成", 1, nil)
}
