package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/jackc/pgx/v5"

	"mcmods-cn-backend/internal/domain"
	"mcmods-cn-backend/internal/security"
)

type adminCreateUserRequest struct {
	Username string   `json:"username"`
	Email    string   `json:"email"`
	Password string   `json:"password"`
	Status   string   `json:"status"`
	Roles    []string `json:"roles"`
}

type roleRequest struct {
	Version           int64                        `json:"version"`
	ConfirmClear      bool                         `json:"confirmClear"`
	Code              string                       `json:"code"`
	Name              string                       `json:"name"`
	Description       string                       `json:"description"`
	Translations      domain.LocalizedTexts        `json:"translations"`
	Weight            int                          `json:"weight"`
	Parents           []string                     `json:"parents"`
	Permissions       []string                     `json:"permissions"`
	PermissionEntries []domain.RolePermissionEntry `json:"permissionEntries"`
}

type permissionNodeRequest struct {
	Revision     string                `json:"revision,omitempty"`
	Code         string                `json:"code"`
	Module       string                `json:"module"`
	Name         string                `json:"name"`
	Description  string                `json:"description"`
	Translations domain.LocalizedTexts `json:"translations"`
}

type userPermissionEntry struct {
	Code      string `json:"code"`
	Allow     bool   `json:"allow"`
	ExpiresAt string `json:"expiresAt,omitempty"`
	Source    string `json:"source,omitempty"`
	SourceKey string `json:"sourceKey,omitempty"`
	Editable  bool   `json:"editable,omitempty"`
}

type updateUserPermissionsRequest struct {
	Version      int64                 `json:"version"`
	ConfirmClear bool                  `json:"confirmClear"`
	Permissions  []userPermissionEntry `json:"permissions"`
}

var roleCodePattern = regexp.MustCompile(`^[a-z][a-z0-9_]*(\.[a-zA-Z0-9_*:\[\]<>-]+)*$`)
var permissionCodePattern = regexp.MustCompile(`^[a-z][a-z0-9]*(\.[a-zA-Z0-9_*:\[\]<>-]+)+$`)

func (s *Server) permissionCatalog(w http.ResponseWriter, r *http.Request) {
	limit, ok := parsePageLimit(r.URL.Query().Get("limit"), 50, 100)
	cursor, err := catalogPageKey(r, "permission-catalog", limit)
	if !ok || err != nil {
		writeError(w, 400, "invalid role page")
		return
	}
	ctx := r.Context()
	tx, err := s.db.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		reviewReadError(w, err, "permission catalog")
		return
	}
	defer tx.Rollback(ctx)
	roles, next, err := readRolePage(ctx, tx, cursor, limit)
	if err != nil {
		reviewReadError(w, err, "role grants")
		return
	}
	var version string
	if err = tx.QueryRow(ctx, `select encode(sha256(convert_to(coalesce(string_agg(`+permissionRevisionSQL+` ,'' order by code),''),'UTF8')),'hex') from permissions`).Scan(&version); err != nil {
		reviewReadError(w, err, "permission revision")
		return
	}
	result := map[string]any{"roles": roles, "nextCursor": next, "hasMore": next != "", "permissionVersion": version}
	if version != r.URL.Query().Get("permissionVersion") {
		permissions, err := readPermissions(ctx, tx)
		if err != nil {
			reviewReadError(w, err, "permission dictionary")
			return
		}
		result["permissions"] = permissions
	}
	if err = tx.Commit(ctx); err != nil {
		reviewReadError(w, err, "permission catalog")
		return
	}
	writeJSON(w, 200, result)
}

