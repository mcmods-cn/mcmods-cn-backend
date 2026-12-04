package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"mcmods-cn-backend/internal/config"
	"mcmods-cn-backend/internal/querycache"
	"mcmods-cn-backend/internal/security"
)

type applicationFixtureCore struct {
	pool         *pgxpool.Pool
	server       *Server
	userID       int64
	claims       security.Claims
	userPublicID string
	modID        int64
	modPublicID  string
	routeID      int64
}

func newApplicationFixtureCore(t *testing.T) *applicationFixtureCore {
	t.Helper()
	ctx := t.Context()
	originalPool := newOCT02IsolatedDatabase(t, ctx)
	cfg := config.Load()
	configuration := originalPool.Config().Copy()
	// Preserve the real schema, FKs and append-only audit triggers. The owned
	// database is dropped as a unit; it never needs to hard-delete audit actors.
	configuration.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(ctx, configuration)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	cache := querycache.New(config.RedisConfig{})
	t.Cleanup(func() { _ = cache.Close() })
	f := &applicationFixtureCore{pool: pool, server: &Server{db: pool, cfg: cfg, cache: cache}}
	key := "application-core-" + randomHex(8)
	cfg.JWTSecret = "application-tests-at-least-thirty-two-characters"
	var token string
	f.userID, f.userPublicID, token = createTEST044User(t, ctx, pool, cfg, key, "UTC")
	f.claims, err = security.ParseToken(cfg.JWTSecret, token)
	if err != nil {
		t.Fatal(err)
	}
	f.claims.Subject = f.userID
	grantTEST044Permissions(t, ctx, pool, f.userID, "creator.claim", "project.editor.apply")
	if err = pool.QueryRow(ctx, `insert into mods(project_code,slug,primary_name,submitted_by,review_status) values(new_public_id(),$1,'Synthetic application project',$2,'approved') returning id`, key, f.userID).Scan(&f.modID); err != nil {
		t.Fatal(err)
	}
	if err = pool.QueryRow(ctx, `select id,public_id from public_routes where entity_type='mod' and internal_id=$1`, f.modID).Scan(&f.routeID, &f.modPublicID); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *applicationFixtureCore) request(t *testing.T, method, path, body string) *http.Request {
	t.Helper()
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	t.Cleanup(cancel)
	return r.WithContext(context.WithValue(ctx, claimsContextKey, f.claims))
}

func (f *applicationFixtureCore) creator(t *testing.T) string {
	t.Helper()
	var id int64
	var publicID string
	name := "Synthetic author " + randomHex(8)
	if err := f.pool.QueryRow(context.Background(), `insert into creators(kind,name,normalized_name,review_status,created_by) values('author',$1,$2,'approved',$3) returning id,public_id`, name, strings.ToLower(name), f.userID).Scan(&id, &publicID); err != nil {
		t.Fatal(err)
	}
	return publicID
}

func TestCreatorClaimProofBoundariesCoreIntegration(t *testing.T) {
	f := newApplicationFixtureCore(t)
	for _, testcase := range []struct {
		name, proof string
		files       []string
		status      int
	}{
		{"empty", "   ", nil, http.StatusBadRequest},
		{"arbitrary attachment", "", []string{"not-a-file"}, http.StatusBadRequest},
		{"too long", strings.Repeat("x", 10001), nil, http.StatusBadRequest},
		{"unicode proof", strings.Repeat("证", 10000), nil, http.StatusCreated},
	} {
		t.Run(testcase.name, func(t *testing.T) {
			id := f.creator(t)
			body, err := json.Marshal(map[string]any{"proofMarkdown": testcase.proof, "proofFileIds": testcase.files})
			if err != nil {
				t.Fatal(err)
			}
			r := f.request(t, http.MethodPost, "/claims", string(body))
			r.SetPathValue("publicId", id)
			response := httptest.NewRecorder()
			f.server.claimCreator(response, r)
			if response.Code != testcase.status {
				t.Fatalf("status=%d want=%d body=%s", response.Code, testcase.status, response.Body.String())
			}
			var count int
			if err = f.pool.QueryRow(context.Background(), `select count(*) from creator_claims claim join creators creator on creator.id=claim.creator_id where creator.public_id=$1`, id).Scan(&count); err != nil {
				t.Fatal(err)
			}
			if testcase.status == http.StatusBadRequest && count != 0 {
				t.Fatalf("invalid proof persisted %d claims", count)
			}
		})
	}
}

func TestCreatorOwnedAttachmentProofCoreIntegration(t *testing.T) {
	f := newApplicationFixtureCore(t)
	for _, owned := range []bool{true, false} {
		t.Run(fmt.Sprintf("owned=%t", owned), func(t *testing.T) {
			var id int64
			var publicID string
			uploaderID := f.userID
			if !owned {
				key := "synthetic-other-" + randomHex(8)
				if err := f.pool.QueryRow(context.Background(), `insert into users(username,email,password_hash) values($1,$2,'synthetic') returning id`, key, key+"@example.test").Scan(&uploaderID); err != nil {
					t.Fatal(err)
				}
			}
			if err := f.pool.QueryRow(context.Background(), `insert into oss_files(object_key,original_name,size_bytes,uploader_id,scan_status) values($1,'proof.txt',16,nullif($2,0),'clean') returning id,public_id`, "synthetic/application-core/"+randomHex(8), uploaderID).Scan(&id, &publicID); err != nil {
				t.Fatal(err)
			}
			r := f.request(t, http.MethodPost, "/claims", fmt.Sprintf(`{"proofMarkdown":"","proofFileIds":[%q]}`, publicID))
			r.SetPathValue("publicId", f.creator(t))
			response := httptest.NewRecorder()
			f.server.claimCreator(response, r)
			expected := http.StatusBadRequest
			if owned {
				expected = http.StatusCreated
			}
			if response.Code != expected {
				t.Fatalf("owned=%t status=%d body=%s", owned, response.Code, response.Body.String())
			}
		})
	}
}

