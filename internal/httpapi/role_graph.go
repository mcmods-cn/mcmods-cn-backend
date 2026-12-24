package httpapi

import (
	"context"
	"fmt"
	"net/http"
	"sort"

	"github.com/jackc/pgx/v5"
)

func requireRoleGraphWriterTx(w http.ResponseWriter, r *http.Request, tx pgx.Tx) bool {
	if _, err := tx.Exec(r.Context(), `select pg_advisory_xact_lock(hashtext('mcmods-cn-role-graph'))`); err != nil {
		writeError(w, http.StatusInternalServerError, "锁定权限组图失败")
		return false
	}
	actor, ok := requireCurrentWriteActor(w, r, tx)
	if !ok {
		return false
	}
	if !claimsAllow(actor, "permission.write") {
		writeError(w, http.StatusForbidden, "permission denied")
		return false
	}
	return true
}

func validateRoleGraphTx(ctx context.Context, tx pgx.Tx) error {
	rows, err := tx.Query(ctx, `select code,parents from roles order by code`)
	if err != nil {
		return err
	}
	defer rows.Close()
	graph := make(map[string][]string)
	for rows.Next() {
		var code string
		var parents []string
		if err = rows.Scan(&code, &parents); err != nil {
			return err
		}
		graph[code] = parents
	}
	if err = rows.Err(); err != nil {
		return err
	}
	return validateRoleGraph(graph)
}

func validateRoleGraph(graph map[string][]string) error {
	for code, parents := range graph {
		for _, parent := range parents {
			if _, exists := graph[parent]; !exists {
				return &requestError{message: fmt.Sprintf("role %s references missing parent %s", code, parent)}
			}
		}
	}
	const (
		unvisited = iota
		visiting
		visited
	)
	states := make(map[string]int, len(graph))
	var visit func(string) error
	visit = func(code string) error {
		switch states[code] {
		case visiting:
			return &requestError{message: fmt.Sprintf("role inheritance cycle includes %s", code)}
		case visited:
			return nil
		}
		states[code] = visiting
		for _, parent := range graph[code] {
			if err := visit(parent); err != nil {
				return err
			}
		}
		states[code] = visited
		return nil
	}
	for code := range graph {
		if err := visit(code); err != nil {
			return err
		}
	}
	return nil
}

func roleDeletionBlockersTx(ctx context.Context, tx pgx.Tx, roleID int64, code string, counts ...map[string]map[string]int64) ([]string, error) {
	blockers := make([]string, 0)
	if code == "admin" || code == "registered" || code == "banned" {
		blockers = append(blockers, "protected built-in role")
	}
	var defaultRole bool
	if err := tx.QueryRow(ctx, `select exists(select 1 from system_settings
		where key='permission.default_roles' and (value->>'registeredRole'=$1 or value->>'bannedRole'=$1))`, code).
		Scan(&defaultRole); err != nil {
		return nil, err
	}
	if defaultRole {
		blockers = append(blockers, "default role configuration")
	}
	parentRows, err := tx.Query(ctx, `select code from roles where $1=any(parents) order by code`, code)
	if err != nil {
		return nil, err
	}
	for parentRows.Next() {
		var child string
		if err = parentRows.Scan(&child); err != nil {
			parentRows.Close()
			return nil, err
		}
		blockers = append(blockers, "parent role "+child)
	}
	if err = parentRows.Err(); err != nil {
		parentRows.Close()
		return nil, err
	}
	parentRows.Close()
	trackRows, err := tx.Query(ctx, `select track_code from permission_role_track_roles
		where role_id=$1 order by track_code`, roleID)
	if err != nil {
		return nil, err
	}
	for trackRows.Next() {
		var trackCode string
		if err = trackRows.Scan(&trackCode); err != nil {
			trackRows.Close()
			return nil, err
		}
		blockers = append(blockers, "role track "+trackCode)
	}
	if err = trackRows.Err(); err != nil {
		trackRows.Close()
		return nil, err
	}
	trackRows.Close()
	// The role row is already locked against new FK references. Lock
	// existing bindings as well, so a renewal cannot race the archive.
	rows, err := tx.Query(ctx, `with bindings as materialized (
 select source,expires_at from user_role_bindings where role_id=$1 order by user_id for update)
 select source,count(*) filter(where expires_at is null or expires_at>statement_timestamp()),
 count(*) filter(where expires_at<=statement_timestamp()) from bindings group by source order by source`, roleID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	bound := false
	for rows.Next() {
		var source string
		var active, expired int64
		if err := rows.Scan(&source, &active, &expired); err != nil {
			return nil, err
		}
		bound = bound || active > 0
		if len(counts) != 0 {
			counts[0][source] = map[string]int64{"active": active, "expired": expired}
		}
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	if bound {
		blockers = append(blockers, "user bindings")
	}
	sort.Strings(blockers)
	return blockers, nil
}