func (s *Server) createPermission(w http.ResponseWriter, r *http.Request) {
	var req permissionNodeRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "请求格式不正确")
		return
	}
	req.Code = normalizeCode(req.Code)
	req.Module = strings.TrimSpace(req.Module)
	req.Name = strings.TrimSpace(req.Name)
	req.Description = strings.TrimSpace(req.Description)
	req.Translations = normalizeLocalizedTexts(req.Translations)
	if err := validatePermissionNode(req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	translationsJSON, err := localizedTextsJSON(req.Translations)
	if err != nil {
		writeError(w, http.StatusBadRequest, "权限翻译格式不正确")
		return
	}
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "数据库事务创建失败")
		return
	}
	defer tx.Rollback(r.Context())
	// A missing revision is create-only. An edit cannot resurrect a deleted node.
	statement := `insert into permissions(code,module,name,description,translations)
        values ($1,$2,$3,$4,$5) on conflict(code) do nothing`
	args := []any{req.Code, req.Module, req.Name, req.Description, translationsJSON}
	if req.Revision != "" {
		statement = `update permissions set module=$2,name=$3,description=$4,translations=$5
            where code=$1 and ` + permissionRevisionSQL + `=$6`
		args = append(args, req.Revision)
	}
	tag, err := tx.Exec(r.Context(), statement, args...)
	if err == nil && tag.RowsAffected() != 1 {
		var current domain.Permission
		var raw []byte
		err = tx.QueryRow(r.Context(), `select code,module,name,description,translations,`+permissionRevisionSQL+` from permissions where code=$1`, req.Code).Scan(&current.Code, &current.Module, &current.Name, &current.Description, &raw, &current.Revision)
		if err == nil || errors.Is(err, pgx.ErrNoRows) {
			current.Translations = parseLocalizedTexts(raw)
			writeAPIError(w, 409, "PERMISSION_NODE_CHANGED", "权限节点已变化，请核对最新内容", 0, current)
			return
		}
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "保存权限节点失败")
		return
	}
	if err := s.auditPermissionChangeTx(r.Context(), tx, currentClaims(r).Subject, nil, "upsert_permission_node", req); err != nil {
		writeError(w, http.StatusInternalServerError, "记录权限变更审计失败")
		return
	}
	if err := tx.Commit(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, "保存权限节点失败")
		return
	}
	if !s.requireSecurityVersionRefresh(w, r, "upsert_permission_node", 0, s.refreshRBACVersion(r.Context())) {
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) createRole(w http.ResponseWriter, r *http.Request) {
	var req roleRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "请求格式不正确")
		return
	}
	normalizeRoleRequest(&req)
	if !canonicalRoleEntries(w, &req) {
		return
	}
	if err := validateRoleRequest(req, true); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "数据库事务创建失败")
		return
	}
	defer tx.Rollback(r.Context())
	if !requireRoleGraphWriterTx(w, r, tx) {
		return
	}

	translationsJSON, err := localizedTextsJSON(req.Translations)
	if err != nil {
		writeError(w, http.StatusBadRequest, "权限组翻译格式不正确")
		return
	}
	_, err = tx.Exec(
		r.Context(),
		`insert into roles (code, name, description, weight, parents, translations)
		 values ($1, $2, $3, $4, $5, $6)`,
		req.Code,
		req.Name,
		req.Description,
		req.Weight,
		req.Parents,
		translationsJSON,
	)
	if err != nil {
		if isUniqueViolation(err) {
			writeError(w, http.StatusConflict, "权限组代码已存在")
		} else {
			writeError(w, http.StatusInternalServerError, "创建权限组失败")
		}
		return
	}
	if err = validateRoleGraphTx(r.Context(), tx); err != nil {
		writeRoleMutationError(w, err)
		return
	}
	if err := replaceRolePermissionsTx(r.Context(), tx, req.Code, req.PermissionEntries); err != nil {
		writeRoleMutationError(w, err)
		return
	}
	if err := s.auditPermissionChangeTx(r.Context(), tx, currentClaims(r).Subject, nil, "create_role", req); err != nil {
		writeError(w, http.StatusInternalServerError, "记录权限变更审计失败")
		return
	}
	role, err := readRole(r.Context(), tx, req.Code)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取权限组失败")
		return
	}
	if err := tx.Commit(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, "保存权限组失败")
		return
	}
	if !s.requireSecurityVersionRefresh(w, r, "create_role", 0, s.refreshRBACVersion(r.Context())) {
		return
	}
	writeJSON(w, http.StatusCreated, role)
}

