package observability

import (
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestScrapeWithholdsFailedAndFormerLeaderSnapshots(t *testing.T) {
	m := &Metrics{Local: func() Values { return Values{"cache_hits_total": 2} }}
	m.Begin()(503)
	m.leader.Store(true)
	m.store(Values{"outbox_pending": 7}, nil)
	for _, ok := range []string{"1", "0", "0"} {
		w := httptest.NewRecorder()
		m.ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
		if strings.Contains(w.Body.String(), "mcmods_global_outbox_pending 7") != (ok == "1") || strings.Contains(w.Body.String(), "mcmods_snapshot_last_success_seconds 0") {
			t.Fatal(w.Body.String())
		}
		for _, want := range []string{"mcmods_cache_hits_total 2", "mcmods_snapshot_up " + ok, "mcmods_http_duration_seconds_count 1"} {
			if !strings.Contains(w.Body.String(), want) {
				t.Fatalf("%s missing in %s", want, w.Body.String())
			}
		}
		if ok == "1" {
			m.store(nil, errors.New("database down"))
		} else {
			m.store(Values{"outbox_pending": 7}, nil)
			m.leader.Store(false)
		}
	}
	w := httptest.NewRecorder()
	m.ServeHTTP(w, httptest.NewRequest("GET", "/other", nil))
	if w.Code != 404 {
		t.Fatal(w)
	}
}
