package httpapi

import (
	"context"
	"github.com/jackc/pgx/v5/pgxpool"
	"strings"
	"testing"
)

type paginationPlanNode struct {
	Kind     string               `json:"Node Type"`
	Name     string               `json:"Relation Name"`
	Index    string               `json:"Index Name"`
	Children []paginationPlanNode `json:"Plans"`
}

func paginationScalePlan(t *testing.T, ctx context.Context, pool *pgxpool.Pool, query string, args ...any) string {
	t.Helper()
	var results []struct{ Plan paginationPlanNode }
	if err := pool.QueryRow(ctx, "explain (analyze,buffers,format json) "+query, args...).Scan(&results); err != nil || len(results) != 1 {
		t.Fatalf("explain: %v", err)
	}
	var out strings.Builder
	var visit func(paginationPlanNode)
	visit = func(n paginationPlanNode) {
		out.WriteString(n.Kind + " on " + n.Name + " " + n.Index + "\n")
		for _, child := range n.Children {
			visit(child)
		}
	}
	visit(results[0].Plan)
	return out.String()
}