func (s *Server) updateRole(w http.ResponseWriter, r *http.Request) {
	code := strings.TrimSpace(r.PathValue("code"))
	var req roleRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "请求格式不正确")
		return
	}
	if req.Version <= 0 || req.PermissionEntries == nil || len(req.PermissionEntries) == 0 && !req.ConfirmClear || len(req.Permissions) > 0 {
		writeAPIError(w, 400, "ROLE_BASE_REQUIRED", "请提交版本及完整权限，清空需确认", 0, nil)
		return
	}
	req.Code = code
	normalizeRoleRequest(&req)
	if !canonicalRoleEntries(w, &req) {
		return
	}
	if err := validateRoleRequest(req, false); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "数据库事务创建失败")
		return
	}
	defer tx.Rollback(r.Context())
	if !requireRoleGraphWriterTx(w, r, tx) {
		return
	}

	translationsJSON, err := localizedTextsJSON(req.Translations)
	if err != nil {
		writeError(w, 400, "权限组翻译格式不正确")
		return
	}
	var version int64
	var metadataChanged bool
	err = tx.QueryRow(r.Context(), `select edit_revision,(name,description,weight,parents,translations) is distinct from ($2,$3,$4,$5,$6) from roles where code=$1 for update`, code, req.Name, req.Description, req.Weight, req.Parents, translationsJSON).Scan(&version, &metadataChanged)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeError(w, 404, "权限组不存在")
		} else {
			writeError(w, 503, "读取权限组失败")
		}
		return
	}
	if version != req.Version {
		current, readErr := readRole(r.Context(), tx, code)
		if readErr != nil {
			writeError(w, 503, "读取权限组失败")
			return
		}
		writeAPIError(w, 409, "ROLE_CONFLICT", "权限组已变化", 0, current)
		return
	}
	if metadataChanged {
		_, err = tx.Exec(
			r.Context(),
			`update roles
		 set name = $2,
		     description = $3,
		     weight = $4,
		     parents = $5,
		     translations = $6
		 where code = $1`,
			req.Code,
			req.Name,
			req.Description,
			req.Weight,
			req.Parents,
			translationsJSON,
		)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "更新权限组失败")
			return
		}
		if err = validateRoleGraphTx(r.Context(), tx); err != nil {
			writeRoleMutationError(w, err)
			return
		}
	}
	if err := replaceRolePermissionsTx(r.Context(), tx, req.Code, req.PermissionEntries); err != nil {
		writeRoleMutationError(w, err)
		return
	}
	role, err := readRole(r.Context(), tx, req.Code)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取权限组失败")
		return
	}
	if role.Version == version {
		skipRequestActivity(r)
		writeJSON(w, 200, role)
		return
	}
	if err := s.auditPermissionChangeTx(r.Context(), tx, currentClaims(r).Subject, nil, "update_role", req); err != nil {
		writeError(w, http.StatusInternalServerError, "记录权限变更审计失败")
		return
	}
	if err := tx.Commit(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, "保存权限组失败")
		return
	}
	if !s.requireSecurityVersionRefresh(w, r, "update_role", 0, s.refreshRBACVersion(r.Context())) {
		return
	}
	writeJSON(w, http.StatusOK, role)
}

