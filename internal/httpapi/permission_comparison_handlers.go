package httpapi

import (
	"errors"
	"net/http"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"

	"mcmods-cn-backend/internal/domain"
	"mcmods-cn-backend/internal/security"
)

type permissionComparisonOption struct {
	Kind                string                `json:"kind"`
	Code                string                `json:"code"`
	Name                string                `json:"name"`
	Level               *int                  `json:"level,omitempty"`
	ExperienceThreshold *int64                `json:"experienceThreshold,omitempty"`
	Translations        domain.LocalizedTexts `json:"translations,omitempty"`
}

type permissionComparisonRequest struct {
	Left  permissionComparisonSelection `json:"left"`
	Right permissionComparisonSelection `json:"right"`
}

type permissionComparisonSelection struct {
	Kind string `json:"kind"`
	Code string `json:"code"`
}

type permissionComparisonSubject struct {
	Kind        string                    `json:"kind"`
	Code        string                    `json:"code"`
	Name        string                    `json:"name"`
	Groups      []string                  `json:"groups"`
	Permissions []security.PermissionRule `json:"permissions"`
}

type permissionComparisonRow struct {
	LeftAllowed    bool                     `json:"leftAllowed"`
	RightAllowed   bool                     `json:"rightAllowed"`
	LeftEffective  *security.PermissionRule `json:"leftEffective,omitempty"`
	RightEffective *security.PermissionRule `json:"rightEffective,omitempty"`
	LeftValue      *int32                   `json:"leftValue,omitempty"`
	RightValue     *int32                   `json:"rightValue,omitempty"`
	Code           string                   `json:"code"`
	Name           string                   `json:"name"`
	Description    string                   `json:"description"`
	Translations   domain.LocalizedTexts    `json:"translations"`
	Left           *security.PermissionRule `json:"left,omitempty"`
	Right          *security.PermissionRule `json:"right,omitempty"`
}

func (s *Server) permissionComparisonOptions(w http.ResponseWriter, r *http.Request) {
	rows, err := s.db.Query(
		r.Context(),
		`with levels as (
			select m.role_id,row_number() over(order by m.position)::int as level,c.level_thresholds
			from level_system_config c join permission_role_track_roles m on m.track_code=c.role_track_code
			where c.singleton
		 )
		 select r.code,coalesce(nullif(r.name,''),r.code),l.level,l.level_thresholds[l.level],
		        case when l.level is not null then r.translations end
		 from roles r left join levels l on l.role_id=r.id
		 where r.status='active' order by r.weight desc,r.code`,
	)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取权限组列表失败")
		return
	}
	defer rows.Close()
	options := []permissionComparisonOption{{Kind: "me", Code: "me", Name: "me"}}
	for rows.Next() {
		var option permissionComparisonOption
		option.Kind = "role"
		if err := rows.Scan(&option.Code, &option.Name, &option.Level, &option.ExperienceThreshold, &option.Translations); err != nil {
			writeError(w, http.StatusInternalServerError, "读取权限组列表失败")
			return
		}
		options = append(options, option)
	}
	if err := rows.Err(); err != nil {
		writeError(w, http.StatusInternalServerError, "读取权限组列表失败")
		return
	}
	writeJSON(w, http.StatusOK, options)
}

