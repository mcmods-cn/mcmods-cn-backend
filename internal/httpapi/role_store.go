package httpapi

import (
	"context"
	"errors"
	"github.com/jackc/pgx/v5"
	"mcmods-cn-backend/internal/domain"
	"time"
)

func (s *Server) roles(ctx context.Context) ([]domain.Role, error) {
	// The revision and all of its entries must come from the same statement.
	rows, err := s.db.Query(ctx, `select r.edit_revision,r.code,r.name,r.description,r.translations,r.weight,r.parents,
 p.code,rp.allow,rp.expires_at from roles r
 left join role_permissions rp on rp.role_id=r.id left join permissions p on p.id=rp.permission_id
 order by r.weight desc,r.id,p.code`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	roles := []domain.Role{}
	for rows.Next() {
		var role domain.Role
		var translations []byte
		var code *string
		var allow *bool
		var expiry *time.Time
		if err := rows.Scan(&role.Version, &role.Code, &role.Name, &role.Description, &translations, &role.Weight, &role.Parents, &code, &allow, &expiry); err != nil {
			return nil, err
		}
		if len(roles) == 0 || roles[len(roles)-1].Code != role.Code {
			role.Translations = parseLocalizedTexts(translations)
			role.PermissionEntries = []domain.RolePermissionEntry{}
			role.Permissions = []string{}
			roles = append(roles, role)
		}
		if code != nil && allow != nil {
			current := &roles[len(roles)-1]
			entry := domain.RolePermissionEntry{Code: *code, Allow: *allow}
			if expiry != nil {
				entry.ExpiresAt = expiry.UTC().Format(time.RFC3339Nano)
			}
			current.PermissionEntries = append(current.PermissionEntries, entry)
			current.Permissions = append(current.Permissions, *code)
		}
	}
	return roles, rows.Err()
}

func readRole(ctx context.Context, db permissionQuery, code string) (domain.Role, error) {
	var role domain.Role
	var translations []byte
	err := db.QueryRow(
		ctx,
		`select edit_revision,code, name, description, translations, weight, parents from roles where code = $1`,
		code,
	).Scan(&role.Version, &role.Code, &role.Name, &role.Description, &translations, &role.Weight, &role.Parents)
	if err != nil {
		return role, err
	}
	role.Translations = parseLocalizedTexts(translations)
	entriesByRole, err := readRolePermissionEntries(ctx, db, []string{role.Code})
	if err != nil {
		return role, err
	}
	role.PermissionEntries = entriesByRole[role.Code]
	role.Permissions = rolePermissionCodes(role.PermissionEntries)
	return role, nil
}

func replaceRolePermissionsTx(ctx context.Context, tx pgx.Tx, roleCode string, permissionEntries []domain.RolePermissionEntry) error {
	var roleID int64
	if err := tx.QueryRow(ctx, `select id from roles where code = $1`, roleCode).Scan(&roleID); err != nil {
		return err
	}
	codes := make([]string, len(permissionEntries))
	allows := make([]bool, len(permissionEntries))
	expiry := make([]*time.Time, len(permissionEntries))
	seen := map[string]bool{}
	for i, entry := range permissionEntries {
		c := normalizeCode(entry.Code)
		if !permissionCodePattern.MatchString(c) || seen[c] {
			return &requestError{message: "权限节点无效或重复"}
		}
		seen[c] = true
		e, err := parseOptionalTime(entry.ExpiresAt)
		if err != nil {
			return err
		}
		codes[i], allows[i], expiry[i] = c, entry.Allow, e
	}
	if err := ensurePermissionNodes(ctx, tx, assignedPermissionDescription, codes); err != nil {
		return err
	}
	// Avoid even a statement trigger when no entry changed.
	var different bool
	err := tx.QueryRow(ctx, `select exists(select from (select p.code,r.allow,r.expires_at from role_permissions r join permissions p on p.id=r.permission_id where r.role_id=$1) a
 full join unnest($2::text[],$3::boolean[],$4::timestamptz[]) b(code,allow,expires_at) using(code)
 where (a.allow,a.expires_at) is distinct from (b.allow,b.expires_at))`, roleID, codes, allows, expiry).Scan(&different)
	if err != nil || !different {
		return err
	}
	if _, err = tx.Exec(ctx, `delete from role_permissions r using permissions p where r.role_id=$1 and r.permission_id=p.id and not(p.code=any($2))`, roleID, codes); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `insert into role_permissions(role_id,permission_id,allow,expires_at)
 select $1,p.id,x.allow,x.expiry from unnest($2::text[],$3::boolean[],$4::timestamptz[]) x(code,allow,expiry) join permissions p on p.code=x.code
 on conflict(role_id,permission_id) do update set allow=excluded.allow,expires_at=excluded.expires_at,updated_at=now()
 where (role_permissions.allow,role_permissions.expires_at) is distinct from (excluded.allow,excluded.expires_at)`, roleID, codes, allows, expiry)
	return err
}

func (s *Server) permissions(ctx context.Context) ([]domain.Permission, error) {
	return readPermissions(ctx, s.db)
}