func (s *Server) deleteRole(w http.ResponseWriter, r *http.Request) {
	code := normalizeCode(r.PathValue("code"))
	if code == "" || !roleCodePattern.MatchString(code) {
		writeError(w, http.StatusBadRequest, "权限组代码格式不正确")
		return
	}

	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "数据库事务创建失败")
		return
	}
	defer tx.Rollback(r.Context())
	if !requireRoleGraphWriterTx(w, r, tx) {
		return
	}

	var roleID int64
	if err := tx.QueryRow(r.Context(), `select id from roles where code=$1 for update`, code).Scan(&roleID); err != nil {
		if err == pgx.ErrNoRows {
			writeError(w, http.StatusNotFound, "权限组不存在")
			return
		}
		writeError(w, http.StatusInternalServerError, "读取权限组失败")
		return
	}
	counts := map[string]map[string]int64{}
	blockers, err := roleDeletionBlockersTx(r.Context(), tx, roleID, code, counts)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "检查权限组依赖失败")
		return
	}
	if len(blockers) != 0 {
		writeAPIError(w, 409, "ROLE_IN_USE", "权限组仍被引用: "+strings.Join(blockers, ", "), 0, map[string]any{"blockers": blockers, "bindingsBySource": counts})
		return
	}
	var archived json.RawMessage
	err = tx.QueryRow(r.Context(), `with expired as (delete from user_role_bindings where role_id=$1 and expires_at<=statement_timestamp() returning user_id,source,source_key,expires_at)
 select coalesce(jsonb_agg(to_jsonb(expired)),'[]') from expired`, roleID).Scan(&archived)
	if err != nil {
		writeError(w, 503, "归档过期授权失败")
		return
	}
	tag, err := tx.Exec(r.Context(), `delete from roles where id=$1`, roleID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "删除权限组失败")
		return
	}
	if tag.RowsAffected() == 0 {
		writeError(w, http.StatusNotFound, "权限组不存在")
		return
	}
	if err := s.auditPermissionChangeTx(r.Context(), tx, currentClaims(r).Subject, nil, "delete_role", map[string]any{"code": code, "bindingsBySource": counts, "expiredBindings": archived}); err != nil {
		writeError(w, http.StatusInternalServerError, "记录权限变更审计失败")
		return
	}
	if err := tx.Commit(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, "删除权限组失败")
		return
	}
	if !s.requireSecurityVersionRefresh(w, r, "delete_role", 0, s.refreshRBACVersion(r.Context())) {
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// Exact matches use the identity indexes. A GIN prefilter narrows longer
// literal substrings, then strpos verifies the match within a single field.
const adminUserPageSQL = `with exact as materialized (
 select id from users where $1<>'' and (public_id=lower($1) or lower(username)=lower($1) or lower(email)=lower($1))
 ), hits as (
 (select id,'exact' kind from exact where $3<>'partial' and ($2::bigint=0 or id<$2) order by id desc limit $4)
 union all
 (select id,'partial' kind from users where ($3<>'partial' or id<$2)
 and ($1='' or ((length($1)<3 or account_triples(username||' '||email)@>account_triples($1))
 and (strpos(lower(username),lower($1))>0 or strpos(lower(email),lower($1))>0)
 and id not in(select id from exact))) order by id desc limit $4)
 )
 select u.id,u.public_id,u.username,case when u.email='' then '' else left(u.email,1)||'***' end,u.email_verified,u.status,u.created_at,u.last_login_at,h.kind
 from hits h join users u on u.id=h.id order by h.kind,u.id desc limit $4`

func (s *Server) adminUsers(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	query := strings.TrimSpace(q.Get("q"))
	scope := "admin-users:" + query
	limit, valid := parsePageLimit(q.Get("limit"), 100, 100)
	cursor, err := parseUserCursor(q.Get("cursor"), scope)
	if !valid || err != nil || len(query) > 320 || len(q["q"]) > 1 || len(q["limit"]) > 1 || len(q["cursor"]) > 1 || q.Get("cursor") != "" && (cursor.ID <= 0 || cursor.Kind != "exact" && cursor.Kind != "partial") {
		writeError(w, 400, "invalid user search page")
		return
	}
	var rows pgx.Rows
	if query == "" {
		rows, err = s.db.Query(r.Context(), `select id,public_id,username,case when email='' then '' else left(email,1)||'***' end,email_verified,status,created_at,last_login_at,'partial' from users where $1::bigint=0 or id<$1 order by id desc limit $2`, cursor.ID, limit+1)
	} else {
		rows, err = s.db.Query(r.Context(), adminUserPageSQL, query, cursor.ID, cursor.Kind, limit+1)
	}
	var kinds []string
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取用户列表失败")
		return
	}
	defer rows.Close()

	users := make([]domain.User, 0)
	userIDs := make([]int64, 0)
	for rows.Next() {
		var user domain.User
		var kind string
		if err := rows.Scan(&user.ID, &user.PublicID, &user.Username, &user.Email, &user.EmailVerified, &user.Status, &user.CreatedAt, &user.LastLoginAt, &kind); err != nil {
			writeError(w, http.StatusInternalServerError, "读取用户数据失败")
			return
		}
		users = append(users, user)
		userIDs = append(userIDs, user.ID)
		kinds = append(kinds, kind)
	}
	if err = rows.Err(); err != nil {
		writeError(w, http.StatusInternalServerError, "读取用户列表失败")
		return
	}
	rows.Close()
	more := len(users) > limit
	next := ""
	if more {
		users = users[:limit]
		userIDs = userIDs[:limit]
		last := users[limit-1]
		next = userPageCursor{ID: last.ID, At: last.CreatedAt, Kind: kinds[limit-1]}.encode(scope)
	}
	resolvedByUser, err := s.resolveUsersRootPermissions(r.Context(), userIDs)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to resolve user permissions")
		return
	}
	for index := range users {
		users[index].RoleCodes = resolvedByUser[users[index].ID].Roles
	}
	writeJSON(w, 200, map[string]any{"items": users, "hasMore": more, "nextCursor": next})
}

