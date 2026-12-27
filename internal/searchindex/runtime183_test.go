package searchindex

import (
	"encoding/json"
	"mcmods-cn-backend/internal/config"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestF03SchemaMarkerAndAmbiguousDelete(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			http.Error(w, "private-provider-marker", 404)
			return
		}
		if strings.Contains(r.URL.Path, "documents") {
			_, _ = w.Write([]byte(`{"internal_id":-3}`))
			return
		}
		name := strings.TrimPrefix(r.URL.Path, "/collections/")
		_ = json.NewEncoder(w).Encode(CollectionSchema{Name: name, Fields: []Field{{Name: "extra", Type: "string", Optional: name == "optional"}}})
	}))
	defer srv.Close()
	c := New(config.TypesenseConfig{Enabled: true, URL: srv.URL, APIKey: "test"})
	for _, name := range []string{"optional", "required"} {
		ok, e := c.matchesSchema(t.Context(), name, CollectionSchema{})
		if e != nil || ok != (name == "optional") {
			t.Fatal(name, e, ok)
		}
	}
	if ok, _ := c.checkMarker(t.Context(), "collection", -4); ok {
		t.Fatal("older projection accepted")
	}
	if e := c.DeleteDocument(t.Context(), "lost", "id"); !isStatus(e, 404) || strings.Contains(e.Error(), "private-provider-marker") {
		t.Fatal("unsafe missing collection handling")
	}
}