func (s *Server) comparePermissions(w http.ResponseWriter, r *http.Request) {
	var request permissionComparisonRequest
	if err := decodeJSON(r, &request); err != nil {
		writeError(w, http.StatusBadRequest, "请求格式不正确")
		return
	}
	ctx := r.Context()
	tx, err := s.db.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		writePermissionComparisonError(w, err)
		return
	}
	defer tx.Rollback(ctx)
	roots := []string{}
	includeUser := false
	for _, sel := range []permissionComparisonSelection{request.Left, request.Right} {
		if strings.EqualFold(strings.TrimSpace(sel.Kind), "me") {
			includeUser = true
		}
		if strings.EqualFold(strings.TrimSpace(sel.Kind), "role") {
			roots = append(roots, strings.TrimSpace(sel.Code))
		}
	}
	graph := permissionGraph{roots: roots}
	uid := currentClaims(r).Subject
	var resolved map[int64]resolvedUserRootPermissions
	if includeUser {
		resolved, err = loadPermissionGraph(ctx, tx, []int64{uid}, &graph)
	} else {
		graph.roles, graph.templates, err = loadReachableRoles(ctx, tx, roots)
	}
	roles, templates := graph.roles, graph.templates
	if err != nil {
		writePermissionComparisonError(w, err)
		return
	}
	resolve := func(selection permissionComparisonSelection) (permissionComparisonSubject, error) {
		code := strings.TrimSpace(selection.Code)
		switch strings.ToLower(strings.TrimSpace(selection.Kind)) {
		case "me":
			var name string
			e := tx.QueryRow(ctx, `select username from users where id=$1`, uid).Scan(&name)
			return permissionComparisonSubject{Kind: "me", Code: "me", Name: name, Groups: resolved[uid].Roles, Permissions: resolved[uid].Permissions}, e
		case "role":
			if role, ok := roles[code]; ok {
				candidates := map[string]permissionCandidate{}
				applyPermissionRoles(candidates, []string{code}, roles, templates)
				return permissionComparisonSubject{Kind: "role", Code: code, Name: role.Name, Groups: []string{code}, Permissions: permissionRulesFromCandidates(candidates)}, nil
			}
		}
		return permissionComparisonSubject{}, &requestError{message: "请选择有效权限组"}
	}
	left, err := resolve(request.Left)
	if err != nil {
		writePermissionComparisonError(w, err)
		return
	}
	right := left
	if request.Right != request.Left {
		right, err = resolve(request.Right)
		if err != nil {
			writePermissionComparisonError(w, err)
			return
		}
	}
	rows := mergePermissionComparisonRows(left.Permissions, right.Permissions)
	catalog, err := readPermissions(ctx, tx)
	if err != nil {
		writePermissionComparisonError(w, err)
		return
	}
	// Wildcards can decide concrete catalog nodes absent on both sides.
	explicit := make(map[string]bool, len(rows))
	for _, row := range rows {
		explicit[row.Code] = true
	}
	for _, p := range catalog {
		if !explicit[p.Code] && !strings.ContainsAny(p.Code, "*<[") {
			rows = append(rows, permissionComparisonRow{Code: p.Code})
		}
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Code < rows[j].Code })
	decoratePermissionComparisonRows(rows, catalog)
	numeric := map[string]bool{}
	for _, p := range catalog {
		if prefix, ok := strings.CutSuffix(p.Code, ".<num>"); ok {
			numeric[prefix] = true
		}
	}
	li, ri := indexComparisonRules(left.Permissions), indexComparisonRules(right.Permissions)
	values := map[string][2]int32{}
	for i := range rows {
		row := &rows[i]
		row.LeftEffective = li.match(row.Code)
		row.RightEffective = ri.match(row.Code)
		row.LeftAllowed = row.LeftEffective != nil && row.LeftEffective.Allow
		row.RightAllowed = row.RightEffective != nil && row.RightEffective.Allow
		prefix, _, _ := strings.Cut(row.Code, ".<num>")
		if dot := strings.LastIndexByte(prefix, '.'); !numeric[prefix] && dot > 0 {
			prefix = prefix[:dot]
		}
		if numeric[prefix] {
			pair, seen := values[prefix]
			if !seen {
				pair = [2]int32{li.numeric(prefix), ri.numeric(prefix)}
				values[prefix] = pair
			}
			l, r := pair[0], pair[1]
			row.LeftValue = &l
			row.RightValue = &r
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"left": left, "right": right, "rows": rows})
}

func writePermissionComparisonError(w http.ResponseWriter, err error) {
	var request *requestError
	if errors.As(err, &request) {
		writeError(w, http.StatusBadRequest, request.Error())
		return
	}
	writeError(w, http.StatusServiceUnavailable, "读取权限组失败")
}

func decoratePermissionComparisonRows(rows []permissionComparisonRow, catalog []domain.Permission) {
	exact := make(map[string]*domain.Permission, len(rows))
	for _, row := range rows {
		exact[row.Code] = nil
	}
	templates := &permissionTemplateTrie{}
	for i := range catalog {
		node := &catalog[i]
		if _, requested := exact[node.Code]; requested {
			exact[node.Code] = node
		}
		if strings.ContainsAny(node.Code, "[<") {
			templates.insert(node, i)
		}
	}
	for index := range rows {
		permission := exact[rows[index].Code]
		if permission == nil {
			permission = templates.match(rows[index].Code)
		}
		if permission == nil {
			rows[index].Translations = domain.LocalizedTexts{}
			continue
		}
		rows[index].Name = permission.Name
		rows[index].Description = permission.Description
		rows[index].Translations = permission.Translations
	}
}

