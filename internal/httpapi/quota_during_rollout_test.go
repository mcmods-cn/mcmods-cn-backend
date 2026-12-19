package httpapi

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"

	"mcmods-cn-backend/internal/antiabuse"
	"mcmods-cn-backend/internal/config"
	"mcmods-cn-backend/internal/querycache"
	"mcmods-cn-backend/internal/security"
)

func sharedQuotaCache(t *testing.T, addr string) *querycache.Cache {
	t.Helper()
	cache := querycache.New(config.RedisConfig{
		Enabled: true, Required: true, RateLimitFailClosed: true, AuthRateLimitEnabled: true,
		Addr: addr, Prefix: "rollout", Namespace: "quota", PoolSize: 4,
		DialTimeout: 200 * time.Millisecond, ReadTimeout: time.Second, WriteTimeout: time.Second,
	})
	t.Cleanup(func() { _ = cache.Close() })
	return cache
}

func assertQuotaResponse(t *testing.T, response *httptest.ResponseRecorder, status int, code string, seconds int) {
	t.Helper()
	var out apiResponse
	if err := json.Unmarshal(response.Body.Bytes(), &out); err != nil || response.Code != status ||
		out.Code != code || out.RetryAfter != seconds || response.Header().Get("Retry-After") != strconv.Itoa(seconds) ||
		strings.Contains(strings.ToLower(response.Body.String()), "redis") {
		t.Fatalf("expected %d %s retry=%d, got %d %s %s", status, code, seconds, response.Code, response.Header(), response.Body.String())
	}
}

func TestQuotaHTTPConsumersDistinguishOutageFromExhaustion(t *testing.T) {
	store := miniredis.RunT(t)
	cache := sharedQuotaCache(t, store.Addr())
	abuse := antiabuse.New(t.Context(), config.AntiAbuseConfig{Enabled: true}, nil, cache)
	t.Cleanup(func() { _ = abuse.Close(context.Background()) })
	s := &Server{cache: cache, antiAbuse: abuse, realtime: newRealtimeHub()}
	const email = "example@quota.test"
	const ip = "192.0.2.20"
	for _, key := range []string{"auth:login:account:" + authRateDigest(email), "auth:register:ip:" + ip,
		"auth:email-code:login:email:" + authRateDigest(email), "presence:user:42", "user-draft-write:42"} {
		key = "rollout:quota:limit:" + key
		if err := store.Set(key, "120"); err != nil {
			t.Fatal(err)
		}
		store.SetTTL(key, 1200*time.Millisecond)
	}
	ctx := context.WithValue(t.Context(), claimsContextKey, security.Claims{Subject: 42})
	for _, test := range []struct {
		name, body, code string
		handler          http.HandlerFunc
	}{
		{"password", `{"account":"example@quota.test","password":"unused"}`, "auth_rate_limited", s.login},
		{"email", `{"email":"example@quota.test","code":"123456"}`, "auth_rate_limited", s.emailLogin},
		{"register", `{"username":"Example42","password":"password42","email":"example@quota.test","code":"123456","timezone":"UTC"}`, "auth_rate_limited", s.register},
		{"code", `{"email":"example@quota.test"}`, "auth_rate_limited", s.requestEmailCode},
		{"presence", "malformed", "PRESENCE_RATE_LIMIT", s.touchSitePresence},
		{"draft", "", "DRAFT_WRITE_RATE_LIMIT", func(w http.ResponseWriter, r *http.Request) {
			if s.consumeUserDraftWriteBudget(w, r, 42) {
				t.Error("draft write unexpectedly admitted")
			}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			for _, outage := range []bool{false, true} {
				if outage {
					store.SetError("READONLY redis instance")
					defer store.SetError("")
				}
				request := httptest.NewRequestWithContext(ctx, http.MethodPost, "/", strings.NewReader(test.body))
				request.RemoteAddr = ip + ":443"
				response := httptest.NewRecorder()
				test.handler(response, request)
				if outage {
					assertQuotaResponse(t, response, 503, "rate_limit_unavailable", 5)
				} else {
					assertQuotaResponse(t, response, 429, test.code, 2)
				}
			}
		})
	}
	store.SetError("NOPERM redis scripting denied")
	for name, handler := range map[string]http.HandlerFunc{
		"mod":      func(w http.ResponseWriter, r *http.Request) { s.allowModContentRead(w, r, "mod", 1) },
		"log":      func(w http.ResponseWriter, r *http.Request) { s.allowLogShareRead(w, r, "log", 1) },
		"crawler":  s.botTraffic(http.NotFoundHandler()).ServeHTTP,
		"realtime": s.realtimeEvents,
	} {
		t.Run(name, func(t *testing.T) {
			request := httptest.NewRequestWithContext(ctx, http.MethodGet, "/", nil)
			request.Header.Set("User-Agent", "ExampleSpider/1.0")
			response := httptest.NewRecorder()
			handler(response, request)
			assertQuotaResponse(t, response, 503, "rate_limit_unavailable", 5)
		})
	}
}