func (s *Server) createAdminUser(w http.ResponseWriter, r *http.Request) {
	var req adminCreateUserRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "请求格式不正确")
		return
	}
	req.Username = strings.TrimSpace(req.Username)
	req.Email = normalizeEmail(req.Email)
	req.Status = strings.TrimSpace(req.Status)
	req.Roles = normalizeCodes(req.Roles)
	claims := currentClaims(r)
	if len(req.Roles) > 0 && !claimsAllow(claims, "permission.write") {
		writeError(w, http.StatusForbidden, "permission to assign roles required")
		return
	}
	if req.Status == "" {
		req.Status = "active"
	}
	if err := validateUsername(req.Username); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if !validEmailAddress(req.Email) {
		writeError(w, http.StatusBadRequest, "邮箱格式不正确")
		return
	}
	if !security.ValidPasswordLength(req.Password) {
		writeError(w, http.StatusBadRequest, "密码长度需要在 8 到 1024 字节之间")
		return
	}
	if req.Status != "active" && req.Status != "disabled" && req.Status != "banned" && req.Status != "deleted" {
		writeError(w, http.StatusBadRequest, "用户状态不正确")
		return
	}
	for _, role := range req.Roles {
		if !roleCodePattern.MatchString(role) {
			writeError(w, http.StatusBadRequest, "权限组代码格式不正确: "+role)
			return
		}
	}

	passwordHash, acquired, err := hashCredential(r.Context(), req.Password)
	if !acquired {
		writeCredentialBusy(w)
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "密码处理失败")
		return
	}
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "数据库事务创建失败")
		return
	}
	defer tx.Rollback(r.Context())
	claims, ok := requireCurrentWriteActor(w, r, tx)
	if !ok {
		return
	}
	if !claimsAllow(claims, "user.write") || (len(req.Roles) > 0 && !claimsAllow(claims, "permission.write")) {
		writeError(w, http.StatusForbidden, "permission denied")
		return
	}

	var user domain.User
	err = tx.QueryRow(
		r.Context(),
		`insert into users (username, email, password_hash, email_verified, status)
		 values ($1, $2, $3, true, $4)
		 returning id, public_id, username, email, email_verified, status, created_at, last_login_at`,
		req.Username,
		req.Email,
		passwordHash,
		req.Status,
	).Scan(&user.ID, &user.PublicID, &user.Username, &user.Email, &user.EmailVerified, &user.Status, &user.CreatedAt, &user.LastLoginAt)
	if err != nil {
		if isUniqueViolation(err) {
			writeError(w, http.StatusConflict, "用户名或邮箱已被占用")
		} else {
			writeError(w, http.StatusInternalServerError, "创建用户失败")
		}
		return
	}
	for _, role := range req.Roles {
		if err := s.ensureRoleForBinding(r.Context(), tx, role); err != nil {
			if requestErr, ok := err.(*requestError); ok {
				writeError(w, http.StatusBadRequest, requestErr.Error())
				return
			}
			writeError(w, http.StatusInternalServerError, "绑定权限组失败")
			return
		}
		tag, err := tx.Exec(
			r.Context(),
			`insert into user_role_bindings (user_id, role_id, source, source_key)
			 select $1, id, $3, '' from roles where code = $2
			 on conflict do nothing`,
			user.ID,
			role,
			authorizationSourceManual,
		)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "绑定权限组失败")
			return
		}
		if tag.RowsAffected() == 0 {
			writeError(w, http.StatusBadRequest, "权限组不存在: "+role)
			return
		}
	}
	defaultRoleKind := "registered"
	if req.Status == "banned" {
		defaultRoleKind = "banned"
	}
	if err := s.assignConfiguredRoleTx(r.Context(), tx, user.ID, defaultRoleKind); err != nil {
		writeError(w, http.StatusInternalServerError, "分配默认权限组失败")
		return
	}
	if err := s.auditPermissionChangeTx(r.Context(), tx, claims.Subject, &user.ID, "create_user", map[string]any{
		"username": user.Username,
		"email":    user.Email,
		"status":   user.Status,
		"roles":    req.Roles,
	}); err != nil {
		writeError(w, http.StatusInternalServerError, "记录权限变更审计失败")
		return
	}
	if err = enqueueRequestActivityTx(r, tx); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to persist account governance activity")
		return
	}
	permissions, permissionErr := resolveUsersRootPermissionsQuery(r.Context(), tx, []int64{user.ID})
	if permissionErr != nil {
		writeError(w, http.StatusInternalServerError, "failed to resolve user permissions")
		return
	}
	user.RoleCodes = permissions[user.ID].Roles
	if err := tx.Commit(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, "创建用户失败")
		return
	}
	writeJSON(w, http.StatusCreated, user)
}