func TestEditorUnicodeProofBoundariesIntegration(t *testing.T) {
	f := newApplicationFixtureCore(t)
	for _, n := range []int{10001, 10000} {
		body, _ := json.Marshal(map[string]string{"proofMarkdown": strings.Repeat("𠀀", n)})
		r := f.request(t, "POST", "/applications", string(body))
		r.SetPathValue("projectType", "mod")
		r.SetPathValue("projectId", f.modPublicID)
		w := httptest.NewRecorder()
		f.server.projectEditorApplications(w, r)
		want := 201
		if n > 10000 {
			want = 400
		}
		if w.Code != want {
			t.Fatalf("%d Unicode characters: %d %s", n, w.Code, w.Body)
		}
	}
}

func TestClaimApprovalAuditAndGrantCommitTogetherIntegration(t *testing.T) {
	f := newApplicationFixtureCore(t)
	ctx := t.Context()
	creator := f.creator(t)
	var claim string
	if err := f.pool.QueryRow(ctx, `insert into creator_claims(creator_id,user_id,proof_markdown,status) select id,$2,'proof','pending' from creators where public_id=$1 returning public_id`, creator, f.userID).Scan(&claim); err != nil {
		t.Fatal(err)
	}
	cfg := f.server.cfg
	cfg.JWTSecret = "application-tests-at-least-thirty-two-characters"
	admin, _, token := createTEST044User(t, ctx, f.pool, cfg, "claim-reviewer", "UTC")
	grantTEST044Permissions(t, ctx, f.pool, admin, "creator.claim.review")
	operator, err := security.ParseToken(cfg.JWTSecret, token)
	if err != nil {
		t.Fatal(err)
	}
	operator.Subject = admin
	review := func() int {
		r := httptest.NewRequest("PATCH", "/claim", strings.NewReader(`{"status":"approved"}`))
		r.SetPathValue("id", claim)
		w := httptest.NewRecorder()
		f.server.reviewCreatorClaim(w, r.WithContext(context.WithValue(ctx, claimsContextKey, operator)))
		return w.Code
	}
	if _, err = f.pool.Exec(ctx, `create function fail_claim_audit() returns trigger language plpgsql as $$ begin if new.action='author_claim.approve' then raise exception 'synthetic audit failure'; end if; return new; end $$; create trigger fail_claim_audit before insert on permission_audit_logs for each row execute function fail_claim_audit()`); err != nil {
		t.Fatal(err)
	}
	if got := review(); got != 500 {
		t.Fatalf("fault returned %d", got)
	}
	var status string
	if err = f.pool.QueryRow(ctx, "select status from creator_claims where public_id=$1", claim).Scan(&status); err != nil || status != "pending" {
		t.Fatalf("approval escaped rollback: %s %v", status, err)
	}
	if _, err = f.pool.Exec(ctx, "drop trigger fail_claim_audit on permission_audit_logs"); err != nil {
		t.Fatal(err)
	}
	if got := review(); got != 200 {
		t.Fatalf("approval after recovery: %d", got)
	}
	var count int
	if err = f.pool.QueryRow(ctx, "select count(*) from permission_audit_logs where action='author_claim.approve' and target_user_id=$1", f.userID).Scan(&count); err != nil || count != 1 {
		t.Fatalf("approval audit count=%d err=%v", count, err)
	}
}

func TestOwnEditorHistoryScopesCursorToApplicantAndProjectIntegration(t *testing.T) {
	f := newApplicationFixtureCore(t)
	if _, err := f.pool.Exec(t.Context(), `insert into project_editor_applications(target_route_id,user_id,proof_markdown,status) select $1,$2,'evidence','rejected' from generate_series(1,3)`, f.routeID, f.userID); err != nil {
		t.Fatal(err)
	}
	load := func(cursor string) ([]projectEditorApplicationResponse, string) {
		r := f.request(t, "GET", "/applications?limit=2&cursor="+cursor, "")
		r.SetPathValue("projectType", "mod")
		r.SetPathValue("projectId", f.modPublicID)
		w := httptest.NewRecorder()
		f.server.projectEditorApplications(w, r)
		if w.Code != 200 {
			t.Fatalf("history status %d: %s", w.Code, w.Body)
		}
		var body struct {
			Data struct {
				Items      []projectEditorApplicationResponse
				NextCursor string
			}
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		return body.Data.Items, body.Data.NextCursor
	}
	first, cursor := load("")
	if len(first) != 2 || cursor == "" {
		t.Fatalf("first page %d %q", len(first), cursor)
	}
	second, next := load(cursor)
	if len(second) != 1 || next != "" {
		t.Fatalf("second page %d %q", len(second), next)
	}
	if _, err := parseScopedEditorApplicationPage(url.Values{"limit": {"2"}, "cursor": {cursor}}, f.routeID, f.userID+1); err == nil {
		t.Fatal("cursor accepted for another applicant")
	}
}
