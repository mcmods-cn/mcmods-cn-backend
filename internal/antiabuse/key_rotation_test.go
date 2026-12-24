package antiabuse

import (
	"context"
	"os"
	"testing"
	"time"

	"mcmods-cn-backend/internal/config"
	"mcmods-cn-backend/internal/database"
	"mcmods-cn-backend/internal/querycache"
)

func rotationConfigs() (config.AntiAbuseConfig, config.AntiAbuseConfig) {
	old := config.AntiAbuseConfig{
		HMACSecret:        "old-challenge-secret-for-owned-test-only",
		IPHashSecret:      "old-fingerprint-secret-for-owned-test-only",
		ChallengeProvider: "proof", FormTokenTTL: time.Minute, ChallengeTTL: time.Minute,
	}
	next := old
	next.HMACSecretPrevious, next.IPHashSecretPrevious = old.HMACSecret, old.IPHashSecret
	next.HMACSecret, next.IPHashSecret = "new-challenge-secret-for-owned-test-only", "new-fingerprint-secret-for-owned-test-only"
	return old, next
}

func TestAntiAbuseKeyRotation(t *testing.T) {
	before, during := rotationConfigs()
	old, next := &Service{cfg: before}, &Service{cfg: during}
	oldProof := old.challengeAnswerHash("nonce", "7")
	newProof := next.challengeAnswerHash("nonce", "7")
	if oldProof == newProof || old.matchesChallengeAnswer("nonce", "7", newProof) || !next.matchesChallengeAnswer("nonce", "7", oldProof) ||
		next.matchesChallengeAnswer("nonce", "8", oldProof) || next.matchesChallengeAnswer("another", "7", oldProof) {
		t.Fatal("overlap did not preserve proof verification and single-key issuance")
	}
	next.cfg.HMACSecretPrevious = ""
	if next.matchesChallengeAnswer("nonce", "7", oldProof) || next.matchesChallengeAnswer("nonce", "7", challengeMAC("", "nonce", "7")) {
		t.Fatal("retired or absent key could still verify a proof")
	}
}

func TestAntiAbuseKeyRotationIntegration(t *testing.T) {
	if os.Getenv("MCMODS_RUN_DB_INTEGRATION") != "1" {
		t.Skip("requires an owned PostgreSQL schema")
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	f, err := database.NewIsolatedTestSchema(ctx, config.Load().DB.ConnString(), 2)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := f.Close(context.Background()); err != nil {
			t.Error(err)
		}
	}()
	cache := querycache.New(config.RedisConfig{})
	defer cache.Close()
	before, during := rotationConfigs()
	old, next := New(ctx, before, f.Pool, cache), New(ctx, during, f.Pool, cache)
	defer old.Close(ctx)
	defer next.Close(ctx)
	input := Evaluation{SessionID: "rotate-session", IP: "192.0.2.1", DeviceID: "device", Action: "comment.create", ObjectKey: "rotation", Now: time.Now()}
	if err := f.Pool.QueryRow(ctx, `insert into users(username,email,password_hash,email_verified)
		values('rotate','rotate@example.test','test',true) returning id`).Scan(&input.UserID); err != nil {
		t.Fatal(err)
	}
	form, err := old.IssueFormToken(ctx, input.UserID, input.SessionID, input.IP, input.Action, input.ObjectKey)
	if err != nil {
		t.Fatal(err)
	}
	input.FormToken = form.Token
	previousIP := old.privateHash("ip", input.IP)
	challenge, err := old.createChallenge(ctx, input, old.privateHash("session", input.SessionID), previousIP)
	if err != nil {
		t.Fatal(err)
	}
	input.ChallengeProof = challenge.ID + ":" + solveProofPrompt(t, challenge.Prompt)
	tryBoth := func(in Evaluation, want bool) {
		t.Helper()
		session, ip := next.privateHash("session", in.SessionID), next.privateHash("ip", in.IP)
		if _, ok, storageErr := next.consumeFormToken(ctx, in, session, ip); storageErr != nil || ok != want {
			t.Fatalf("bound single-use form accepted=%v want=%v", ok, want)
		}
		if ok, available, storageErr := next.verifyChallenge(ctx, in, session, ip); storageErr != nil || ok != want || !available {
			t.Fatalf("bound single-use challenge accepted=%v available=%v want=%v", ok, available, want)
		}
	}
	wrong := input
	wrong.SessionID = "other"
	tryBoth(wrong, false)
	wrong = input
	wrong.IP = "192.0.2.2"
	tryBoth(wrong, false)
	tryBoth(input, true)
	tryBoth(input, false)
	if _, err := f.Pool.Exec(ctx, `insert into anti_abuse_restrictions(ip_hash,mode,source,reason)
		values($1,'read_only','security_import','old key restriction')`, previousIP); err != nil {
		t.Fatal(err)
	}
	next.cfg.Enabled = true
	decision, err := next.Evaluate(ctx, input)
	if err != nil || decision.Code != "action_restricted" {
		t.Fatalf("failed to match previous IP restriction: %s %v", decision.Code, err)
	}
	newForm, err := next.IssueFormToken(ctx, input.UserID, input.SessionID, input.IP, input.Action, input.ObjectKey)
	if err != nil {
		t.Fatal(err)
	}
	input.FormToken = newForm.Token
	if _, ok, storageErr := old.consumeFormToken(ctx, input, old.privateHash("session", input.SessionID), previousIP); storageErr != nil || ok {
		t.Fatal("form persisted with previous hashes")
	}
	if _, ok, storageErr := next.consumeFormToken(ctx, input, next.privateHash("session", input.SessionID), next.privateHash("ip", input.IP)); storageErr != nil || !ok {
		t.Fatal("new form failed")
	}
}