func (s *Server) userPermissionDetails(w http.ResponseWriter, r *http.Request) {
	identity, ok := s.pathUserIdentity(w, r)
	if !ok {
		return
	}
	userID := identity.InternalID
	tx, err := s.db.BeginTx(r.Context(), pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		writeError(w, 503, "读取权限失败")
		return
	}
	defer tx.Rollback(r.Context())
	v, err := readPermissionVersions(r.Context(), tx, userID)
	if err != nil {
		writeError(w, 503, "读取版本失败")
		return
	}
	snapshot, err := loadPermissionSet(r.Context(), tx, []int64{userID})
	roles, effectivePermissionRules := snapshot[userID].Roles, snapshot[userID].Permissions
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to resolve user permissions")
		return
	}
	roleRows, err := tx.Query(
		r.Context(),
		`select role.code,binding.expires_at,binding.source,binding.source_key
		 from user_role_bindings binding join roles role on role.id=binding.role_id
		 where binding.user_id=$1
		 order by role.code,binding.source,binding.source_key`,
		userID,
	)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取用户权限组失败")
		return
	}
	roleBindings := make([]userPermissionEntry, 0)
	groupPermissions := make([]string, 0)
	for roleRows.Next() {
		var code, source, sourceKey string
		var expiresAt *time.Time
		if err = roleRows.Scan(&code, &expiresAt, &source, &sourceKey); err != nil {
			roleRows.Close()
			writeError(w, http.StatusInternalServerError, "读取用户权限组数据失败")
			return
		}
		entry := userPermissionEntry{Code: "group." + code, Allow: true, Source: source,
			SourceKey: sourceKey, Editable: source == authorizationSourceManual}
		if expiresAt != nil {
			entry.ExpiresAt = expiresAt.UTC().Format(time.RFC3339Nano)
		}
		roleBindings = append(roleBindings, entry)
		if entry.Editable {
			groupPermissions = append(groupPermissions, entry.Code)
		}
	}
	if err = roleRows.Err(); err != nil {
		roleRows.Close()
		writeError(w, http.StatusInternalServerError, "读取用户权限组数据失败")
		return
	}
	roleRows.Close()

	rows, err := tx.Query(
		r.Context(),
		`select p.code,up.allow,up.expires_at,up.source,up.source_key
		 from user_permissions up
		 join permissions p on p.id = up.permission_id
		 where up.user_id = $1
		 order by p.code,up.source,up.source_key`,
		userID,
	)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取用户权限失败")
		return
	}
	direct := make([]userPermissionEntry, 0)
	for rows.Next() {
		var entry userPermissionEntry
		var expiresAt *time.Time
		if err := rows.Scan(&entry.Code, &entry.Allow, &expiresAt, &entry.Source, &entry.SourceKey); err != nil {
			rows.Close()
			writeError(w, http.StatusInternalServerError, "读取用户权限数据失败")
			return
		}
		entry.Editable = entry.Source == authorizationSourceManual
		if expiresAt != nil {
			entry.ExpiresAt = expiresAt.UTC().Format(time.RFC3339Nano)
		}
		direct = append(direct, entry)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		writeError(w, http.StatusInternalServerError, "读取用户权限数据失败")
		return
	}
	rows.Close()
	writeJSON(w, http.StatusOK, map[string]any{
		"roles":            roles,
		"groupPermissions": groupPermissions,
		"version":          v.User, "roleBindings": roleBindings,
		"directPermissions":        direct,
		"effectivePermissionRules": effectivePermissionRules,
	})
}

