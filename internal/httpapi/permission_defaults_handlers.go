package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5"

	"mcmods-cn-backend/internal/systemactor"
)

const permissionDefaultsSettingKey = "permission.default_roles"

type permissionDefaultsPayload struct {
	RegisteredRole string `json:"registeredRole"`
	BannedRole     string `json:"bannedRole"`
}

type updateUserStatusRequest struct {
	Status string `json:"status"`
}

func (s *Server) getPermissionDefaults(w http.ResponseWriter, r *http.Request) {
	payload, err := permissionDefaultsFromSettingsWithQueryer(r.Context(), s.db)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "读取默认权限组失败")
		return
	}
	writeJSON(w, http.StatusOK, payload)
}

func (s *Server) updatePermissionDefaults(w http.ResponseWriter, r *http.Request) {
	var payload permissionDefaultsPayload
	if err := decodeJSON(r, &payload); err != nil {
		writeError(w, http.StatusBadRequest, "请求格式不正确")
		return
	}
	payload = normalizePermissionDefaults(payload)
	if payload.RegisteredRole != "" && payload.RegisteredRole == payload.BannedRole {
		writeError(w, http.StatusBadRequest, "新注册用户权限组和封禁用户权限组不能相同")
		return
	}
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "保存默认权限组失败")
		return
	}
	defer tx.Rollback(r.Context())
	if !requireRoleGraphWriterTx(w, r, tx) {
		return
	}
	for _, role := range []string{payload.RegisteredRole, payload.BannedRole} {
		if role == "" {
			continue
		}
		var exists bool
		if err = tx.QueryRow(r.Context(), `select exists(select 1 from roles where code=$1 and status='active')`, role).Scan(&exists); err != nil {
			writeError(w, http.StatusInternalServerError, "读取权限组失败")
			return
		}
		if !exists {
			writeError(w, http.StatusBadRequest, "权限组不存在: "+role)
			return
		}
	}
	raw, _ := json.Marshal(payload)
	_, err = tx.Exec(
		r.Context(),
		`insert into system_settings (key, value, updated_by, updated_at)
		 values ($1, $2::jsonb, $3, now())
		 on conflict (key) do update
		 set value = excluded.value, updated_by = excluded.updated_by, updated_at = now()`,
		permissionDefaultsSettingKey,
		string(raw),
		currentClaims(r).Subject,
	)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "保存默认权限组失败")
		return
	}
	if err = tx.Commit(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, "保存默认权限组失败")
		return
	}
	writeJSON(w, http.StatusOK, payload)
}

func (s *Server) updateUserStatus(w http.ResponseWriter, r *http.Request) {
	identity, ok := s.pathUserIdentity(w, r)
	if !ok {
		return
	}
	userID := identity.InternalID
	var request updateUserStatusRequest
	if err := decodeJSON(r, &request); err != nil {
		writeError(w, http.StatusBadRequest, "请求格式不正确")
		return
	}
	request.Status = strings.ToLower(strings.TrimSpace(request.Status))
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "修改用户状态失败")
		return
	}
	defer tx.Rollback(r.Context())
	if !lockAccountMutationUsers(w, r, tx, userID) {
		return
	}
	var username, email string
	if err = tx.QueryRow(r.Context(), `select username,email from users where id=$1 for update`, userID).Scan(&username, &email); err != nil {
		if err == pgx.ErrNoRows {
			writeError(w, http.StatusNotFound, "用户不存在")
			return
		}
		writeError(w, http.StatusInternalServerError, "修改用户状态失败")
		return
	}
	actor, ok := requireCurrentWritePermission(w, r, tx, "user.write")
	if !ok {
		return
	}
	if !validSecurityManagedUserStatus(username, email, request.Status) {
		writeError(w, http.StatusBadRequest, "用户状态不正确")
		return
	}
	tag, err := tx.Exec(r.Context(), `update users set status = $2, updated_at = now() where id = $1`, userID, request.Status)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "修改用户状态失败")
		return
	}
	if tag.RowsAffected() == 0 {
		writeError(w, http.StatusNotFound, "用户不存在")
		return
	}
	if request.Status == "banned" {
		if err := s.assignConfiguredRoleTx(r.Context(), tx, userID, "banned"); err != nil {
			writeError(w, http.StatusInternalServerError, "分配封禁权限组失败")
			return
		}
	} else if err := s.removeConfiguredRoleTx(r.Context(), tx, userID, "banned"); err != nil {
		writeError(w, http.StatusInternalServerError, "移除封禁权限组失败")
		return
	}
	if err := s.auditPermissionChangeTx(r.Context(), tx, actor.Subject, &userID, "update_user_status", map[string]any{"status": request.Status}); err != nil {
		writeError(w, http.StatusInternalServerError, "记录用户状态变更失败")
		return
	}
	if err = enqueueRequestActivityTx(r, tx); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to persist account governance activity")
		return
	}
	if err := tx.Commit(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, "修改用户状态失败")
		return
	}
	if !s.requireSecurityVersionRefresh(w, r, "update_user_status", userID,
		s.refreshAuthVersionForIdentity(r.Context(), userID, identity.PublicID),
		s.refreshPermissionVersion(r.Context(), userID)) {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": r.PathValue("id"), "status": request.Status})
}

func validSecurityManagedUserStatus(username, email, status string) bool {
	if username == systemactor.AutobotUsername && strings.EqualFold(email, systemactor.AutobotEmail) {
		return status == systemactor.AutobotStatus || status == "disabled" || status == "deleted"
	}
	return status == "active" || status == "banned" || status == "disabled" || status == "deleted"
}

func permissionDefaultsFromSettingsWithQueryer(ctx context.Context, query revisionQuery) (permissionDefaultsPayload, error) {
	var payload permissionDefaultsPayload
	var raw []byte
	err := query.QueryRow(ctx, `select value from system_settings where key = $1`, permissionDefaultsSettingKey).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return payload, nil
	}
	if err != nil {
		return payload, err
	}
	if err = json.Unmarshal(raw, &payload); err != nil {
		return permissionDefaultsPayload{}, err
	}
	return normalizePermissionDefaults(payload), nil
}

func normalizePermissionDefaults(payload permissionDefaultsPayload) permissionDefaultsPayload {
	payload.RegisteredRole = normalizeCode(payload.RegisteredRole)
	payload.BannedRole = normalizeCode(payload.BannedRole)
	return payload
}

func (s *Server) assignConfiguredRoleTx(ctx context.Context, tx pgx.Tx, userID int64, kind string) error {
	defaults, err := permissionDefaultsFromSettingsWithQueryer(ctx, tx)
	if err != nil {
		return err
	}
	role := defaults.RegisteredRole
	if kind == "banned" {
		role = defaults.BannedRole
	}
	return replaceAccountStatusRoleTx(ctx, tx, userID, kind, role)
}

func (s *Server) removeConfiguredRoleTx(ctx context.Context, tx pgx.Tx, userID int64, kind string) error {
	return replaceAccountStatusRoleTx(ctx, tx, userID, kind, "")
}
