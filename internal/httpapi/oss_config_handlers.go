package httpapi

import (
	"context"
	"crypto/sha256"
	"errors"
	"log/slog"
	"net/http"
	"time"
)

// Never alter a bucket as a side effect of a settings save, startup or
// periodic health check. Initialization requires a separate operator request.
func (s *Server) adminBucketLifecycle(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	r.Body = http.MaxBytesReader(w, r.Body, 32<<10)
	var request bucketLifecycleRequest
	if decodeJSON(r, &request) != nil {
		writeError(w, 400, "生命周期请求格式不正确")
		return
	}
	client, err := request.client(s.cfg.Env, http.DefaultTransport)
	if err != nil {
		writeAPIError(w, 400, "OSS_CONFIG_INVALID", "请核对提供商、允许的服务端点、区域、桶名、根目录和凭据", 0, nil)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()
	initialized := false
	if request.InitializeIfMissing {
		// Serialize initializations across replicas. Do not lock the live
		// settings row or the upload gate across provider I/O.
		tx, err := s.db.Begin(ctx)
		if err != nil {
			writeError(w, 503, "暂时无法核实操作权限")
			return
		}
		defer tx.Rollback(context.WithoutCancel(ctx))
		var locked bool
		if err = tx.QueryRow(ctx, `select pg_try_advisory_xact_lock(hashtextextended('oss-lifecycle:'||$1,0))`, request.Bucket).Scan(&locked); err != nil || !locked {
			writeError(w, 409, "无法锁定存储桶生命周期配置，请稍后重试")
			return
		}
		if _, ok := requireCurrentWritePermission(w, r.WithContext(ctx), tx, "oss.write"); !ok {
			return
		}
		put := client.put
		client.put = func(ctx context.Context, prefix string) error {
			slog.Info("initializing missing bucket lifecycle", "request_id", w.Header().Get("X-Request-ID"), "provider", request.Provider, "actor", currentClaims(r).Subject)
			if err := put(ctx, prefix); err != nil {
				return err
			}
			initialized = true
			return nil
		}
	}
	if err = checkBucketRules(ctx, client, request.Prefix, request.InitializeIfMissing); err != nil {
		writeLifecycleFailure(w, err, false)
		return
	}
	writeJSON(w, 200, map[string]any{"lifecycleVerified": true, "initialized": initialized, "settingsChanged": false})
}

func (s *Server) getOSSConfig(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	payload, err := readOSSConfig(r.Context(), s.db, s.cfg.SettingsEncryptionKey, s.cfg.SettingsEncryptionKeyPrevious)
	if err != nil {
		writeAPIError(w, http.StatusServiceUnavailable, OSSFailureState(err), "读取 OSS 配置失败", 0, nil)
		return
	}
	view := redactOSSConfig(payload)
	view["bucketAccess"] = inspectBucketAccess(r.Context(), payload, s.cfg.Env)
	if s.cfg.OSSGate != nil {
		view["health"] = s.cfg.OSSGate.Health()
	}
	writeJSON(w, http.StatusOK, view)
}

func (s *Server) updateOSSConfig(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	var payload ossConfigPayload
	if err := decodeJSON(r, &payload); err != nil {
		writeOSSConfigFailure(w, 400, "OSS_CONFIG_INVALID", "validation", "json", "请求格式不正确")
		return
	}
	ctx := r.Context()
	before, err := readOSSConfig(ctx, s.db, s.cfg.SettingsEncryptionKey, s.cfg.SettingsEncryptionKeyPrevious)
	if err != nil {
		writeOSSConfigFailure(w, 503, "OSS_CONFIG_UNAVAILABLE", "read", OSSFailureState(err), "请检查设置密钥和数据库连接")
		return
	}
	// Compare the browser's snapshot before provider checks. The locked
	// comparison below closes the gap between those checks and persistence.
	if payload.EditRevision != ossEditRevision(before) {
		writeOSSConfigFailure(w, 409, "OSS_CONFIG_CHANGED", "revision", "changed", "OSS 配置已变化，请刷新后重试")
		return
	}
	payload.EditRevision = ""
	if err = prepareOSSSettings(&payload, before, s.cfg.Env); err != nil {
		reason, message := "settings", "请核对扩展名和凭据，切换存储位置时请重新输入密钥"
		if errors.Is(err, errInvalidOSSEndpoint) {
			reason, message = "endpoint", "请核对桶名、区域、HTTPS 端点及允许的服务主机"
		}
		writeOSSConfigFailure(w, 400, "OSS_CONFIG_INVALID", "validation", reason, message)
		return
	}
	if payload.Enabled {
		// Resolve the exact root against a snapshot. Roll back the tentative
		// reservation before any provider call and repeat under the writer lock.
		probe, e := s.db.Begin(ctx)
		if e != nil {
			writeOSSConfigFailure(w, 503, "OSS_CONFIG_UNAVAILABLE", "transaction", "probe", "请稍后重试")
			return
		}
		e = reserveLocationPrefix(ctx, probe, before, &payload)
		_ = probe.Rollback(ctx)
		if e != nil {
			writeOSSConfigFailure(w, 503, "oss_namespace_unavailable", "namespace", "probe", "无法确认独立存储路径，请核对根目录归属")
			return
		}
		if e = checkOSSLifecycleOnce(ctx, payload); e != nil {
			writeLifecycleFailure(w, e, true)
			return
		}
	}
	checkedPrefix := payload.Prefix
	raw, err := s.sealSystemSetting(payload)
	if err != nil {
		writeOSSConfigFailure(w, 500, "OSS_CONFIG_UNAVAILABLE", "seal", "encryption", "请检查设置加密密钥")
		return
	}
	gate := s.cfg.OSSGate
	if gate != nil {
		gate.Check.Lock()
		defer gate.Check.Unlock()
	}
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeOSSConfigFailure(w, 503, "OSS_CONFIG_UNAVAILABLE", "transaction", "begin", "请稍后重试或检查设置数据库")
		return
	}
	defer tx.Rollback(r.Context())
	// Serialize masked saves, including the initially absent setting, so an
	// omitted secret cannot restore a credential replaced by another admin.
	if _, err = tx.Exec(r.Context(), `select pg_advisory_xact_lock(hashtextextended('system-settings:oss.aliyun',0))`); err != nil {
		writeOSSConfigFailure(w, 503, "OSS_CONFIG_UNAVAILABLE", "transaction", "lock", "请稍后重试或检查设置数据库")
		return
	}
	// Exclude issuance for the entire dependency check and storage swap.
	if _, err = tx.Exec(ctx, `select 1 from system_settings where key='oss.aliyun' for update`); err != nil {
		writeOSSConfigFailure(w, 503, "OSS_CONFIG_UNAVAILABLE", "transaction", "lock", "配置暂不可用")
		return
	}
	current, err := readOSSConfig(r.Context(), tx, s.cfg.SettingsEncryptionKey, s.cfg.SettingsEncryptionKeyPrevious)
	if err != nil {
		writeOSSConfigFailure(w, 503, "OSS_CONFIG_UNAVAILABLE", "reread", OSSFailureState(err), "请稍后重试或检查设置数据库")
		return
	}
	if payload.Bucket != "" && payload.Endpoint != "" {
		if err = reserveLocationPrefix(r.Context(), tx, current, &payload); err != nil {
			writeOSSConfigFailure(w, 503, "oss_namespace_unavailable", "namespace", "reserve", "无法确认独立存储路径，请核对根目录归属")
			return
		}
	}
	if before.revision != current.revision || payload.Prefix != checkedPrefix {
		writeOSSConfigFailure(w, 409, "OSS_CONFIG_CHANGED", "revision", "changed", "OSS 配置或根目录已变化，请刷新后重试")
		return
	}
	if _, ok := requireCurrentWritePermission(w, r, tx, "oss.write"); !ok {
		return
	}
	if current.Bucket != "" && (storageLocation(current.Bucket, current.Endpoint) != storageLocation(payload.Bucket, payload.Endpoint) || current.Region != payload.Region || current.UseCName != payload.UseCName || ossRoot(current.Prefix) != ossRoot(payload.Prefix)) {
		var busy bool
		err = tx.QueryRow(ctx, `select exists(select from oss_files where status<>'deleted') or exists(select from oss_upload_intents where state in ('issued','quarantined')) or exists(select from oss_object_inventory)
 or exists(select from oss_multipart_sessions where status not in ('completed','aborted'))
 or exists(select from oss_upload_byte_bindings where status in ('preparing','cleanup_pending') or (status='discarded' and (isfinite(lease_expires_at) or reconcile_hold<>'')))
 or exists(select from oss_object_deletion_outbox where status<>'completed') or exists(select from oss_rehome_jobs where status in ('queued','processing','dead'))`).Scan(&busy)
		if err != nil || busy {
			writeOSSConfigFailure(w, 409, "OSS_DRAIN_REQUIRED", "namespace", "dependencies", "请先迁移存储并清空待处理任务")
			return
		}
	}
	var persisted []byte
	err = tx.QueryRow(
		r.Context(),
		`insert into system_settings (key, value, updated_by, updated_at)
		 values ('oss.aliyun', $1::jsonb, $2, now())
		 on conflict (key) do update
		 set value = excluded.value, updated_by = excluded.updated_by, updated_at = now() returning value`,
		raw,
		currentClaims(r).Subject,
	).Scan(&persisted)
	if err != nil {
		writeOSSConfigFailure(w, 500, "OSS_CONFIG_SAVE_FAILED", "persist", "write", "保存 OSS 配置失败")
		return
	}
	if err = enqueueRequestActivityTx(r, tx); err != nil {
		writeOSSConfigFailure(w, 500, "OSS_CONFIG_SAVE_FAILED", "persist", "activity", "保存操作记录失败")
		return
	}
	if gate != nil {
		gate.Switch.Lock()
	}
	if err = tx.Commit(r.Context()); err != nil {
		if gate != nil {
			gate.Switch.Unlock()
		}
		writeOSSConfigFailure(w, 500, "OSS_CONFIG_SAVE_FAILED", "commit", "unknown", "保存 OSS 配置失败")
		return
	}
	state := "disabled"
	if payload.Enabled {
		state = "ready"
	}
	payload.revision = sha256.Sum256(persisted)
	gate.Publish(state, payload.revision)
	if gate != nil {
		gate.Switch.Unlock()
	}
	s.writeAppLog(r.Context(), "admin_operation", "info", "update_oss_config", payload.Bucket, currentClaims(r).Subject, r, http.StatusOK, 0, map[string]any{"enabled": payload.Enabled})
	view := redactOSSConfig(payload)
	if s.cfg.OSSGate != nil {
		view["health"] = s.cfg.OSSGate.Health()
	}
	writeJSON(w, http.StatusOK, view)
}