func (s *Server) updateUserPermissions(w http.ResponseWriter, r *http.Request) {
	identity, ok := s.pathUserIdentity(w, r)
	if !ok {
		return
	}
	userID := identity.InternalID
	var req updateUserPermissionsRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "请求格式不正确")
		return
	}
	if req.Version <= 0 || req.Permissions == nil || len(req.Permissions) == 0 && !req.ConfirmClear {
		writeAPIError(w, 400, "GRANTS_BASE_REQUIRED", "请提交版本及完整权限，清空需确认", 0, nil)
		return
	}
	manualRoles, manualPermissions, normalizeErr := normalizeManualAuthorizationEntries(req.Permissions)
	if normalizeErr != nil {
		writeError(w, http.StatusBadRequest, normalizeErr.Error())
		return
	}
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "数据库事务创建失败")
		return
	}
	defer tx.Rollback(r.Context())

	if !lockAccountMutationUsers(w, r, tx, userID) {
		return
	}
	claims, ok := requireCurrentWritePermission(w, r, tx, "permission.write")
	if !ok {
		return
	}
	versions, err := readPermissionVersions(r.Context(), tx, userID)
	if err != nil {
		writeError(w, 503, "读取授权失败")
		return
	}
	if versions.User != req.Version {
		var current json.RawMessage
		err = tx.QueryRow(r.Context(), `select coalesce(jsonb_agg(jsonb_build_object('code',code,'allow',allow,'expiresAt',expires_at) order by code),'[]') from (
 select 'group.'||r.code code,true allow,b.expires_at from user_role_bindings b join roles r on r.id=b.role_id where b.user_id=$1 and b.source='manual'
 union all select p.code,b.allow,b.expires_at from user_permissions b join permissions p on p.id=b.permission_id where b.user_id=$1 and b.source='manual') x`, userID).Scan(&current)
		if err != nil {
			writeError(w, 503, "读取授权失败")
			return
		}
		writeAPIError(w, 409, "GRANTS_CONFLICT", "授权已变化", 0, map[string]any{"version": versions.User, "permissions": current})
		return
	}
	for _, role := range manualRoles {
		if err := s.ensureRoleForBinding(r.Context(), tx, role.Code); err != nil {
			if requestErr, ok := err.(*requestError); ok {
				writeError(w, http.StatusBadRequest, requestErr.Error())
				return
			}
			writeError(w, http.StatusInternalServerError, "绑定权限组失败")
			return
		}
	}
	codes := make([]string, 0, len(manualPermissions))
	for _, permission := range manualPermissions {
		codes = append(codes, permission.Code)
	}
	if err = ensurePermissionNodes(r.Context(), tx, assignedPermissionDescription, codes); err != nil {
		writeError(w, http.StatusInternalServerError, "保存权限节点失败")
		return
	}
	if err = replaceManualUserAuthorizationTx(r.Context(), tx, userID, manualRoles, manualPermissions); err != nil {
		writeError(w, http.StatusInternalServerError, "保存用户权限失败")
		return
	}
	after, err := readPermissionVersions(r.Context(), tx, userID)
	if err != nil {
		writeError(w, 503, "读取授权失败")
		return
	}
	if after.User == versions.User {
		skipRequestActivity(r)
		writeJSON(w, 200, map[string]any{"ok": true, "version": after.User})
		return
	}
	if err := s.auditPermissionChangeTx(r.Context(), tx, claims.Subject, &userID, "update_user_permissions", map[string]any{
		"permissions": req.Permissions,
		"ip":          s.requestClientLocation(r).IP,
		"userAgent":   r.UserAgent(),
	}); err != nil {
		writeError(w, http.StatusInternalServerError, "记录权限变更审计失败")
		return
	}
	if err = enqueueRequestActivityTx(r, tx); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to persist account governance activity")
		return
	}
	if err := tx.Commit(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, "保存用户权限失败")
		return
	}
	if !s.requireSecurityVersionRefresh(w, r, "update_user_permissions", userID,
		s.refreshPermissionVersion(r.Context(), userID), s.refreshRBACVersion(r.Context())) {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "version": after.User})
}

func writeRoleMutationError(w http.ResponseWriter, err error) {
	var invalid *requestError
	if errors.As(err, &invalid) {
		writeError(w, http.StatusBadRequest, invalid.Error())
		return
	}
	writeError(w, http.StatusServiceUnavailable, "暂时无法保存权限组")
}

type requestError struct {
	message string
}

func (err *requestError) Error() string {
	return err.message
}

func canonicalRoleEntries(w http.ResponseWriter, r *roleRequest) bool {
	indexes := map[string]int{}
	unique := make([]domain.RolePermissionEntry, 0, len(r.PermissionEntries))
	for i, e := range r.PermissionEntries {
		if prev, ok := indexes[e.Code]; ok {
			a := r.PermissionEntries[prev]
			if a.Allow != e.Allow || a.ExpiresAt != e.ExpiresAt {
				writeAPIError(w, 400, "ROLE_PERMISSION_CONFLICT", "权限节点配置冲突", 0, map[string]any{"code": e.Code, "firstIndex": prev, "index": i})
				return false
			}
			continue
		}
		indexes[e.Code] = i
		unique = append(unique, e)
	}
	r.PermissionEntries = unique
	r.Permissions = nil
	return true
}
func normalizeRoleRequest(req *roleRequest) {
	req.Code = normalizeCode(req.Code)
	req.Name = strings.TrimSpace(req.Name)
	req.Description = strings.TrimSpace(req.Description)
	req.Translations = normalizeLocalizedTexts(req.Translations)
	req.Parents = normalizeCodes(req.Parents)
	req.Permissions = normalizeCodes(req.Permissions)
	req.PermissionEntries = rolePermissionEntries(req.Permissions, req.PermissionEntries)
}

func normalizeLocalizedTexts(values domain.LocalizedTexts) domain.LocalizedTexts {
	if len(values) == 0 {
		return domain.LocalizedTexts{}
	}
	normalized := make(domain.LocalizedTexts, len(values))
	for locale, text := range values {
		locale = strings.TrimSpace(locale)
		text.Name = strings.TrimSpace(text.Name)
		text.Description = strings.TrimSpace(text.Description)
		if locale == "" || (text.Name == "" && text.Description == "") {
			continue
		}
		normalized[locale] = text
	}
	return normalized
}

func localizedTextsJSON(values domain.LocalizedTexts) ([]byte, error) {
	if values == nil {
		values = domain.LocalizedTexts{}
	}
	return json.Marshal(values)
}

