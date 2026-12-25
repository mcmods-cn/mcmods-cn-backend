package httpapi

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strings"

	"github.com/jackc/pgx/v5"
)

// The cause may contain a signed URL. Only send and log stable, safe fields.
type projectIconError struct {
	code, stage string
	cause       error
}

func (e *projectIconError) Error() string {
	if e.stage == "url" {
		return "项目图片地址无效"
	}
	return e.code
}

func (e *projectIconError) Unwrap() error { return e.cause }

func iconFailure(code, stage string, err error) error { return &projectIconError{code, stage, err} }

func storageDisabled(cfg ossConfigPayload, err error) bool {
	var configErr *OSSConfigError
	return !cfg.Enabled && cfg.failure == nil && !errors.As(err, &configErr) && errors.Is(err, errOSSConfigurationUnavailable)
}

func iconStorageFailure(cfg ossConfigPayload, err error) error {
	if storageDisabled(cfg, err) {
		stage := "disabled"
		if cfg.revision == [32]byte{} {
			stage = "unconfigured"
		}
		return iconFailure("PROJECT_IMAGE_STORAGE_DISABLED", stage, err)
	}
	return iconFailure("PROJECT_IMAGE_STORAGE_UNAVAILABLE", "configuration", err)
}

func writeProjectIconFailure(w http.ResponseWriter, err error) bool {
	var e *projectIconError
	if !errors.As(err, &e) {
		return false
	}
	status, message, retry := 422, "项目图片地址或内容无效，请更换图片或删除后提交", false
	switch e.code {
	case "PROJECT_IMAGE_STORAGE_DISABLED":
		message = "本站未启用图片存储。请删除项目图片后提交，稍后可重新上传"
	case "PROJECT_IMAGE_STORAGE_UNAVAILABLE":
		status, message, retry = 503, "图片存储暂时不可用，请稍后重试或删除项目图片后提交", true
	case "PROJECT_IMAGE_FETCH_FAILED":
		status, message, retry = 502, "无法下载来源图片，请重试、上传本地图片或删除项目图片后提交", true
	}
	id := w.Header().Get("X-Request-ID")
	slog.Warn("project image rejected", "request_id", id, "stage", e.stage, "code", e.code, "status", status)
	writeAPIError(w, status, e.code, message, 0, map[string]any{"fields": []string{"iconUrl"}, "stage": e.stage, "requestId": id, "retryable": retry, "canRemoveIcon": true})
	return true
}

func allowedIconURL(u *url.URL) bool {
	return u != nil && u.Scheme == "https" && u.User == nil && u.Port() == "" && isAllowedExternalModIconHost(u.Hostname())
}

// A draft ID can change after cropping. Its suffix is descriptive only.
func projectUploadPurpose(kind, source string) bool {
	prefix := kind + "_icon:"
	if kind != "mod" && kind != "modpack" {
		prefix = "simple_project_icon:" + kind + ":"
	}
	suffix, ok := strings.CutPrefix(source, prefix)
	return ok && suffix != "" && !strings.Contains(suffix, ":")
}

// Re-run under the business transaction's row lock after remote work. Public
// visibility and other uploads by the same actor cannot authorize an import.
func importedIconFile(ctx context.Context, q revisionQuery, cfg ossConfigPayload, key string, actor int64, opts externalImageMirrorOptions, lock bool) (bool, error) {
	statement := `select file.source,file.category,exists(select from oss_upload_byte_bindings binding
 where binding.file_id=file.id and ` + ossByteBindingCurrentFileProofSQL + `)
 from oss_files file where file.bucket=$1 and file.object_key=$2 and file.uploader_id=$3
 and (file.api_endpoint=$4 or (file.api_endpoint='' and file.endpoint=$4)) and file.region=$5
 and file.status='active' and file.scan_status in ('clean','trusted_generated')
 and lower(btrim(split_part(file.content_type,';',1)))=any($6::text[])
 and not exists(select from oss_object_deletion_outbox d where d.oss_file_id=file.id
 and (d.reason<>$7 or d.status<>'pending' or d.attempts<>0 or d.next_attempt_at<=clock_timestamp()))`
	if lock {
		statement += " for share of file"
	}
	var source, category string
	var bound bool
	err := q.QueryRow(ctx, statement, cfg.Bucket, key, actor, cfg.Endpoint, cfg.Region, safeRasterContentTypes, externalAdoptionExpiry).Scan(&source, &category, &bound)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, errInvalidStoredProjectIcon
	}
	if err != nil {
		return false, err
	}
	if source == opts.source && category == opts.category {
		return false, nil
	}
	if bound && projectUploadPurpose(opts.projectType, source) && category == ossUserCategory(actor, normalizeObjectSegment(source)) {
		return true, nil
	}
	return false, errInvalidStoredProjectIcon
}

func validateCreationIcon(ctx context.Context, tx pgx.Tx, cfg ossConfigPayload, raw, method, kind, projectID string, actor int64) (string, error) {
	if raw == "" {
		return "", nil
	}
	if cfg.failure != nil {
		return "", iconStorageFailure(cfg, cfg.failure)
	}
	if method != "manual" {
		key, ok := storedOSSObjectKey(cfg, raw)
		if !ok || !cfg.Enabled {
			return "", iconFailure("PROJECT_IMAGE_STORAGE_UNAVAILABLE", "configuration", errOSSConfigurationUnavailable)
		}
		_, err := importedIconFile(ctx, tx, cfg, key, actor, projectIconOptions(kind, projectID, actor), true)
		if err != nil {
			return "", iconBindingFailure(err)
		}
		return ossStoredObjectURL(cfg, key), nil
	}
	return validateManualIcon(ctx, tx, cfg, raw, actor)
}

// Revisions use the same authorization and errors as manual creation. Read
// settings through the writing transaction so an unavailable configuration
// cannot make an internal object look like an ordinary external URL.
func (s *Server) validateRevisionIcon(ctx context.Context, tx pgx.Tx, raw string, actor int64) (string, error) {
	if raw == "" {
		return "", nil
	}
	cfg, err := s.ossConfigFromSettingsStrictWithQueryer(ctx, tx)
	if err != nil {
		return "", iconStorageFailure(cfg, err)
	}
	return validateManualIcon(ctx, tx, cfg, raw, actor)
}

func validateManualIcon(ctx context.Context, tx pgx.Tx, cfg ossConfigPayload, raw string, actor int64) (string, error) {
	canonical, err := validateStoredProjectIconURL(ctx, tx, cfg, raw, actor)
	if err != nil {
		return "", iconBindingFailure(err)
	}
	return canonical, nil
}

func iconBindingFailure(err error) error {
	if errors.Is(err, errInvalidStoredProjectIcon) || errors.Is(err, errUnsupportedExternalModIcon) {
		return iconFailure("PROJECT_IMAGE_INVALID", "binding", err)
	}
	return iconFailure("PROJECT_IMAGE_STORAGE_UNAVAILABLE", "binding", err)
}
