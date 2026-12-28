package httpapi

import (
	"context"
	"errors"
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

// Return only allowlisted reasons, never provider payloads, signed endpoints,
// credentials or arbitrary values from the settings form.
func lifecycleDiagnostic(err error) (string, string) {
	var violation lifecycleViolation
	var api *aliyunoss.ServiceError
	var network net.Error
	switch {
	case errors.As(err, &violation):
		if storagePolicyError(err) == "unsafe_storage" {
			return string(violation), "存储必须为私有、未开启版本控制、无自动过期规则，且已确认分发域名安全"
		}
		if violation == "unknown" {
			return "probe_unavailable", "无法确认存储访问权限或版本状态"
		}
		return string(violation), "请启用覆盖存储根目录且无筛选条件的未完成分片清理规则，期限为 1–7 天"
	case errors.Is(err, context.DeadlineExceeded) || errors.As(err, &network) && network.Timeout():
		return "timeout", "生命周期查询超时，请检查网络后重试"
	case errors.As(err, &api):
		switch api.Code {
		case "NoSuchLifecycle", "NoSuchLifecycleConfiguration":
			return "missing", "请设置 1–7 天的未完成分片清理规则"
		case "NoSuchBucket", "PermanentRedirect", "InvalidRegion", "InvalidBucketName", "AuthorizationHeaderMalformed":
			return "endpoint", "请核对存储桶、区域与服务端点"
		}
		if api.StatusCode == 401 || api.StatusCode == 403 {
			return "access_denied", "请核对凭据及读取存储桶生命周期的权限"
		}
	case errors.As(err, &network):
		return "connection", "请检查服务端点、网络及证书"
	}
	return "provider_unavailable", "无法读取存储桶生命周期，请检查端点及服务状态后重试"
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
