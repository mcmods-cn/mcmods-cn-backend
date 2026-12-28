package httpapi

import (
	"golang.org/x/sync/semaphore"
	"testing"
)

func TestF03ExclusiveLegacyBudget(t *testing.T) {
	old, slots := credentialLimit, credentialSlots
	credentialLimit = 1
	credentialSlots = semaphore.NewWeighted(1)
	defer func() { credentialLimit, credentialSlots = old, slots }()
	release, ok := reserveCredential(t.Context(), "argon2id$v=19$m=131072,t=2,p=4$salt$digest")
	if !ok {
		t.Fatal("legacy request cannot acquire empty pool")
	}
	if credentialSlots.TryAcquire(1) {
		t.Fatal("legacy request did not take exclusive budget")
	}
	release()

}
func TestF03ServerFilterUsesSQL(t *testing.T) {
	r := serverCatalogPageRequest{Sort: catalogSortHeat}
	if r.requiresSQL() {
		t.Fatal("unfiltered page not indexable")
	}
	r.ModFilters = []string{"mod65"}
	if !r.requiresSQL() {
		t.Fatal("incomplete membership used")
	}
	r.ModFilters = nil
	r.Cursor = &serverCatalogPageCursor{Mode: serverCatalogCursorSQL}
	if !r.requiresSQL() {
		t.Fatal("cursor mode changed")
	}
}
