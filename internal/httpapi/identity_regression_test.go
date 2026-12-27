package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"mcmods-cn-backend/internal/config"
	"mcmods-cn-backend/internal/security"
)

func TestIdentityCredentialAdmission(t *testing.T) {
	n := credentialCapacity()
	if !credentialSlots.TryAcquire(n) {
		t.Fatal("credential budget unexpectedly occupied")
	}
	func() {
		defer credentialSlots.Release(n)
		ctx, stop := context.WithCancel(context.Background())
		stop()
		if _, ok, err := hashCredential(ctx, "unused"); ok || !errors.Is(err, errCredentialBusy) {
			t.Fatal("canceled work admitted")
		}
		start := time.Now()
		if valid, ok := verifyCredential(context.Background(), "unused", loginDummyPasswordHash); valid || ok || time.Since(start) > 2*time.Second {
			t.Fatal("saturated budget must shed password work")
		}
	}()
	hash, ok, err := hashCredential(context.Background(), "多字节密码")
	if !ok || err != nil {
		t.Fatal("credential slots were not returned", err)
	}
	if valid, admitted := verifyCredential(context.Background(), "多字节密码", hash); !valid || !admitted {
		t.Fatal("credential round trip")
	}
	if security.ValidPasswordLength(strings.Repeat("字", 342)) || !security.ValidPasswordLength(strings.Repeat("字", 341)+"x") {
		t.Fatal("password must use UTF-8 bytes")
	}
}

func TestIdentityProofDeliveryClaimAndRegistration(t *testing.T) {
	f := newTEST013Fixture(t)
	ctx, db := f.ctx, f.db
	s := f.origin.Config.Handler.(*Server)
	hash, err := security.HashPassword("123456")
	if err != nil {
		t.Fatal(err)
	}
	const email = "proof@example.invalid"
	stage := func(purpose string) int64 {
		t.Helper()
		var id int64
		if err := db.QueryRow(ctx, `insert into email_verification_codes(email,purpose,code_hash,delivery,expires_at) values($1,$2,$3,'pending',clock_timestamp()+interval '5 minutes') returning id`, email, purpose, hash).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	settle := func(id int64, sent, want bool) {
		t.Helper()
		n, err := s.settleVerification(ctx, id, sent)
		if err != nil || (n > 0) != want {
			t.Fatalf("settle %d remaining=%d err=%v", id, n, err)
		}
	}
	first := stage("login")
	if _, e := verifiedEmailCodeID(ctx, db, email, "login", "123456"); !errors.Is(e, pgx.ErrNoRows) {
		t.Fatalf("pending: %v", e)
	}
	settle(first, true, true)
	settle(stage("login"), false, false)
	if got, e := verifiedEmailCodeID(ctx, db, email, "login", "123456"); got != first || e != nil {
		t.Fatal("failed delivery retired live proof", e)
	}
	late, current := stage("login"), stage("login")
	settle(current, true, true)
	settle(late, true, false)
	if !errors.Is(claimVerifiedEmailCode(ctx, db, first), pgx.ErrNoRows) {
		t.Fatal("old proof claimable")
	}
	results := make(chan error, 2)
	for range 2 {
		go func() { results <- claimVerifiedEmailCode(ctx, db, current) }()
	}
	a, b := <-results, <-results
	if (a == nil) == (b == nil) || !errors.Is(errors.Join(a, b), pgx.ErrNoRows) {
		t.Fatalf("claim %v %v", a, b)
	}
	if _, e := verifiedEmailCodeID(ctx, db, email, "login", "123456"); !errors.Is(e, pgx.ErrNoRows) {
		t.Fatal("consumption resurrected a previous code", e)
	}
	settle(stage("login"), true, true)
	raw := f.require(t, "", "POST", "/api/v1/auth/email-login", map[string]string{"email": email, "code": "123456"}, 404)
	var result struct {
		Details struct{ RegistrationToken string }
	}
	if json.Unmarshal(raw, &result) != nil || len(result.Details.RegistrationToken) != 32 {
		t.Fatal("handoff missing")
	}
	reg := map[string]string{"email": email, "username": "proofTest", "password": "多字节密码", "registrationToken": result.Details.RegistrationToken, "preferredUILanguage": "xx-ZZ"}
	f.require(t, "", "POST", "/api/v1/auth/register", reg, 400)
	reg["preferredUILanguage"] = "zh-CN"
	f.require(t, "", "POST", "/api/v1/auth/register", reg, 201)
	f.require(t, "", "POST", "/api/v1/auth/register", reg, 401)
	settle(stage("reset"), true, true)
	reset := map[string]string{"email": email, "code": "123456", "password": "new-password-long"}
	f.require(t, "", "POST", "/api/v1/auth/password/reset", reset, 200)
	f.require(t, "", "POST", "/api/v1/auth/password/reset", reset, 401)
	var live int
	if e := db.QueryRow(ctx, `select count(*) from auth_sessions a join users u on u.id=a.user_id where email=$1 and a.revoked_at is null`, email).Scan(&live); e != nil || live != 0 {
		t.Fatalf("reset left sessions: %d %v", live, e)
	}
	f.require(t, "", "POST", "/api/v1/auth/login", map[string]string{"account": email, "accountType": "email", "password": reset["password"]}, 200)
}

func TestIdentityMalformedAdmissionAndAmbiguousLogin(t *testing.T) {
	f := newTEST013Fixture(t)
	s := f.origin.Config.Handler.(*Server)
	for i := 0; i < 8; i++ {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPost, "/api/v1/auth/email-login", strings.NewReader(`{"email":"broken\u0000@","code":"bad"}`)).WithContext(f.ctx)
		s.emailLogin(w, r)
		if i < 6 && w.Code != 401 || i >= 6 && (w.Code != 429 || w.Header().Get("Retry-After") == "") {
			t.Fatalf("malformed attempt %d: %d %s", i, w.Code, w.Body)
		}
	}
	var logs int
	if e := f.db.QueryRow(f.ctx, `select count(*) from user_login_logs where reason='invalid_email_code_format' and account like 'invalid:%'`).Scan(&logs); e != nil || logs != 6 {
		t.Fatal("unbounded malformed login audit", logs, e)
	}
	var public string
	if e := f.db.QueryRow(f.ctx, `select public_id from users where id=$1`, f.userIDs[f.editor]).Scan(&public); e != nil {
		t.Fatal(e)
	}
	hash, err := security.HashPassword("correct-password")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.db.Exec(f.ctx, `update users set username=case when id=$1 then $2 else username end,password_hash=$3 where id=any($4)`, f.userIDs[f.otherEditor], public, hash, []int64{f.userIDs[f.otherEditor], f.userIDs[f.editor]}); err != nil {
		t.Fatal(err)
	}
	for mode, token := range map[string]string{"": "", "publicId": f.editor, "username": f.otherEditor} {
		want := 200
		if mode == "" {
			want = 401
		}
		raw := f.require(t, "", "POST", "/api/v1/auth/login", map[string]string{"account": public, "accountType": mode, "password": "correct-password"}, want)
		if mode != "" {
			var uid int64
			if e := f.db.QueryRow(f.ctx, `select user_id from user_login_logs where account=$1 and success order by id desc limit 1`, public).Scan(&uid); e != nil || uid != f.userIDs[token] {
				t.Fatal("ambiguous account mode", mode, uid, e, len(raw))
			}
		}
	}
}