// Hash the exact editable database values, before UI translation fallback.
const permissionRevisionSQL = `encode(sha256(convert_to(jsonb_build_array(code,module,name,description,translations)::text,'UTF8')),'hex')`

func readPermissions(ctx context.Context, db permissionQuery) ([]domain.Permission, error) {
	rows, err := db.Query(ctx, `select code, module, name, description, translations,`+permissionRevisionSQL+` from permissions order by module, code`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	permissions := make([]domain.Permission, 0)
	for rows.Next() {
		var permission domain.Permission
		var translations []byte
		if err := rows.Scan(&permission.Code, &permission.Module, &permission.Name, &permission.Description, &translations, &permission.Revision); err != nil {
			return nil, err
		}
		permission.Translations = parseLocalizedTexts(translations)
		permissions = append(permissions, permission)
	}
	return permissions, rows.Err()
}

func readRolePermissionEntries(ctx context.Context, db rowsQuery, roleCodes []string) (map[string][]domain.RolePermissionEntry, error) {
	entriesByRole := make(map[string][]domain.RolePermissionEntry, len(roleCodes))
	for _, roleCode := range roleCodes {
		entriesByRole[roleCode] = []domain.RolePermissionEntry{}
	}
	if len(roleCodes) == 0 {
		return entriesByRole, nil
	}
	rows, err := db.Query(
		ctx,
		`select r.code,p.code,rp.allow,rp.expires_at
		 from permissions p
		 join role_permissions rp on rp.permission_id = p.id
		 join roles r on r.id = rp.role_id
		 where r.code=any($1)
		 order by r.code,p.code`,
		roleCodes,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var roleCode string
		var entry domain.RolePermissionEntry
		var expiresAt *time.Time
		if err := rows.Scan(&roleCode, &entry.Code, &entry.Allow, &expiresAt); err != nil {
			return nil, err
		}
		if expiresAt != nil {
			entry.ExpiresAt = expiresAt.UTC().Format(time.RFC3339Nano)
		}
		entriesByRole[roleCode] = append(entriesByRole[roleCode], entry)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return entriesByRole, nil
}

func rolePermissionCodes(entries []domain.RolePermissionEntry) []string {
	codes := make([]string, 0, len(entries))
	for _, entry := range entries {
		codes = append(codes, entry.Code)
	}
	return codes
}

func (s *Server) ensureRoleForBinding(ctx context.Context, tx pgx.Tx, roleCode string) error {
	var exists bool
	if err := tx.QueryRow(ctx, `select exists(select 1 from roles where code = $1)`, roleCode).Scan(&exists); err != nil {
		return err
	}
	if exists {
		return nil
	}

	template, variables, ok, err := matchRoleTemplateTx(ctx, tx, roleCode)
	if err != nil {
		return err
	}
	if !ok {
		return &requestError{message: "权限组不存在: " + roleCode}
	}
	parents := applyRoleVariablesToCodes(template.Parents, variables)
	if len(parents) == 0 {
		parents = []string{template.Code}
	}
	suffix := " " + roleTemplateSuffix(variables)
	for locale, text := range template.Translations {
		if text.Name != "" {
			text.Name += suffix
			template.Translations[locale] = text
		}
	}
	var roleID int64
	err = tx.QueryRow(
		ctx,
		`insert into roles (code, name, description, weight, parents, translations, status, updated_at)
         values ($1, $2, $3, $4, $5, $6, 'active', now())
		 on conflict (code) do nothing returning id`,
		roleCode,
		template.Name+suffix,
		template.Description,
		template.Weight,
		parents,
		template.Translations,
	).Scan(&roleID)
	if errors.Is(err, pgx.ErrNoRows) {
		// A concurrent creator owns the permission copy for its new role.
		return nil
	}
	if err != nil {
		return err
	}

	entries, err := readRolePermissionEntries(ctx, tx, []string{template.Code})
	if err != nil {
		return err
	}
	expanded := entries[template.Code]
	for i := range expanded {
		expanded[i].Code = applyRoleVariables(expanded[i].Code, variables)
	}
	return replaceRolePermissionsTx(ctx, tx, roleCode, expanded)
}

func matchRoleTemplateTx(ctx context.Context, tx pgx.Tx, roleCode string) (domain.Role, map[string]string, bool, error) {
	rows, err := tx.Query(
		ctx,
		`select code, name, description, weight, parents, translations
		 from roles
		 where code like '%[%' or code like '%<%'
		 order by length(code) desc, code`,
	)
	if err != nil {
		return domain.Role{}, nil, false, err
	}
	defer rows.Close()
	for rows.Next() {
		var role domain.Role
		if err := rows.Scan(&role.Code, &role.Name, &role.Description, &role.Weight, &role.Parents, &role.Translations); err != nil {
			return domain.Role{}, nil, false, err
		}
		if variables, ok := matchRoleTemplateCode(role.Code, roleCode); ok {
			return role, variables, true, nil
		}
	}
	if err := rows.Err(); err != nil {
		return domain.Role{}, nil, false, err
	}
	return domain.Role{}, nil, false, nil
}
