package httpapi

import (
	"mcmods-cn-backend/internal/searchindex"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"
)

func TestSearchSQLBudgetAndIndexCursor(t *testing.T) {
	w := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/", nil)
	for range cap(searchSQLSlots) {
		r, release := searchSQLBudget(w, req)
		if release == nil {
			t.Fatal("early rejection")
		}
		defer release()
		if deadline, ok := r.Context().Deadline(); !ok || time.Until(deadline) > 2*time.Second {
			t.Fatal("deadline")
		}
	}
	if _, release := searchSQLBudget(w, req); release != nil || w.Code != 503 || w.Header().Get("Retry-After") == "" {
		t.Fatal(w)
	}
	q := url.Values{"q": {"forge"}, "sort": {"heat"}}
	page, err := parseServerCatalogPageRequest(q)
	if err != nil {
		t.Fatal(err)
	}
	q.Set("cursor", serverCatalogNextCursor(page, searchindex.SearchHit{InternalID: 1, UpdatedAt: 1700000000, HeatSortDesc: 250000001}))
	w = httptest.NewRecorder()
	req.URL.RawQuery = q.Encode()
	(&Server{}).publicMinecraftServers(w, req)
	if w.Code != 503 {
		t.Fatal(w)
	}
}
func TestGatewayRebuiltChainOverridesVendorHeaders(t *testing.T) {
	r := httptest.NewRequest("GET", "/", nil)
	r.Header.Add("X-Forwarded-For", "1.1.1.1")
	r.Header.Add("X-Forwarded-For", "198.51.100.3, 192.0.2.30")
	r.Header.Set("True-Client-IP", "1.2.3.4")
	if got := (&Server{trustedProxies: parseTrustedProxyNetworks([]string{"192.0.2.0/24"})}).requestClientLocation(r).IP; got != "198.51.100.3" {
		t.Fatal(got)
	}
}