func TestIdentityWeChatAliasesAndParallelFlows(t *testing.T) {
	f := newTEST013Fixture(t)
	s := f.origin.Config.Handler.(*Server)
	profile := oauthProviderProfile{Provider: "wechat", ProviderUserID: "app:open_identity"}
	bind := func(p oauthProviderProfile) (loginAccount, error) {
		return s.bindOAuth(f.ctx, p, clientLocation{}, nil, true)
	}
	if _, err := s.bindOAuth(f.ctx, profile, clientLocation{}, nil, false); !errors.Is(err, errOAuthChoice) {
		t.Fatal("unexpected implicit creation", err)
	}
	var wg sync.WaitGroup
	users := make([]loginAccount, 2)
	errs := make([]error, 2)
	for i := range users {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p := profile
			if i == 1 {
				p.UnionID = "first-union"
			}
			users[i], errs[i] = bind(p)
		}()
	}
	wg.Wait()
	if errs[0] != nil || errs[1] != nil || users[0].ID != users[1].ID || strings.Contains(users[0].Username, "open_identity") {
		t.Fatal("alias split", errs)
	}
	if u, e := bind(profile); e != nil || u.ID != users[0].ID {
		t.Fatal("union id unavailable", e)
	}
	profile.ProviderUserID = "second:other"
	profile.UnionID = "second-union"
	other, err := bind(profile)
	if err != nil || other.ID == users[0].ID {
		t.Fatal("unrelated owner", err)
	}
	profile.UnionID = "first-union"
	if _, e := bind(profile); !errors.Is(e, errOAuthConflict) {
		t.Fatalf("cross-owner link: %v", e)
	}
	cfg := oauthProviderConfig{ClientID: "app"}
	states := []string{strings.Repeat("a", 32), strings.Repeat("b", 32)}
	browser := httptest.NewRequest("GET", "/", nil).WithContext(f.ctx)
	for i, state := range states {
		out := httptest.NewRecorder()
		if !s.saveOAuthFlow(out, browser, "wechat", cfg, state, oauthFlow{next: fmt.Sprintf("/tab%d", i)}) {
			t.Fatal("save flow", out.Body)
		}
		browser.AddCookie(out.Result().Cookies()[0])
	}
	for i := 1; i >= 0; i-- {
		take := func(r *http.Request) (string, error) {
			flow, e := s.takeOAuthFlow(httptest.NewRecorder(), r, "wechat", cfg, states[i], false)
			if flow.bind != nil || flow.choice != nil {
				t.Fatal("login flow returned a different intent")
			}
			return flow.next, e
		}
		if _, e := take(httptest.NewRequest("GET", "/", nil)); e == nil {
			t.Fatal("missing browser secret accepted")
		}
		if next, e := take(browser); e != nil || next != fmt.Sprintf("/tab%d", i) {
			t.Fatal("cross-tab redirect", next, e)
		}
		if _, e := take(browser); e == nil {
			t.Fatal("replayed state")
		}
	}
}