func matchPermissionTemplate(code string, catalog []domain.Permission) *domain.Permission {
	actualParts := strings.Split(code, ".")
	bestIndex := -1
	bestLiteralCount := -1
	for index := range catalog {
		templateParts := strings.Split(catalog[index].Code, ".")
		if len(templateParts) != len(actualParts) {
			continue
		}
		literalCount := 0
		hasVariable := false
		matches := true
		for partIndex, templatePart := range templateParts {
			if _, ok := templateVariableName(templatePart); ok {
				hasVariable = true
				continue
			}
			if templatePart != actualParts[partIndex] {
				matches = false
				break
			}
			literalCount++
		}
		if matches && hasVariable && literalCount > bestLiteralCount {
			bestIndex = index
			bestLiteralCount = literalCount
		}
	}
	if bestIndex < 0 {
		return nil
	}
	return &catalog[bestIndex]
}

func mergePermissionComparisonRows(left []security.PermissionRule, right []security.PermissionRule) []permissionComparisonRow {
	byCode := make(map[string]*permissionComparisonRow, len(left)+len(right))
	for index := range left {
		entry := left[index]
		row := byCode[entry.Code]
		if row == nil {
			row = &permissionComparisonRow{Code: entry.Code}
			byCode[entry.Code] = row
		}
		row.Left = &entry
	}
	for index := range right {
		entry := right[index]
		row := byCode[entry.Code]
		if row == nil {
			row = &permissionComparisonRow{Code: entry.Code}
			byCode[entry.Code] = row
		}
		row.Right = &entry
	}
	rows := make([]permissionComparisonRow, 0, len(byCode))
	for _, row := range byCode {
		rows = append(rows, *row)
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Code < rows[j].Code })
	return rows
}

// Exact and ancestor wildcards are the only possible candidates. Preserve
// encounter order on ties, including the two global grant spellings.
type comparisonRules struct {
	exact  map[string][]security.PermissionRule
	leaves map[string][]security.PermissionRule
}

func indexComparisonRules(rules []security.PermissionRule) comparisonRules {
	idx := comparisonRules{map[string][]security.PermissionRule{}, map[string][]security.PermissionRule{}}
	for _, r := range rules {
		key := r.Code
		if key == "admin.*" {
			key = "*"
		}
		idx.exact[key] = append(idx.exact[key], r)
		if i := strings.LastIndexByte(key, '.'); i > 0 {
			idx.leaves[key[:i]] = append(idx.leaves[key[:i]], r)
		}
	}
	return idx
}
func (idx comparisonRules) candidates(code string) []security.PermissionRule {
	result := append([]security.PermissionRule{}, idx.exact["*"]...)
	for i, c := range code {
		if c == '.' {
			key := code[:i+1] + "*"
			if key != "admin.*" && key != code {
				result = append(result, idx.exact[key]...)
			}
		}
	}
	if code != "*" && code != "admin.*" {
		result = append(result, idx.exact[code]...)
	}
	return result
}
func (idx comparisonRules) match(code string) *security.PermissionRule {
	return selectedPermissionRule(idx.candidates(code), code)
}
func (idx comparisonRules) numeric(prefix string) int32 {
	return permissionRulesNumericValue(append(idx.candidates(prefix), idx.leaves[prefix]...), prefix)
}

type permissionTemplateTrie struct {
	next map[string]*permissionTemplateTrie
	node *domain.Permission
	rank int
}

func (t *permissionTemplateTrie) insert(p *domain.Permission, rank int) {
	for part := range strings.SplitSeq(p.Code, ".") {
		if _, ok := templateVariableName(part); ok {
			part = ""
		}
		if t.next == nil {
			t.next = map[string]*permissionTemplateTrie{}
		}
		if t.next[part] == nil {
			t.next[part] = &permissionTemplateTrie{}
		}
		t = t.next[part]
	}
	if t.node == nil {
		t.node, t.rank = p, rank
	}
}
func (t *permissionTemplateTrie) match(code string) *domain.Permission {
	parts := strings.Split(code, ".")
	var best *domain.Permission
	score, rank := -1, 0
	var visit func(*permissionTemplateTrie, int, int)
	visit = func(n *permissionTemplateTrie, i, literals int) {
		if n == nil {
			return
		}
		if i == len(parts) {
			if n.node != nil && (literals > score || literals == score && n.rank < rank) {
				best, score, rank = n.node, literals, n.rank
			}
			return
		}
		if parts[i] != "" {
			visit(n.next[parts[i]], i+1, literals+1)
		}
		visit(n.next[""], i+1, literals)
	}
	visit(t, 0, 0)
	return best
}
