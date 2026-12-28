package httpapi

import (
	"net/http"

	"github.com/jackc/pgx/v5"
)

// Only pass explicitly selected, non-secret facts. A failed audit aborts the mutation.
func recordAdminOperation(r *http.Request, tx pgx.Tx, action, target string, status int, facts map[string]any) error {
	if facts == nil {
		facts = map[string]any{}
	}
	facts["requestId"] = r.Header.Get("X-Request-ID")
	_, err := tx.Exec(r.Context(), `insert into app_logs(category,level,actor_id,action,target,method,path,status,payload)
 values('admin_operation','info',$1,$2,$3,$4,$5,$6,$7::jsonb)`, currentClaims(r).Subject, action, target, r.Method, r.URL.Path, status, facts)
	return err
}
