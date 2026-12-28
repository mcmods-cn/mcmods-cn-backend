package antiabuse

import "strings"

func initialSignals(profile accountProfile, settings Settings, input Evaluation, trust string) (int, []string) {
	score := profile.RiskScore / 10
	rules := make([]string, 0, 8)
	if trust == "new" {
		score += 15
		rules = append(rules, "new_account")
	}
	if !profile.EmailVerified {
		score += 8
		rules = append(rules, "email_unverified")
	}
	if trust == "high_risk" || trust == "restricted" {
		score += 30
		rules = append(rules, "account_risk_state")
	}
	if settings.EmergencyMode && trust != "trusted" {
		score += 25
		rules = append(rules, "emergency_mode")
	}
	if strings.TrimSpace(input.Honeypot) != "" {
		score += 80
		rules = append(rules, "honeypot_filled")
	}
	if suspiciousUserAgent(input.UserAgent) {
		score += 12
		rules = append(rules, "suspicious_client")
	}
	if input.CrawlerClass != "" && input.CrawlerClass != HumanCrawler {
		score += 35
		rules = append(rules, "automated_write_client")
	}

	return score, rules
}

func resolveDecision(profile accountProfile, settings Settings, input Evaluation, score int, rules []string, challengePassed, challengeUnavailable bool) Decision {
	if profile.ChallengeRequiredUntil.After(input.Now) && !challengePassed {
		score = max(score, settings.ChallengeThreshold)
		rules = append(rules, "challenge_required_state")
	}
	if profile.ReviewRequiredUntil.After(input.Now) {
		score = max(score, settings.ModerationThreshold)
		rules = append(rules, "moderation_required_state")
	}
	if profile.RestrictionChallengeEnd.After(input.Now) && !challengePassed {
		score = max(score, settings.ChallengeThreshold)
		rules = append(rules, "administrator_challenge_required")
	}
	if profile.RestrictionModerationEnd.After(input.Now) {
		score = max(score, settings.ModerationThreshold)
		rules = append(rules, "administrator_moderation_required")
	}

	decision := mapDecision(score, rules, settings)
	if challengePassed && decision.Outcome == Allow {
		decision.Outcome, decision.Code = AllowWithLog, "challenge_passed"
	}
	if challengeUnavailable && decision.Outcome != TempBlock && decision.Outcome != Deny && decision.Outcome != AccountReview {
		decision = Decision{Outcome: Moderation, Code: "moderation_required", Message: "验证服务暂时不可用，提交已进入审核", RiskScore: score, Rules: compactStrings(rules), Moderation: true}
	}
	if input.Administrator && decision.Outcome != Deny && decision.Outcome != TempBlock && decision.Outcome != AccountReview {
		decision.Outcome = AllowWithLog
		decision.Code = "administrator_allowed"
		decision.Message = "request allowed"
		decision.Moderation = false
	}
	return decision
}