func parseLocalizedTexts(raw []byte) domain.LocalizedTexts {
	if len(raw) == 0 {
		return domain.LocalizedTexts{}
	}
	var values domain.LocalizedTexts
	if err := json.Unmarshal(raw, &values); err != nil || values == nil {
		return domain.LocalizedTexts{}
	}
	return normalizeLocalizedTexts(values)
}

func rolePermissionEntries(permissionCodes []string, entries []domain.RolePermissionEntry) []domain.RolePermissionEntry {
	if len(entries) == 0 {
		entries = make([]domain.RolePermissionEntry, 0, len(permissionCodes))
		for _, code := range normalizeCodes(permissionCodes) {
			entries = append(entries, domain.RolePermissionEntry{Code: code, Allow: true})
		}
		return entries
	}
	normalized := make([]domain.RolePermissionEntry, 0, len(entries))
	for _, entry := range entries {
		entry.Code = normalizeCode(entry.Code)
		entry.ExpiresAt = strings.TrimSpace(entry.ExpiresAt)
		if at, err := parseOptionalTime(entry.ExpiresAt); err == nil && at != nil {
			entry.ExpiresAt = at.UTC().Format(time.RFC3339Nano)
		}
		normalized = append(normalized, entry)
	}
	return normalized
}

func validateRoleRequest(req roleRequest, creating bool) error {
	if creating && req.Code == "" {
		return &requestError{message: "权限组代码不能为空"}
	}
	if !roleCodePattern.MatchString(req.Code) {
		return &requestError{message: "权限组代码格式不正确"}
	}
	if req.Name == "" {
		return &requestError{message: "权限组名称不能为空"}
	}
	if req.Weight < -10000 || req.Weight > 10000 {
		return &requestError{message: "权重需要在 -10000 到 10000 之间"}
	}
	for _, parent := range req.Parents {
		if parent == req.Code {
			return &requestError{message: "父权限组不能是自己"}
		}
		if !roleCodePattern.MatchString(parent) {
			return &requestError{message: "父权限组代码格式不正确: " + parent}
		}
	}
	for _, permission := range req.PermissionEntries {
		if permission.Code == "" {
			return &requestError{message: "权限代码不能为空"}
		}
		if !permissionCodePattern.MatchString(permission.Code) {
			return &requestError{message: "权限节点格式不正确: " + permission.Code}
		}
		if _, err := parseOptionalTime(permission.ExpiresAt); err != nil {
			return &requestError{message: "权限节点有效期格式不正确: " + permission.Code}
		}
	}
	return nil
}

func validatePermissionNode(req permissionNodeRequest) error {
	if req.Code == "" {
		return &requestError{message: "权限节点不能为空"}
	}
	if !permissionCodePattern.MatchString(req.Code) {
		return &requestError{message: "权限节点建议使用 module.action 或 module.scope.action 格式"}
	}
	if req.Module == "" {
		return &requestError{message: "模块不能为空"}
	}
	if req.Name == "" {
		return &requestError{message: "显示名称不能为空"}
	}
	return nil
}

func normalizeCodes(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	result := make([]string, 0, len(values))
	for _, value := range values {
		code := normalizeCode(value)
		if code == "" {
			continue
		}
		if _, exists := seen[code]; exists {
			continue
		}
		seen[code] = struct{}{}
		result = append(result, code)
	}
	return result
}

func normalizeCode(value string) string {
	value = strings.TrimSpace(value)
	var builder strings.Builder
	builder.Grow(len(value))
	inTemplate := false
	for _, char := range value {
		switch char {
		case '[', '<':
			inTemplate = true
			builder.WriteRune(char)
		case ']', '>':
			inTemplate = false
			builder.WriteRune(char)
		default:
			if inTemplate {
				builder.WriteRune(char)
			} else {
				builder.WriteRune(unicode.ToLower(char))
			}
		}
	}
	return builder.String()
}

func parseOptionalTime(value string) (*time.Time, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil, nil
	}
	parsed, err := time.Parse(time.RFC3339, value)
	if err == nil {
		return &parsed, nil
	}
	parsed, err = time.Parse("2006-01-02", value)
	if err != nil {
		return nil, err
	}
	return &parsed, nil
}

func (s *Server) auditPermissionChangeTx(ctx context.Context, tx pgx.Tx, operatorID int64, targetUserID *int64, action string, payload any) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	_, err = tx.Exec(
		ctx,
		`insert into permission_audit_logs (operator_id, target_user_id, action, payload)
		 values ($1, $2, $3, $4::jsonb)`,
		operatorID,
		targetUserID,
		action,
		string(raw),
	)
	return err
}
