package antiabuse

import (
	"io"
	"mcmods-cn-backend/internal/config"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestF03RiskOutagePrecedence(t *testing.T) {
	cfg := DefaultSettings()
	for _, tc := range []struct {
		score   int
		outcome Outcome
	}{{0, Moderation}, {cfg.ChallengeThreshold, Moderation}, {cfg.TempBlockThreshold, TempBlock}, {cfg.DenyThreshold, Deny}} {
		if got := resolveDecision(accountProfile{}, cfg, Evaluation{}, tc.score, nil, false, true); got.Outcome != tc.outcome {
			t.Fatalf("risk %d: %v", tc.score, got)
		}
	}
}
func TestF03CompactRecorder(t *testing.T) {
	huge := strings.Repeat("A", 1<<20)
	e := Evaluation{UserAgent: huge, DeviceID: huge, FormToken: huge, SessionID: huge, IdempotencyKey: huge, Action: "message.send", Content: "text"}
	d := Decision{Message: huge, Rules: []string{huge}, Challenge: &ChallengeInfo{}}
	prepareRecord(&e, &d)
	if e.UserAgent != "" || e.FormToken != "" || e.IdempotencyKey != "" || len(e.DeviceID) > 512 || len(e.SessionID) > 256 || d.Challenge != nil || len(d.Rules[0]) > 96 || d.fingerprint.exact == "" {
		t.Fatal("unbounded or missing enforcement data")
	}
}
func TestF03ScopedTurnstile(t *testing.T) {
	for _, body := range []string{`{"success":true,"hostname":"other","action":"write"}`, `{"success":true,"hostname":"site","action":"wrong"}`, `{"success":true,"hostname":"site","action":"write"}` + strings.Repeat(" ", 33000)} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, body) }))
		s := Service{cfg: config.AntiAbuseConfig{TurnstileHostname: "site", TurnstileAction: "write", TurnstileSecretKey: "fixture", TurnstileVerifyURL: srv.URL}}
		ok, e := s.verifyTurnstile(t.Context(), "proof", "")
		srv.Close()
		if ok || (e != nil) != (len(body) > 32768) {
			t.Fatal("wrong scope or outage classification", ok, e)
		}
	}
}
