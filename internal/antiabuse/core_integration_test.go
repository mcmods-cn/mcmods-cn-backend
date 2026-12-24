package antiabuse

import (
	"context"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"mcmods-cn-backend/internal/config"
	"mcmods-cn-backend/internal/database"
	"mcmods-cn-backend/internal/querycache"
)

func TestReplicaPolicyAndTokenFailuresIntegration(t *testing.T) {
	if os.Getenv("MCMODS_RUN_DB_INTEGRATION") != "1" {
		t.Skip("requires provisioned test schema")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	f, err := database.NewIsolatedTestSchema(ctx, config.Load().DB.ConnString(), 4)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := f.Close(context.Background()); err != nil {
			t.Error(err)
		}
	}()
	cfg, _ := rotationConfigs()
	cfg.Enabled = true
	create := func() *Service {
		cache := querycache.New(config.RedisConfig{})
		t.Cleanup(func() {
			if err := cache.Close(); err != nil {
				t.Error(err)
			}
		})
		return New(ctx, cfg, f.Pool, cache)
	}
	a, b := create(), create()
	defer a.Close(ctx)
	defer b.Close(ctx)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := f.Pool.Exec(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	in := Evaluation{Action: "comment.create", ObjectKey: "test", IP: "192.0.2.1", SessionID: "session", Now: time.Now()}
	if err = f.Pool.QueryRow(ctx, `insert into users(username,email,password_hash,email_verified) values('policy','policy@example.test','test',true) returning id`).Scan(&in.UserID); err != nil {
		t.Fatal(err)
	}
	settings, err := b.Settings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	settings.TemporaryBlockMinutes++
	if _, err = a.SaveSettings(ctx, settings, in.UserID, false); err != nil {
		t.Fatal(err)
	}
	if got, e := b.Settings(ctx); e != nil || got.TemporaryBlockMinutes != settings.TemporaryBlockMinutes {
		t.Fatalf("stale settings %v %v", got.TemporaryBlockMinutes, e)
	}
	initial, err := b.botRules(ctx)
	if err != nil {
		t.Fatal(err)
	}
	exec(`insert into anti_abuse_bot_rules(kind,label,matcher) values('ip_allow','test','192.0.2.1')`)
	if got, e := b.botRules(ctx); e != nil || len(got) != len(initial)+1 {
		t.Fatalf("stale rules %v %v", got, e)
	}
	exec(`delete from anti_abuse_bot_rules where label='test'`)
	if got, e := b.botRules(ctx); e != nil || len(got) != len(initial) {
		t.Fatal("revoked rule remained cached", e)
	}

	form, err := a.IssueFormToken(ctx, in.UserID, in.SessionID, in.IP, in.Action, in.ObjectKey)
	if err != nil {
		t.Fatal(err)
	}
	ip := a.privateHash("ip", in.IP)
	challenge, err := a.createChallenge(ctx, in, a.privateHash("session", in.SessionID), ip)
	if err != nil {
		t.Fatal(err)
	}
	exec(`create function refuse_token() returns trigger language plpgsql as $$begin raise exception 'storage offline';end$$;
 create trigger refuse_token before update on anti_abuse_challenges for each row execute function refuse_token()`)
	in.FormToken = form.Token
	if decision, e := a.Evaluate(ctx, in); e == nil || !strings.Contains(e.Error(), "storage") || decision.RiskScore != 0 {
		t.Fatalf("form failure %v %v", decision, e)
	}
	in.FormToken = ""
	in.ChallengeProof = challenge.ID + ":" + solveProofPrompt(t, challenge.Prompt)
	if decision, e := a.Evaluate(ctx, in); e == nil || !strings.Contains(e.Error(), "storage") || decision.RiskScore != 0 {
		t.Fatalf("proof failure %v %v", decision, e)
	}
	exec(`drop trigger refuse_token on anti_abuse_challenges`)
	in.FormToken = form.Token
	if _, ok, e := a.consumeFormToken(ctx, in, a.privateHash("session", in.SessionID), ip); !ok || e != nil {
		t.Fatalf("form unavailable after rollback: %v", e)
	}
	if _, ok, e := a.consumeFormToken(ctx, in, a.privateHash("session", in.SessionID), ip); ok || e != nil {
		t.Fatalf("form replay classification: %v", e)
	}
	in.FormToken = ""
	if ok, _, e := a.verifyChallenge(ctx, in, a.privateHash("session", in.SessionID), ip); !ok || e != nil {
		t.Fatalf("storage rollback %v %v", ok, e)
	}
	in.ChallengeProof = ""
	exec(`insert into anti_abuse_user_states(user_id,risk_score) values($1,13)`, in.UserID)
	for _, key := range []string{"one", "two", "two"} {
		if e := a.applyAutomaticRestriction(ctx, in, Decision{RiskScore: 98, restrictionSource: key}); e != nil {
			t.Fatal(e)
		}
	}
	check := func(action string, active bool) {
		t.Helper()
		p, e := b.account(ctx, in.UserID, nil, nil, action)
		if e != nil || p.RiskScore != 13 || p.TrustLevel != "normal" || (p.RestrictionMode == "cooldown") != active {
			t.Fatalf("unexpected persisted penalty %+v %v", p, e)
		}
	}
	check(in.Action, true)
	check("mod.submit", false)
	exec(`update anti_abuse_restrictions set lifted_at=now() where decision_source='one'`)
	check(in.Action, true)
	exec(`update anti_abuse_restrictions set starts_at=now()-interval '2 hours',ends_at=now()-interval '1 hour' where decision_source='two'`)
	check(in.Action, false)
	exec(`update anti_abuse_user_states set trust_level='high_risk' where user_id=$1`, in.UserID)
	if p, e := b.account(ctx, in.UserID, nil, nil, in.Action); e != nil || classifyTrust(p, settings, in.Now) != "high_risk" || restrictionApplies(p, in.Now) {
		t.Fatalf("lost manual label or retained cooldown: %+v %v", p, e)
	}
	// A hard quota read is mandatory. Auxiliary fingerprints may degrade,
	// but the decision and operational metric must expose the failed signal.
	probe := in
	probe.Action = "review.submit"
	exec(`alter table change_requests rename to unavailable_reviews`)
	if decision, e := a.Evaluate(ctx, probe); e == nil || !strings.Contains(e.Error(), "review quota") || decision.RiskScore != 0 {
		t.Fatalf("missing quota accepted: %+v %v", decision, e)
	}
	exec(`alter table unavailable_reviews rename to change_requests`)
	probe.Action, probe.IdempotencyKey, probe.Content = "write.generic", "different", "fingerprint check"
	before := a.AsyncMetrics().SignalFailures
	exec(`alter table anti_abuse_content_fingerprints rename to unavailable_fingerprints`)
	if decision, e := a.Evaluate(ctx, probe); e != nil || !slices.Contains(decision.Rules, "fingerprint_degraded") || a.AsyncMetrics().SignalFailures != before+1 {
		t.Fatalf("silent auxiliary lookup failure: %+v %v", decision, e)
	}
	exec(`alter table unavailable_fingerprints rename to anti_abuse_content_fingerprints`)
	exec(`insert into anti_abuse_content_fingerprints(user_id,action,exact_hash,simhash,ip_hash) values($1,$2,'exact',0,$3),(null,$2,'exact',0,$3)`, in.UserID, in.Action, ip)
	in.IdempotencyKey = "key"
	if score, _, hard, e := a.duplicateRisk(ctx, in, "", ip, settings, derivedContent{exact: "exact"}); e != nil || !hard || score != 100 {
		t.Fatal(score, hard, e)
	}
	exec(`insert into anti_abuse_content_fingerprints(user_id,action,exact_hash,simhash,ip_hash) values($1,$2,'exact',0,$3)`, in.UserID, in.Action, ip)
	if score, _, hard, e := a.duplicateRisk(ctx, in, "", ip, settings, derivedContent{exact: "exact"}); e != nil || !hard || score != 100 {
		t.Fatal(score, hard, e)
	}
	tx, err := f.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err = tx.Exec(ctx, `insert into anti_abuse_content_fingerprints(action,exact_hash,simhash,ip_hash,object_key)
		select 'comment.create',i::text,i,'ip-'||i,'object-'||i from generate_series(1,30000) i;
		analyze anti_abuse_content_fingerprints; set local plan_cache_mode=force_generic_plan;
		prepare fingerprint_probe(text,int,bigint,text[],text) as `+fingerprintCandidatesSQL); err != nil {
		t.Fatal(err)
	}
	var plan string
	if err = tx.QueryRow(ctx, `explain(analyze,format json) execute fingerprint_probe('comment.create',24,123456,array['ip-977'],'object-398')`).Scan(&plan); err != nil ||
		!strings.Contains(plan, "fingerprint_ip_action") || !strings.Contains(plan, "idx_anti_abuse_fingerprint_object") || strings.Contains(plan, "Seq Scan") {
		t.Fatal(plan, err)
	}
}