func TestIdentityHTTPBoundaries(t *testing.T) {
	s := &Server{mux: http.NewServeMux(), cfg: config.Config{FrontendOrigin: "https://site.example", OSSGate: new(config.OSSAvailability)}}
	s.cfg.OSSGate.Publish("read_error", [32]byte{})
	s.routes()
	chain := s.securityHeaders(s.cors(s.logAccess(s.mux)))
	for _, tc := range []struct {
		method, path string
		status       int
	}{
		{"OPTIONS", "/mods/a/export-imports/uploads/presign", 204},
		{"POST", "/mods/a/export-imports/uploads/presign", 503},
		{"POST", "/mods/a/catalog-imports/uploads/complete", 503},
		{"GET", "/mods/a/export-imports/task", 401},
		{"POST", "/mods/a/catalog-imports/task/cancel", 401},
		{"POST", "/mods/a/export-imports/task/retry", 401},
		{"GET", "/users/me/files", 401},
	} {
		req := httptest.NewRequest(tc.method, "/api/v1"+tc.path, nil)
		req.Header.Set("Origin", s.cfg.FrontendOrigin)
		w := httptest.NewRecorder()
		chain.ServeHTTP(w, req)
		if w.Code != tc.status || w.Header().Get("Access-Control-Allow-Origin") != s.cfg.FrontendOrigin || w.Header().Get("X-Frame-Options") == "" {
			t.Fatalf("%+v status %d %v", tc, w.Code, w.Header())
		}
		if tc.status != 204 && (!strings.Contains(w.Header().Get("Cache-Control"), "no-store") || w.Header().Get("X-Request-ID") == "") {
			t.Fatal("private response headers", w.Header())
		}
		if tc.status == 503 && (w.Header().Get("Retry-After") != "15" || !strings.Contains(w.Body.String(), `"retryAfter":15`)) {
			t.Fatal("retry contract", w.Body)
		}
	}
	for _, late := range []bool{false, true} {
		w := httptest.NewRecorder()
		func() {
			defer func() {
				if v := recover(); late != (v == http.ErrAbortHandler) {
					t.Fatalf("panic boundary: %v", v)
				}
			}()
			s.logAccess(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if late {
					_, _ = w.Write([]byte("stream"))
				}
				panic("private")
			})).ServeHTTP(w, httptest.NewRequest("GET", "/api/test", nil))
		}()
		if late && w.Body.String() != "stream" || !late && (w.Code != 500 || strings.Contains(w.Body.String(), "private")) {
			t.Fatal("panic output", w.Code, w.Body)
		}
	}
	out := httptest.NewRecorder()
	writeJSON(out, 201, make(chan int))
	if out.Code != 500 || !json.Valid(out.Body.Bytes()) {
		t.Fatal("encoder committed success")
	}
	for _, kind := range []string{"small", "large", "stream"} {
		w := httptest.NewRecorder()
		r := httptest.NewRequest("GET", "/api/test", nil)
		r.Header.Add("Accept-Encoding", "br")
		r.Header.Add("Accept-Encoding", "gzip")
		s.compression(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			switch kind {
			case "small":
				writeJSON(w, 200, true)
			case "large":
				writeJSON(w, 200, strings.Repeat("x", 300))
			default:
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(200)
			}
		})).ServeHTTP(w, r)
		if (w.Header().Get("Content-Encoding") == "gzip") != (kind == "large") {
			t.Fatal("compression", kind)
		}
	}
}