func TestRateLimitProtectedWritesAndMetricsIntegration(t *testing.T) {
	f := newTEST013Fixture(t)
	store := miniredis.RunT(t)
	cache := sharedQuotaCache(t, store.Addr())
	abuse := antiabuse.New(f.ctx, config.AntiAbuseConfig{Enabled: true}, f.db, cache)
	t.Cleanup(func() {
		if err := abuse.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})
	s := &Server{db: f.db, cache: cache, antiAbuse: abuse}
	for _, keys := range [][2]string{{"old", "new"}, {"new", "old"}} {
		s.cfg.AntiAbuse.HMACSecret, s.cfg.AntiAbuse.HMACSecretPrevious = keys[0], keys[1]
		request := httptest.NewRequestWithContext(f.ctx, http.MethodPost, "/", nil)
		request.SetPathValue("publicId", f.modCode)
		response := httptest.NewRecorder()
		s.recordMetricView(response, request)
		if response.Code != http.StatusNoContent {
			t.Fatalf("anonymous metric during rotation: %d %s", response.Code, response.Body)
		}
	}
	var views int
	if err := f.db.QueryRow(f.ctx, `select coalesce(sum(views),0) from content_view_daily
		where object_route_id=(select id from public_routes where public_id=$1)`, f.modCode).Scan(&views); err != nil || views != 1 {
		t.Fatalf("anonymous views across rotation=%d want 1 err=%v", views, err)
	}
	user := f.userIDs[f.editor]
	ctx := context.WithValue(f.ctx, claimsContextKey, security.Claims{Subject: user})
	for _, prefix := range []string{"abuse:write.generic:burst:user:", "metric-view:user:"} {
		key := "rollout:quota:limit:" + prefix + strconv.FormatInt(user, 10)
		if err := store.Set(key, "10000"); err != nil {
			t.Fatal(err)
		}
		store.SetTTL(key, 1200*time.Millisecond)
	}
	for _, outage := range []bool{false, true} {
		if outage {
			store.SetError("READONLY redis instance")
		}
		write, view := httptest.NewRecorder(), httptest.NewRecorder()
		request := httptest.NewRequestWithContext(ctx, http.MethodPost, "/", nil)
		s.serveProtectedMutation(write, request, func(http.ResponseWriter, *http.Request) { t.Fatal("unexpected write") })
		request.SetPathValue("publicId", f.modCode)
		s.recordMetricView(view, request)
		if outage {
			assertQuotaResponse(t, write, 503, "rate_limit_unavailable", 5)
			assertQuotaResponse(t, view, 503, "rate_limit_unavailable", 5)
		} else {
			assertQuotaResponse(t, write, 429, "rate_limited", 2)
			assertQuotaResponse(t, view, 429, "METRIC_VIEW_RATE_LIMIT", 2)
		}
	}
}

func TestQuotaDuringRolloutRealRedis(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().(*net.TCPAddr)
	if err = listener.Close(); err != nil {
		t.Fatal(err)
	}
	stop := startAuditRealRedis(t, addr.Port)
	servers := []*Server{{cache: sharedQuotaCache(t, addr.String())}, {cache: sharedQuotaCache(t, addr.String())}}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	for i, keys := range [][2]string{{"old", "new"}, {"new", "old"}} {
		servers[i].antiAbuse = antiabuse.New(ctx, config.AntiAbuseConfig{
			Enabled: true, IPHashSecret: keys[0], IPHashSecretPrevious: keys[1],
		}, nil, servers[i].cache)
	}
	var wg sync.WaitGroup
	results := make(chan querycache.RateLimitResult, 32)
	rotated := make(chan querycache.RateLimitResult, cap(results))
	for i := range cap(results) {
		wg.Go(func() {
			s := servers[i%2]
			if err := s.cache.CheckRateLimit(ctx); err != nil {
				t.Error(err)
			}
			results <- s.authAttemptRateLimit(ctx, "same-account", "192.0.2.20", "")
			rotated <- s.antiAbuse.ExpensiveReadLimit(ctx, "test", "192.0.2.20", 7, time.Minute)
		})
	}
	wg.Wait()
	close(results)
	close(rotated)
	for decisions, want := range map[chan querycache.RateLimitResult]int{results: 12, rotated: 7} {
		allowed := 0
		for result := range decisions {
			if result.Unavailable || result.Backend != "redis" || result.RetryAfter <= 0 {
				t.Fatalf("unexpected shared decision: %+v", result)
			}
			if result.Allowed {
				allowed++
			}
		}
		if allowed != want {
			t.Fatalf("shared admissions=%d want %d", allowed, want)
		}
	}
	stop()
	for _, server := range servers {
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/", strings.NewReader(`{"account":"fresh-account","password":"unused"}`))
		response := httptest.NewRecorder()
		server.login(response, req)
		assertQuotaResponse(t, response, 503, "rate_limit_unavailable", 5)
		if server.cache.Metrics().RateLimitFalls != 0 {
			t.Fatal("shared outage fell back to a local quota")
		}
	}
	startAuditRealRedis(t, addr.Port)
	for _, server := range servers {
		for server.cache.CheckRateLimit(ctx) != nil {
			if ctx.Err() != nil {
				t.Fatal("Redis did not recover", ctx.Err())
			}
			time.Sleep(50 * time.Millisecond)
		}
		if result := server.authAttemptRateLimit(ctx, "fresh-account", "192.0.2.20", ""); !result.Allowed || result.Backend != "redis" {
			t.Fatalf("after restart: %+v", result)
		}
	}
}
