// Command activity_boundaries inventories mutation endpoints and their direct
// activity transaction calls. It is read-only and never labels an unreviewed
// branch safe: routing dispatch and inferred middleware require path review.
package main

import (
	"encoding/json"
	"flag"
	"go/ast"
	"os"
	"path/filepath"
	"sort"

	"mcmods-cn-backend/tools/audit/internal/routeinventory"
)

type Boundary struct {
	Function            string   `json:"function"`
	File                string   `json:"file"`
	Line                int      `json:"line"`
	Commits             []int    `json:"commit_lines"`
	Annotations         []int    `json:"annotation_lines"`
	AtomicEnqueues      []int    `json:"atomic_enqueue_lines"`
	Skips               []int    `json:"skip_lines"`
	DirectMutationCalls []int    `json:"mutation_call_lines"`
	Callees             []string `json:"callees"`
}
type Route struct {
	Pattern    string    `json:"pattern"`
	Handler    string    `json:"handler"`
	Review     string    `json:"review"`
	Guard      string    `json:"guard"`
	Permission string    `json:"permission,omitempty"`
	File       string    `json:"file"`
	Line       int       `json:"line"`
	Boundary   *Boundary `json:"direct_boundary,omitempty"`
}

func includeRoute(method, handler string) bool {
	if method != "GET" && method != "HEAD" {
		return true
	}
	switch method + " " + handler {
	case "GET downloadCommentAttachment", "GET downloadFavoriteModpackExport", "GET downloadLogShare", "GET ossUploadLogs", "GET ossDownloadStats":
		return true
	}
	return false
}

func main() {
	root := flag.String("root", ".", "backend repository root")
	flag.Parse()
	boundaries := map[string]*Boundary{}
	fset, files, err := routeinventory.ParsePackage(filepath.Join(*root, "internal/httpapi"))
	if err != nil {
		panic(err)
	}
	for _, file := range files {
		relative := "internal/httpapi/" + filepath.Base(fset.Position(file.Pos()).Filename)
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			b := &Boundary{Function: fn.Name.Name, File: relative, Line: fset.Position(fn.Pos()).Line, Commits: []int{}, Annotations: []int{}, AtomicEnqueues: []int{}, Skips: []int{}, DirectMutationCalls: []int{}, Callees: []string{}}
			seen := map[string]bool{}
			ast.Inspect(fn.Body, func(node ast.Node) bool {
				call, ok := node.(*ast.CallExpr)
				if !ok {
					return true
				}
				name := ""
				switch fun := call.Fun.(type) {
				case *ast.Ident:
					name = fun.Name
				case *ast.SelectorExpr:
					name = fun.Sel.Name
				}
				line := fset.Position(call.Pos()).Line
				if !seen[name] && name != "" {
					b.Callees = append(b.Callees, name)
					seen[name] = true
				}
				switch name {
				case "Commit":
					b.Commits = append(b.Commits, line)
				case "annotateActivity", "annotateActivityID", "annotateActivityDelta", "annotateActivityIDDelta":
					b.Annotations = append(b.Annotations, line)
				case "EnqueueDurableTx", "enqueueRequestActivityTx":
					b.AtomicEnqueues = append(b.AtomicEnqueues, line)
				case "skipRequestActivity":
					b.Skips = append(b.Skips, line)
				case "Exec", "QueryRow":
					b.DirectMutationCalls = append(b.DirectMutationCalls, line)
				}
				return true
			})
			sort.Strings(b.Callees)
			// Several workers intentionally share names with HTTP handlers. Keep
			// their receiver-qualified symbols instead of replacing the Server
			// entry point (for example BlueprintWorker.convertBlueprint).
			key := fn.Name.Name
			if fn.Recv != nil && len(fn.Recv.List) > 0 {
				receiver := fn.Recv.List[0].Type
				if pointer, ok := receiver.(*ast.StarExpr); ok {
					receiver = pointer.X
				}
				if named, ok := receiver.(*ast.Ident); ok && named.Name != "Server" {
					key = named.Name + "." + key
				}
			}
			boundaries[key] = b
		}
	}
	routes := []Route{}
	for _, route := range routeinventory.Routes(fset, files) {
		if !includeRoute(route.Method, route.Handler) {
			continue
		}
		routes = append(routes, Route{
			Pattern: route.Method + " " + route.Path, Handler: route.Handler,
			Guard: route.Guard, Permission: route.Permission,
			File: "internal/httpapi/" + filepath.Base(route.Position.Filename), Line: route.Position.Line,
			Review: "STATIC_CANDIDATE_REQUIRES_BRANCH_REVIEW_NOT_A_PASS", Boundary: boundaries[route.Handler],
		})
	}
	sort.Slice(routes, func(i, j int) bool { return routes[i].Pattern < routes[j].Pattern })
	report := struct {
		Version    int                  `json:"version"`
		Rule       string               `json:"rule"`
		RouteCount int                  `json:"route_count"`
		Routes     []Route              `json:"routes"`
		Functions  map[string]*Boundary `json:"functions"`
	}{2, "Receiver-disambiguated Server route inventory. Direct call inventory only. Inferred activity middleware may apply even without annotateActivity. Atomic calls/skips in one branch do not establish all branches or transitive helpers are safe. This tool performs no data repair or reward reconstruction.", len(routes), routes, boundaries}
	encoder := json.NewEncoder(os.Stdout)
	encoder.SetIndent("", "  ")
	if err = encoder.Encode(report); err != nil {
		panic(err)
	}
}
