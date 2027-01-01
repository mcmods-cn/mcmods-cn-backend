package antiabuse

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"mcmods-cn-backend/internal/config"
	"mcmods-cn-backend/internal/querycache"
)

const settingsKey = "anti_abuse.config"

const (
	botRulesCacheKey                 = "anti-abuse:bot-rules:v2"
	settingsCacheKey                 = "anti-abuse:settings"
	successQueueCapacity             = 1024
	successWorkerCount               = 2
	maximumQueuedSuccessContentBytes = 20_000
	asyncRecordTimeout               = 2 * time.Second
	asyncShutdownDrainTimeout        = 3 * time.Second
)

type Service struct {
	botMu             sync.Mutex
	botVersion        string
	prepared          []botRule
	cfg               config.AntiAbuseConfig
	db                *pgxpool.Pool
	cache             *querycache.Cache
	resolver          DNSResolver
	now               func() time.Time
	events            chan queuedRiskEvent
	successes         chan queuedSuccessRecord
	workerCtx         context.Context
	cancelWorkers     context.CancelFunc
	persistenceCtx    context.Context
	cancelPersistence context.CancelFunc
	shutdownOnce      sync.Once
	shutdownCtx       context.Context
	cancelShutdown    context.CancelFunc
	workerGroup       sync.WaitGroup
	closeOnce         sync.Once
	stopping          atomic.Bool
	successQueued     atomic.Uint64
	successProcessed  atomic.Uint64
	successDropped    atomic.Uint64
	successFailed     atomic.Uint64
	riskDropped       atomic.Uint64
	riskEventFailed   atomic.Uint64
	riskDailyFailed   atomic.Uint64
	restrictionFailed atomic.Uint64
	botRuleLoadFailed atomic.Uint64
	signalFailures    atomic.Uint64
}

type queuedSuccessRecord struct {
	input    Evaluation
	decision Decision
}

type AsyncRecorderMetrics struct {
	SignalFailures       uint64 `json:"signalFailures"`
	SuccessQueued        uint64 `json:"successQueued"`
	SuccessProcessed     uint64 `json:"successProcessed"`
	SuccessDropped       uint64 `json:"successDropped"`
	SuccessFailed        uint64 `json:"successFailed"`
	SuccessQueueDepth    int    `json:"successQueueDepth"`
	SuccessQueueCapacity int    `json:"successQueueCapacity"`
	RiskDropped          uint64 `json:"riskDropped"`
	RiskEventFailed      uint64 `json:"riskEventFailed"`
	RiskDailyFailed      uint64 `json:"riskDailyFailed"`
	RestrictionFailed    uint64 `json:"restrictionFailed"`
	BotRuleLoadFailed    uint64 `json:"botRuleLoadFailed"`
	RiskQueueDepth       int    `json:"riskQueueDepth"`
	RiskQueueCapacity    int    `json:"riskQueueCapacity"`
}

type queuedRiskEvent struct {
	input         Evaluation
	decision      Decision
	crawler       CrawlerClass
	aggregateOnly bool
}

type riskAggregate struct {
	date, action, outcome, crawler string
	count                          int64
}

type DNSResolver interface {
	LookupAddr(context.Context, string) ([]string, error)
	LookupHost(context.Context, string) ([]string, error)
}

type netResolver struct{ value *net.Resolver }

func (r netResolver) LookupAddr(ctx context.Context, value string) ([]string, error) {
	return r.value.LookupAddr(ctx, value)
}

func (r netResolver) LookupHost(ctx context.Context, value string) ([]string, error) {
	return r.value.LookupHost(ctx, value)
}

func New(ctx context.Context, cfg config.AntiAbuseConfig, db *pgxpool.Pool, cache *querycache.Cache) *Service {
	if ctx == nil {
		ctx = context.Background()
	}
	workerCtx, cancelWorkers := context.WithCancel(ctx)
	// Accepted persistence keeps the original values and its existing per-write
	// bound. Normal worker cancellation starts one shared shutdown grace instead
	// of immediately canceling a record already removed from either queue.
	persistenceCtx, cancelPersistence := context.WithCancel(context.WithoutCancel(workerCtx))
	service := &Service{
		cfg: cfg, db: db, cache: cache, resolver: netResolver{net.DefaultResolver}, now: time.Now,
		events: make(chan queuedRiskEvent, 2048), successes: make(chan queuedSuccessRecord, successQueueCapacity),
		workerCtx: workerCtx, cancelWorkers: cancelWorkers,
		persistenceCtx: persistenceCtx, cancelPersistence: cancelPersistence,
	}
	context.AfterFunc(workerCtx, func() { service.beginShutdown() })
	if cfg.Enabled && db != nil {
		service.workerGroup.Add(1 + successWorkerCount)
		go service.writeRiskEvents(workerCtx)
		for index := 0; index < successWorkerCount; index++ {
			go service.writeSuccessRecords(workerCtx)
		}
	}
	return service
}

func (s *Service) Enabled() bool { return s != nil && s.cfg.Enabled }

type accountProfile struct {
	CreatedAt                time.Time
	EmailVerified            bool
	Status                   string
	Level                    int
	TrustLevel               string
	RiskScore                int
	ManuallyTrusted          bool
	ChallengeRequiredUntil   time.Time
	ReviewRequiredUntil      time.Time
	RestrictedUntil          time.Time
	RestrictionMode          string
	RestrictionEnd           time.Time
	RestrictionChallengeEnd  time.Time
	RestrictionModerationEnd time.Time
}

func (s *Service) Evaluate(ctx context.Context, input Evaluation) (result Decision, resultErr error) {
	decision := Decision{Outcome: Allow, Code: "allowed", Message: "request allowed"}
	if !s.Enabled() || input.Action == "" {
		return decision, nil
	}
	if input.Now.IsZero() {
		input.Now = s.now()
	}
	settings, err := s.Settings(ctx)
	if err != nil {
		return Decision{}, err
	}
	if !settings.Enabled {
		return decision, nil
	}
	ip := s.quotaKey("ip", input.IP)
	device := s.quotaKey("device", input.DeviceID)
	session := s.quotaKey("session", input.SessionID)
	ipHash, sessionHash := ip.Current, session.Current
	profile, profileErr := s.account(ctx, input.UserID, []string{ip.Current, ip.Previous},
		[]string{device.Current, device.Previous}, input.Action)
	if profileErr != nil {
		return decision, profileErr
	}
	trust := classifyTrust(profile, settings, input.Now)
	if profile.Status != "" && profile.Status != "active" {
		decision = Decision{Outcome: Deny, Code: "account_unavailable", Message: "当前账户暂时无法执行该操作", RiskScore: 100, Rules: []string{"account_status"}}
		return decision, nil
	}
	if input.CrawlerClass == VerifiedSearchEngine || input.CrawlerClass == AllowedBot || input.CrawlerClass == MonitoringBot || input.CrawlerClass == BlockedBot {
		return Decision{Outcome: Deny, Code: "crawler_write_forbidden", Message: "只读机器人不能执行写操作", RiskScore: 100, Rules: []string{"crawler_write_forbidden"}}, nil
	}
	if restrictionApplies(profile, input.Now) {
		outcome := TempBlock
		if profile.RestrictionMode == "permanent_ban" {
			outcome = Deny
		}
		decision = Decision{Outcome: outcome, Code: "action_restricted", Message: "当前账户暂时无法执行该操作", RiskScore: max(profile.RiskScore, 80), Rules: []string{"active_restriction"}, RetryAfter: profile.RestrictionEnd.Sub(input.Now)}
		return decision, nil
	}

	score, rules := initialSignals(profile, settings, input, trust)
	invalidForm := false
	if input.FormToken != "" {
		age, valid, storageErr := s.consumeFormToken(ctx, input, sessionHash, ipHash)
		if storageErr != nil {
			return Decision{}, fmt.Errorf("%w: %w", ErrFormTokenUnavailable, storageErr)
		}
		if !valid {
			invalidForm = true
			score += 50
			rules = append(rules, "invalid_form_token")
		} else if age < s.cfg.FormMinimumAge {
			score += 18
			rules = append(rules, "form_submitted_too_fast")
		}
	} else if contentAction(input.Action) && trust == "new" {
		score += 12
		rules = append(rules, "missing_form_token")
	}

	challengePassed := false
	challengeUnavailable := false
	if input.ChallengeProof != "" && !invalidForm {
		var available bool
		challengePassed, available, err = s.verifyChallenge(ctx, input, sessionHash, ipHash)
		if err != nil {
			return Decision{}, fmt.Errorf("challenge storage: %w", err)
		}
		if challengePassed {
			score = max(0, score-60)
			rules = append(rules, "challenge_passed")
		} else if available {
			score += 30
			rules = append(rules, "challenge_failed")
		} else {
			challengeUnavailable = true
			score = max(score, settings.ModerationThreshold)
			rules = append(rules, "challenge_provider_unavailable")
		}
	}

	policy := policyFor(settings, input.Action, trust, input.RateLimitPercent)
	if challengePassed && trust == "new" {
		// A single-use proof completes a request that already consumed a
		// slot. If trust scaling reduced a short window to one request,
		// allow the answer within the original configured request limit.
		base := policyFor(settings, input.Action, "normal", input.RateLimitPercent)
		if policy.BurstLimit == 1 && base.BurstLimit > 1 {
			policy.BurstLimit = 2
		}
		if policy.ObjectLimit == 1 && base.ObjectLimit > 1 {
			policy.ObjectLimit = 2
		}
	}
	{
		limit, limitRule := s.applyLimits(ctx, input, policy, ip, device, session)
		if limit.Unavailable {
			// Infrastructure failures must not count as a user's abuse event.
			return Decision{}, &querycache.RateLimitError{Result: limit}
		}
		if !limit.Allowed {
			decision = Decision{Outcome: Delay, Code: "rate_limited", Message: "请求过于频繁，请稍后重试", RiskScore: max(score, 45), Rules: append(rules, limitRule), RetryAfter: limit.RetryAfter}
			return decision, nil
		}
	}
	if policy.PendingLimit > 0 && strings.Contains(input.Action, "submit") {
		pending, pendingErr := s.pendingReviewCount(ctx, input.UserID)
		if pendingErr != nil {
			return Decision{}, fmt.Errorf("review quota: %w", pendingErr)
		}
		if pending >= policy.PendingLimit {
			decision = Decision{Outcome: Delay, Code: "pending_review_limit", Message: "当前待审核内容过多，请等待已有内容完成审核", RiskScore: max(score, 55), Rules: append(rules, "pending_review_quota"), RetryAfter: time.Hour}
			return decision, nil
		}
	}

	// A presented token is single-use. Treat expired, replayed and mismatched
	// credentials identically to avoid a token-validity oracle. Keep account,
	// rate and severe risk decisions authoritative. Do not claim content or
	// consume a human challenge for a request requiring new credentials.
	if invalidForm {
		rejected := resolveDecision(profile, settings, input, score, rules, false, false)
		if rejected.Outcome != Deny && rejected.Outcome != TempBlock && rejected.Outcome != AccountReview {
			return Decision{Outcome: Deny, Code: "FORM_TOKEN_INVALID", Message: "表单凭据失效，请刷新凭据后重试", RiskScore: score, Rules: rules}, nil
		}
		if rejected.Outcome == TempBlock || rejected.Outcome == AccountReview {
			rejected.restrictionSource, err = randomToken(24)
		}
		return rejected, err
	}
	normalized := NormalizeContent(duplicateFingerprintContent(input))
	fingerprint := deriveContent(input, normalized)
	defer func() { result.fingerprint = fingerprint }()
	var claim ContentReservation
	if !input.VerifiedReplay && normalized != "" && len([]rune(normalized)) >= 3 {
		if input.ConditionalContent == nil {
			input.ConditionalContent = &claim
		}
		duplicateScore, duplicateRules, exactDuplicate, duplicateErr := s.duplicateRisk(ctx, input, normalized, ipHash, settings, fingerprint)
		var rejection *querycache.RateLimitError
		if errors.As(duplicateErr, &rejection) {
			return Decision{}, rejection
		}
		if duplicateErr != nil {
			s.signalFailures.Add(1)
			rules = append(rules, "fingerprint_degraded")
		} else {
			score += duplicateScore
			rules = append(rules, duplicateRules...)
			if exactDuplicate {
				decision = Decision{Outcome: Deny, Code: "duplicate_content", Message: "内容与近期提交重复，请勿重复发布", RiskScore: max(score, 100), Rules: rules}
				return decision, nil
			}
		}
	}
	decision = resolveDecision(profile, settings, input, score, rules, challengePassed, challengeUnavailable)
	if decision.Outcome == Challenge {
		if s.cfg.ChallengeProvider == "disabled" {
			decision = Decision{Outcome: Moderation, Code: "moderation_required", Message: "提交已进入人工审核", RiskScore: score, Rules: compactStrings(rules), Moderation: true}
		} else if challenge, challengeErr := s.createChallenge(ctx, input, sessionHash, ipHash); challengeErr == nil {
			decision.Challenge = &challenge
			// HTTP owns its supplied reservation. A direct caller has no
			// middleware to release the challenge's provisional claim.
			if input.ConditionalContent == &claim {
				release, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
				defer cancel()
				if err := claim.Release(release); err != nil {
					s.signalFailures.Add(1)
				}
			}
		} else {
			decision = Decision{Outcome: Moderation, Code: "moderation_required", Message: "验证服务暂时不可用，提交已进入审核", RiskScore: score, Rules: append(compactStrings(rules), "challenge_issue_failed"), Moderation: true}
		}
	}
	if decision.Outcome == TempBlock || decision.Outcome == AccountReview {
		decision.restrictionSource, err = randomToken(24)
		if err != nil {
			return Decision{}, err
		}
	}
	return decision, nil
}

func mapDecision(score int, rules []string, settings Settings) Decision {
	decision := Decision{Outcome: Allow, Code: "allowed", Message: "request allowed", RiskScore: score, Rules: compactStrings(rules)}
	switch {
	case score >= settings.DenyThreshold:
		decision.Outcome, decision.Code, decision.Message = Deny, "request_denied", "当前请求无法完成"
	case score >= settings.TempBlockThreshold:
		decision.Outcome, decision.Code, decision.Message = TempBlock, "temporarily_blocked", "当前操作已被临时限制，请稍后重试"
	case score >= settings.ChallengeThreshold:
		decision.Outcome, decision.Code, decision.Message = Challenge, "challenge_required", "请先完成人机验证"
	case score >= settings.ModerationThreshold:
		decision.Outcome, decision.Code, decision.Message, decision.Moderation = Moderation, "moderation_required", "提交已进入人工审核", true
	case score >= settings.LogThreshold:
		decision.Outcome, decision.Code = AllowWithLog, "allowed_with_monitoring"
	}
	return decision
}

func (s *Service) quotaKey(namespace, value string) querycache.QuotaKey {
	key := querycache.QuotaKey{Current: s.privateHash(namespace, value)}.WithBucket(namespace + "\x00" + strings.TrimSpace(strings.ToLower(value)))
	if previous := s.cfg.IPHashSecretPrevious; previous != "" {
		key.Previous = privateHashWithKey(previous, namespace, value)
	}
	return key
}

func (s *Service) applyLimits(ctx context.Context, input Evaluation, policy ActionPolicy, ip, device, session querycache.QuotaKey) (querycache.RateLimitResult, string) {
	limitNamespace := rateLimitNamespace(input)
	type dimension struct {
		name       string
		key        querycache.QuotaKey
		multiplier int
	}
	dimensions := []dimension{
		{"user", querycache.QuotaKey{Current: strconv.FormatInt(input.UserID, 10)}.WithBucket(strconv.FormatInt(input.UserID, 10)), 1},
		{"session", session, 1}, {"ip", ip, 4},
		{"subnet", s.quotaKey("subnet", subnetForIP(input.IP)), 8}, {"device", device, 2},
	}
	checks := []struct {
		label  string
		limit  int
		window time.Duration
	}{
		{"burst", policy.BurstLimit, time.Duration(policy.BurstSeconds) * time.Second},
		{"hour", policy.HourLimit, time.Hour}, {"day", policy.DayLimit, 24 * time.Hour},
	}
	var windows []querycache.RateWindow
	var rules []string
	for _, check := range checks {
		if check.limit <= 0 || check.window <= 0 {
			continue
		}
		for _, dim := range dimensions {
			if dim.key.Current == "" || dim.key.Current == "0" {
				continue
			}
			key := dim.key.WithPrefix("abuse:" + limitNamespace + ":" + check.label + ":" + dim.name + ":")
			limit := check.limit * dim.multiplier
			windows = append(windows, querycache.RateWindow{Key: key, Limit: limit, LocalLimit: limit, Window: check.window})
			rules = append(rules, "rate_"+check.label+"_"+dim.name)
		}
	}
	if policy.ObjectLimit > 0 && input.ObjectKey != "" {
		key := s.quotaKey("object", input.ObjectKey).WithPrefix("abuse:" + limitNamespace + ":object:" + strconv.FormatInt(input.UserID, 10) + ":")
		windows = append(windows, querycache.RateWindow{Key: key, Limit: policy.ObjectLimit, LocalLimit: policy.ObjectLimit, Window: time.Duration(policy.ObjectMinutes) * time.Minute})
		rules = append(rules, "rate_object_user")
	}
	for i, result := range s.cache.ConsumeRateWindows(ctx, windows) {
		if !result.Allowed {
			return result, rules[i]
		}
	}
	return querycache.RateLimitResult{Allowed: true}, ""
}

func rateLimitNamespace(input Evaluation) string {
	scope := strings.Map(func(character rune) rune {
		if character >= 'a' && character <= 'z' || character >= '0' && character <= '9' || character == '_' || character == '-' {
			return character
		}
		return -1
	}, strings.ToLower(strings.TrimSpace(input.RateScope)))
	if scope == "" {
		return input.Action
	}
	return input.Action + ":" + scope
}

func policyFor(settings Settings, action, trust string, rateLimitPercent int) ActionPolicy {
	policy, ok := settings.Policies[action]
	if !ok && action == "favorite.summary" {
		policy = DefaultSettings().Policies[action]
	} else if !ok {
		policy = settings.Policies["write.generic"]
	}
	factorNumerator, factorDenominator := 1, 1
	switch trust {
	case "new", "high_risk", "restricted":
		factorNumerator, factorDenominator = 1, 2
	}
	scale := func(value int) int {
		if value <= 0 {
			return 0
		}
		return max(1, value*factorNumerator/factorDenominator)
	}
	policy.BurstLimit, policy.HourLimit, policy.DayLimit = scale(policy.BurstLimit), scale(policy.HourLimit), scale(policy.DayLimit)
	policy.ObjectLimit, policy.PendingLimit = scale(policy.ObjectLimit), scale(policy.PendingLimit)
	rateLimitPercent = NormalizeRateLimitPercent(rateLimitPercent)
	scaleByPermission := func(value int) int {
		if value <= 0 {
			return 0
		}
		// Round up so increases remain meaningful for small burst/object limits.
		return max(1, (value*rateLimitPercent+99)/100)
	}
	policy.BurstLimit = scaleByPermission(policy.BurstLimit)
	policy.HourLimit = scaleByPermission(policy.HourLimit)
	policy.DayLimit = scaleByPermission(policy.DayLimit)
	policy.ObjectLimit = scaleByPermission(policy.ObjectLimit)
	return policy
}

const (
	DefaultRateLimitPercent = 100
	MinRateLimitPercent     = 25
	MaxRateLimitPercent     = 1000
)

// NormalizeRateLimitPercent bounds permission-controlled quotas. A missing
// permission must never disable or accidentally relax rate limiting.
func NormalizeRateLimitPercent(value int) int {
	if value == 0 {
		return DefaultRateLimitPercent
	}
	return min(MaxRateLimitPercent, max(MinRateLimitPercent, value))
}

const fingerprintCandidatesSQL = `select user_id,exact_hash,simhash from anti_abuse_content_fingerprints
		where action=$1 and created_at>now()-make_interval(hours=>$2::int)
		  and (user_id=$3 or (ip_hash<>'' and ip_hash=any($4::text[])) or ($5<>'' and object_key<>'' and object_key=$5))
		order by created_at desc,id desc limit 200`

func (s *Service) duplicateRisk(ctx context.Context, input Evaluation, normalized, ipHash string, settings Settings, fingerprint derivedContent) (int, []string, bool, error) {
	exact, simhash := fingerprint.exact, fingerprint.sim
	// Close the race in which two identical requests pass the database lookup
	// before either request commits its fingerprint. Redis makes this atomic
	// across instances; the bounded local cache is the single-instance fallback.
	if strings.TrimSpace(input.IdempotencyKey) == "" {
		key := s.quotaKey("content-claim", strconv.FormatInt(input.UserID, 10)+":"+input.Action+":"+exact).WithPrefix("anti-abuse:content-claim:")
		const window = 30 * time.Second
		lease, claimed, err := s.cache.ClaimThrottleLeaseWithKeys(ctx, key, window)
		if err != nil {
			return 0, nil, false, err
		}
		if reservation := input.ConditionalContent; reservation != nil {
			reservation.lease = lease
		}
		if !claimed {
			return 100, []string{"concurrent_exact_duplicate"}, true, nil
		}
	}
	if s.db == nil {
		return 0, nil, false, nil
	}
	rows, err := s.db.Query(ctx, fingerprintCandidatesSQL, input.Action, settings.DuplicateWindowHours, input.UserID,
		s.readHashes("ip", input.IP, ipHash), input.ObjectKey)
	if err != nil {
		return 0, nil, false, err
	}
	defer rows.Close()
	networkExact := false
	best := 0
	for rows.Next() {
		var userID *int64
		var storedHash string
		var storedSimhash int64
		if err = rows.Scan(&userID, &storedHash, &storedSimhash); err != nil {
			return 0, nil, false, err
		}
		if storedHash == exact {
			if userID != nil && *userID == input.UserID {
				return 100, []string{"exact_duplicate_user"}, true, nil
			}
			networkExact = true
			continue
		}
		similarity := Similarity(simhash, uint64(storedSimhash))
		best = max(best, similarity)
	}
	if err = rows.Err(); err != nil {
		return 0, nil, false, err
	}
	if networkExact {
		return 45, []string{"exact_duplicate_network_or_object"}, false, nil
	}
	if best >= settings.SimilarityThreshold && len([]rune(normalized)) >= 20 {
		return 35, []string{"near_duplicate_content"}, false, nil
	}
	return 0, nil, false, rows.Err()
}

func (s *Service) RecordDecision(ctx context.Context, input Evaluation, decision Decision, crawler CrawlerClass) error {
	if !s.Enabled() || decision.Outcome == Allow {
		return nil
	}
	var resultErr error
	if decision.restrictionSource != "" && (decision.Outcome == TempBlock || decision.Outcome == AccountReview) {
		if err := s.applyAutomaticRestriction(ctx, input, decision); err != nil {
			s.restrictionFailed.Add(1)
			resultErr = fmt.Errorf("persist automatic restriction: %w", err)
		}
	}
	// Rejected traffic must not hold an HTTP connection while a remote or busy
	// database persists security telemetry. The bounded queue applies memory
	// backpressure; restrictions above still take effect before the response.
	prepareRecord(&input, &decision)
	aggregateOnly := false
	if decision.Outcome != AccountReview {
		sampleKey := "anti-abuse:event-sample:" + s.privateHash("event-sample", strconv.FormatInt(input.UserID, 10)+":"+input.Action+":"+string(decision.Outcome)+":"+firstString(decision.Rules)+":"+input.IP)
		aggregateOnly = !s.cache.ClaimThrottle(context.Background(), sampleKey, time.Second)
	}
	select {
	case s.events <- queuedRiskEvent{input: input, decision: decision, crawler: crawler, aggregateOnly: aggregateOnly}:
	default:
		s.riskDropped.Add(1)
	}
	return resultErr
}

func (s *Service) EnqueueSuccess(input Evaluation, decision Decision) bool {
	if !s.Enabled() || s.successes == nil || s.stopping.Load() {
		return false
	}
	if s.workerCtx != nil {
		select {
		case <-s.workerCtx.Done():
			s.successDropped.Add(1)
			return false
		default:
		}
	}
	prepareRecord(&input, &decision)
	select {
	case s.successes <- queuedSuccessRecord{input: input, decision: decision}:
		s.successQueued.Add(1)
		return true
	default:
		s.successDropped.Add(1)
		return false
	}
}

func (s *Service) AsyncMetrics() AsyncRecorderMetrics {
	if s == nil {
		return AsyncRecorderMetrics{}
	}
	return AsyncRecorderMetrics{
		SignalFailures: s.signalFailures.Load(),
		SuccessQueued:  s.successQueued.Load(), SuccessProcessed: s.successProcessed.Load(),
		SuccessDropped: s.successDropped.Load(), SuccessFailed: s.successFailed.Load(),
		SuccessQueueDepth: len(s.successes), SuccessQueueCapacity: cap(s.successes),
		RiskDropped: s.riskDropped.Load(), RiskQueueDepth: len(s.events), RiskQueueCapacity: cap(s.events),
		RiskEventFailed: s.riskEventFailed.Load(), RiskDailyFailed: s.riskDailyFailed.Load(),
		RestrictionFailed: s.restrictionFailed.Load(), BotRuleLoadFailed: s.botRuleLoadFailed.Load(),
	}
}

// beginShutdown fixes one deadline for every worker, including writes already
// in flight. Neither entering a drain later nor another Close resets the grace.
func (s *Service) beginShutdown() context.Context {
	s.shutdownOnce.Do(func() {
		s.stopping.Store(true)
		s.shutdownCtx, s.cancelShutdown = context.WithTimeout(context.Background(), asyncShutdownDrainTimeout)
		if s.cancelPersistence != nil {
			context.AfterFunc(s.shutdownCtx, s.cancelPersistence)
		}
	})
	return s.shutdownCtx
}

func (s *Service) Close(ctx context.Context) error {
	if s == nil {
		return nil
	}
	s.closeOnce.Do(func() {
		s.beginShutdown()
		if s.cancelWorkers != nil {
			s.cancelWorkers()
		}
	})
	done := make(chan struct{})
	go func() {
		s.workerGroup.Wait()
		close(done)
	}()
	select {
	case <-done:
		// All accepted writes have finished or were accounted for. Cancel the
		// remaining shared timer/context without leaving a background grace.
		if s.cancelShutdown != nil {
			s.cancelShutdown()
		}
		if s.cancelPersistence != nil {
			s.cancelPersistence()
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Service) writeRiskEvents(ctx context.Context) {
	defer s.workerGroup.Done()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	aggregates := map[string]riskAggregate{}
	flush := func(writeCtx context.Context) {
		if failed := flushRiskAggregates(writeCtx, s.db, aggregates); failed > 0 {
			s.riskDailyFailed.Add(uint64(failed))
			log.Printf("persist anti-abuse daily aggregates: failed=%d retained=%d", failed, len(aggregates))
		}
	}
	handle := func(writeCtx context.Context, event queuedRiskEvent) {
		if !event.aggregateOnly {
			if _, err := s.insertEvent(writeCtx, event.input, event.decision, event.crawler); err != nil {
				s.riskEventFailed.Add(1)
				log.Printf("persist anti-abuse risk event action=%s outcome=%s: %v", event.input.Action, event.decision.Outcome, err)
			}
			return
		}
		date := s.now().UTC().Format("2006-01-02")
		key := date + "\x00" + event.input.Action + "\x00" + string(event.decision.Outcome) + "\x00" + string(event.crawler)
		value := aggregates[key]
		value.date, value.action, value.outcome, value.crawler = date, event.input.Action, string(event.decision.Outcome), string(event.crawler)
		value.count++
		aggregates[key] = value
	}
	discard := func() {
		s.discardRiskEvents()
		if dropped := discardRiskAggregates(aggregates); dropped > 0 {
			s.riskDropped.Add(dropped)
		}
	}
	drain := func(first *queuedRiskEvent) {
		drainCtx := s.beginShutdown()
		if first != nil {
			if drainCtx.Err() != nil {
				s.riskDropped.Add(1)
			} else {
				handle(drainCtx, *first)
			}
		}
		for {
			if drainCtx.Err() != nil {
				discard()
				return
			}
			select {
			case event := <-s.events:
				handle(drainCtx, event)
			case <-drainCtx.Done():
				discard()
				return
			default:
				flush(drainCtx)
				if dropped := discardRiskAggregates(aggregates); dropped > 0 {
					s.riskDropped.Add(dropped)
					log.Printf("discard anti-abuse daily aggregates after shutdown drain: events=%d", dropped)
				}
				return
			}
		}
	}
	for {
		// Once stopping is observed, ready queue/ticker cases must not win a
		// random select repeatedly or start a new normal persistence budget.
		if ctx.Err() != nil || s.stopping.Load() {
			drain(nil)
			return
		}
		select {
		case event := <-s.events:
			if ctx.Err() != nil || s.stopping.Load() {
				drain(&event)
				return
			}
			handle(s.persistenceCtx, event)
		case <-ticker.C:
			if ctx.Err() != nil || s.stopping.Load() {
				drain(nil)
				return
			}
			// Keep periodic aggregate failure/retention/retry semantics. A
			// canceled flush leaves its map for the shared bounded drain.
			flush(ctx)
		case <-ctx.Done():
			drain(nil)
			return
		}
	}
}

func (s *Service) discardRiskEvents() {
	var dropped uint64
	for {
		select {
		case <-s.events:
			dropped++
		default:
			s.riskDropped.Add(dropped)
			return
		}
	}
}

// ReserveFingerprint writes the enforcement fact before handing off to a writer.
// Ambiguous commits keep the fact. A known rejection can release only its own row.
// The asynchronous event queue has no authority over duplicate enforcement.
func (s *Service) ReserveFingerprint(ctx context.Context, in Evaluation, d *Decision) (func(context.Context) error, error) {
	if !s.Enabled() || in.VerifiedReplay || !contentAction(in.Action) || d.fingerprint.exact == "" {
		return nil, nil
	}
	var id int64
	err := s.db.QueryRow(ctx, `insert into anti_abuse_content_fingerprints(user_id,action,object_key,exact_hash,simhash,ip_hash)
 values($1,$2,$3,$4,$5,$6) returning id`, in.UserID, in.Action, ObjectKey(in.ObjectKey), d.fingerprint.exact, int64(d.fingerprint.sim), s.privateHash("ip", in.IP)).Scan(&id)
	if err != nil {
		return nil, err
	}
	d.fingerprint.exact = ""
	return func(ctx context.Context) error {
		_, err := s.db.Exec(ctx, `delete from anti_abuse_content_fingerprints where id=$1 and event_id is null`, id)
		return err
	}, nil
}
func (s *Service) RecordSuccess(ctx context.Context, input Evaluation, decision Decision) error {
	prepareRecord(&input, &decision)
	return s.recordSuccess(ctx, input, decision)
}

func (s *Service) recordSuccess(ctx context.Context, input Evaluation, decision Decision) (resultErr error) {
	if !s.Enabled() {
		return nil
	}
	var eventID *int64
	if decision.Outcome != Allow {
		if id, err := s.insertEvent(ctx, input, decision, ""); err == nil {
			eventID = &id
		} else {
			resultErr = errors.Join(resultErr, err)
		}
	}
	if decision.fingerprint.exact != "" && contentAction(input.Action) {
		_, err := s.db.Exec(ctx, `insert into anti_abuse_content_fingerprints(user_id,action,object_key,exact_hash,simhash,ip_hash,event_id)
			values($1,$2,$3,$4,$5,$6,$7)`, input.UserID, input.Action, ObjectKey(input.ObjectKey), decision.fingerprint.exact, int64(decision.fingerprint.sim), s.privateHash("ip", input.IP), eventID)
		resultErr = errors.Join(resultErr, err)
	}
	return resultErr
}

func (s *Service) writeSuccessRecords(ctx context.Context) {
	defer s.workerGroup.Done()
	process := func(parent context.Context, record queuedSuccessRecord) {
		writeCtx, cancel := context.WithTimeout(parent, asyncRecordTimeout)
		err := s.recordSuccess(writeCtx, record.input, record.decision)
		cancel()
		s.successProcessed.Add(1)
		if err != nil {
			s.successFailed.Add(1)
			log.Printf("persist anti-abuse success telemetry action=%s: %v", record.input.Action, err)
		}
	}
	drain := func(first *queuedSuccessRecord) {
		drainCtx := s.beginShutdown()
		if first != nil {
			if drainCtx.Err() != nil {
				s.successDropped.Add(1)
			} else {
				process(drainCtx, *first)
			}
		}
		for {
			if drainCtx.Err() != nil {
				s.discardSuccessRecords()
				return
			}
			select {
			case record := <-s.successes:
				process(drainCtx, record)
			case <-drainCtx.Done():
				s.discardSuccessRecords()
				return
			default:
				return
			}
		}
	}
	for {
		if ctx.Err() != nil || s.stopping.Load() {
			drain(nil)
			return
		}
		select {
		case record := <-s.successes:
			if ctx.Err() != nil || s.stopping.Load() {
				drain(&record)
				return
			}
			process(s.persistenceCtx, record)
		case <-ctx.Done():
			drain(nil)
			return
		}
	}
}

func (s *Service) discardSuccessRecords() {
	var dropped uint64
	for {
		select {
		case <-s.successes:
			dropped++
		default:
			s.successDropped.Add(dropped)
			return
		}
	}
}

func (s *Service) insertEvent(ctx context.Context, input Evaluation, decision Decision, crawler CrawlerClass) (int64, error) {
	timeout, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	var id int64
	err := s.db.QueryRow(timeout, `insert into anti_abuse_events(user_id,action,object_type,object_key,outcome,risk_score,rule_codes,
		ip_hash,subnet_hash,device_hash,session_hash,crawler_class,content_hash,request_id,metadata,decision_source)
		values($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,'{}'::jsonb,nullif($15,'')) returning id`, nullableID(input.UserID), input.Action,
		truncate(input.ObjectType, 80), ObjectKey(input.ObjectKey), decision.Outcome, decision.RiskScore, decision.Rules,
		s.privateHash("ip", input.IP), s.privateHash("subnet", subnetForIP(input.IP)), s.privateHash("device", input.DeviceID),
		s.privateHash("session", input.SessionID), crawler, decision.fingerprint.auditHash, truncate(input.RequestID, 128), decision.restrictionSource).Scan(&id)
	return id, err
}

func (s *Service) applyAutomaticRestriction(ctx context.Context, input Evaluation, decision Decision) error {
	if input.UserID <= 0 {
		return nil
	}
	if s.db == nil {
		return errors.New("anti-abuse database is unavailable")
	}
	settings, err := s.Settings(ctx)
	if err != nil {
		return fmt.Errorf("load automatic restriction settings: %w", err)
	}
	endsAt := s.now().Add(time.Duration(settings.TemporaryBlockMinutes) * time.Minute)
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	tag, err := tx.Exec(ctx, `insert into anti_abuse_restrictions(user_id,actions,mode,source,rule_code,risk_score,reason,automatic,ends_at,decision_source)
		values($1,array[$2],'cooldown','automatic',$3,$4,'Automated temporary anti-abuse restriction',true,$5,$6) on conflict(decision_source) do nothing`, input.UserID, input.Action, firstString(decision.Rules), decision.RiskScore, endsAt, decision.restrictionSource)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return tx.Commit(ctx)
	}
	// The restriction row is the sole authority for a temporary action.
	// Never overwrite the administrator's trust level or score.
	if _, err = tx.Exec(ctx, `insert into anti_abuse_user_states(user_id,hit_count,last_event_at)
 values($1,1,now()) on conflict(user_id) do update set hit_count=anti_abuse_user_states.hit_count+1,
 last_event_at=now(),updated_at=now()`, input.UserID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

type riskAggregateExecer interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}

func flushRiskAggregates(ctx context.Context, execer riskAggregateExecer, aggregates map[string]riskAggregate) int {
	failed := 0
	for key, value := range aggregates {
		operationCtx, cancel := context.WithTimeout(ctx, asyncRecordTimeout)
		_, err := execer.Exec(operationCtx, `insert into anti_abuse_daily_stats(stat_date,action,outcome,crawler_class,event_count)
			values($1,$2,$3,$4,$5) on conflict(stat_date,action,outcome,crawler_class) do update
			set event_count=anti_abuse_daily_stats.event_count+excluded.event_count`, value.date, value.action, value.outcome, value.crawler, value.count)
		cancel()
		if err != nil {
			failed++
			continue
		}
		delete(aggregates, key)
	}
	return failed
}

func discardRiskAggregates(aggregates map[string]riskAggregate) uint64 {
	var dropped uint64
	for key, value := range aggregates {
		if value.count > 0 {
			dropped += uint64(value.count)
		}
		delete(aggregates, key)
	}
	return dropped
}

func (s *Service) InvalidateBotRules(ctx context.Context) {
	if s == nil || s.cache == nil {
		return
	}
	s.botMu.Lock()
	s.botVersion = ""
	s.botMu.Unlock()
	s.cache.Delete(ctx, botRulesCacheKey)
}

// Read the committed generation outside both caches. In-flight loaders can
// populate an old generation but can never publish under a newer key.
func (s *Service) policyKey(ctx context.Context, base string) (string, error) {
	var version int64
	err := s.db.QueryRow(ctx, `select version from runtime_versions where name='settings'`).Scan(&version)
	if err != nil {
		s.signalFailures.Add(1)
		return "", err
	}
	return base + ":" + strconv.FormatInt(version, 10), nil
}

func (s *Service) Settings(ctx context.Context) (Settings, error) {
	defaults := DefaultSettings()
	if s.db == nil {
		return defaults, nil
	}
	key, err := s.policyKey(ctx, settingsCacheKey)
	if err != nil {
		return defaults, err
	}
	raw, err := s.cache.GetOrLoad(ctx, key, func(loadCtx context.Context) ([]byte, error) {
		var stored []byte
		err := s.db.QueryRow(loadCtx, `select value||jsonb_build_object('revision',revision) from system_settings where key=$1`, settingsKey).Scan(&stored)
		if errors.Is(err, pgx.ErrNoRows) {
			return json.Marshal(defaults)
		}
		return stored, err
	})
	if err != nil {
		return defaults, err
	}
	var settings Settings
	if json.Unmarshal(raw, &settings) != nil {
		return defaults, errors.New("invalid anti-abuse settings")
	}
	return NormalizeSettings(settings), nil
}

func NormalizeSettings(value Settings) Settings {
	defaults := DefaultSettings()
	if value.Policies == nil {
		value.Policies = map[string]ActionPolicy{}
	}
	for key, policy := range defaults.Policies {
		if _, exists := value.Policies[key]; !exists {
			value.Policies[key] = policy
		}
	}
	value.LogThreshold = bounded(value.LogThreshold, 1, 100, defaults.LogThreshold)
	value.ModerationThreshold = bounded(value.ModerationThreshold, value.LogThreshold, 200, defaults.ModerationThreshold)
	value.ChallengeThreshold = bounded(value.ChallengeThreshold, value.ModerationThreshold, 300, defaults.ChallengeThreshold)
	value.TempBlockThreshold = bounded(value.TempBlockThreshold, value.ChallengeThreshold, 500, defaults.TempBlockThreshold)
	value.DenyThreshold = bounded(value.DenyThreshold, value.TempBlockThreshold, 1000, defaults.DenyThreshold)
	value.NewAccountDays = bounded(value.NewAccountDays, 1, 90, defaults.NewAccountDays)
	value.TrustedAccountDays = bounded(value.TrustedAccountDays, value.NewAccountDays, 3650, defaults.TrustedAccountDays)
	value.TrustedMinimumLevel = bounded(value.TrustedMinimumLevel, 0, 1000, defaults.TrustedMinimumLevel)
	value.DuplicateWindowHours = bounded(value.DuplicateWindowHours, 1, 720, defaults.DuplicateWindowHours)
	value.SimilarityThreshold = bounded(value.SimilarityThreshold, 700, 1000, defaults.SimilarityThreshold)
	value.TemporaryBlockMinutes = bounded(value.TemporaryBlockMinutes, 1, 43200, defaults.TemporaryBlockMinutes)
	for action, policy := range value.Policies {
		policy.BurstLimit = bounded(policy.BurstLimit, 1, 10000, defaults.Policies["write.generic"].BurstLimit)
		policy.BurstSeconds = bounded(policy.BurstSeconds, 1, 3600, defaults.Policies["write.generic"].BurstSeconds)
		policy.HourLimit = bounded(policy.HourLimit, 1, 100000, defaults.Policies["write.generic"].HourLimit)
		policy.DayLimit = bounded(policy.DayLimit, 1, 1000000, defaults.Policies["write.generic"].DayLimit)
		policy.ObjectLimit = bounded(policy.ObjectLimit, 1, 10000, defaults.Policies["write.generic"].ObjectLimit)
		policy.ObjectMinutes = bounded(policy.ObjectMinutes, 1, 10080, defaults.Policies["write.generic"].ObjectMinutes)
		policy.PendingLimit = boundedAllowZero(policy.PendingLimit, 10000)
		value.Policies[action] = policy
	}
	return value
}

func ValidateSettings(value Settings) error {
	if value.LogThreshold < 1 || value.LogThreshold > 100 ||
		value.ModerationThreshold < value.LogThreshold || value.ModerationThreshold > 200 ||
		value.ChallengeThreshold < value.ModerationThreshold || value.ChallengeThreshold > 300 ||
		value.TempBlockThreshold < value.ChallengeThreshold || value.TempBlockThreshold > 500 ||
		value.DenyThreshold < value.TempBlockThreshold || value.DenyThreshold > 1000 {
		return errors.New("anti-abuse thresholds are outside supported ordered bounds")
	}
	if value.SimilarityThreshold < 700 || value.SimilarityThreshold > 1000 || value.DuplicateWindowHours < 1 || value.DuplicateWindowHours > 720 ||
		value.NewAccountDays < 1 || value.NewAccountDays > 90 || value.TrustedAccountDays < value.NewAccountDays || value.TrustedAccountDays > 3650 ||
		value.TrustedMinimumLevel < 0 || value.TrustedMinimumLevel > 1000 || value.TemporaryBlockMinutes < 1 || value.TemporaryBlockMinutes > 43200 {
		return errors.New("anti-abuse configuration is outside supported bounds")
	}
	allowed := DefaultSettings().Policies
	for action, policy := range value.Policies {
		if _, ok := allowed[action]; !ok {
			return fmt.Errorf("unsupported anti-abuse action policy %q", action)
		}
		if policy.BurstLimit < 1 || policy.BurstLimit > 10000 || policy.BurstSeconds < 1 || policy.BurstSeconds > 3600 ||
			policy.HourLimit < 1 || policy.HourLimit > 100000 || policy.DayLimit < 1 || policy.DayLimit > 1000000 ||
			policy.ObjectLimit < 1 || policy.ObjectLimit > 10000 || policy.ObjectMinutes < 1 || policy.ObjectMinutes > 10080 ||
			policy.PendingLimit < 0 || policy.PendingLimit > 10000 {
			return fmt.Errorf("anti-abuse policy %q is outside supported bounds", action)
		}
	}
	return nil
}

var ErrSettingsConflict = errors.New("anti-abuse settings changed")

func (s *Service) SaveSettings(ctx context.Context, settings Settings, actorID int64, reset bool) (Settings, error) {
	if err := ValidateSettings(settings); err != nil {
		return settings, err
	}
	settings = NormalizeSettings(settings)
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return settings, err
	}
	defer tx.Rollback(ctx)
	if _, err = tx.Exec(ctx, `select pg_advisory_xact_lock(hashtextextended($1,0))`, settingsKey); err != nil {
		return settings, err
	}
	before := DefaultSettings()
	var raw []byte
	var version int64
	err = tx.QueryRow(ctx, `select value,revision from system_settings where key=$1 for update`, settingsKey).Scan(&raw, &version)
	if err == nil {
		if err = json.Unmarshal(raw, &before); err != nil {
			return settings, err
		}
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return settings, err
	}
	before.Revision = version
	if settings.Revision != version {
		return before, ErrSettingsConflict
	}
	action, method := "update_anti_abuse_config", "PUT"
	if reset {
		action, method = "reset_anti_abuse_config", "POST"
		settings = DefaultSettings()
	}
	settings.Revision = version + 1
	_, err = tx.Exec(ctx, `insert into system_settings(key,value,updated_by) values($1,$2,$3)
 on conflict(key) do update set value=excluded.value,updated_by=excluded.updated_by,updated_at=clock_timestamp()`, settingsKey, settings, actorID)
	if err != nil {
		return settings, err
	}
	if _, err = tx.Exec(ctx, `insert into app_logs(category,level,actor_id,action,target,method,path,status,payload)
 values('admin_operation','warn',$1,$2,$3,$4,$5,200,jsonb_build_object('before',$6::jsonb,'after',$7::jsonb))`, actorID, action, settingsKey, method, "/api/v1/admin/anti-abuse/config"+map[bool]string{true: "/reset"}[reset], before, settings); err != nil {
		return settings, err
	}
	if err = tx.Commit(ctx); err == nil {
		s.cache.Delete(ctx, settingsCacheKey)
	}
	return settings, err
}

const accountProfileSQL = `select account.created_at,account.email_verified,account.status,coalesce(experience.level,0),
	coalesce(state.trust_level,'normal'),coalesce(state.risk_score,0),coalesce(state.manually_trusted,false),
	coalesce(state.challenge_required_until,'epoch'),coalesce(state.review_required_until,'epoch'),coalesce(restriction.hard_end,'epoch'),
	coalesce(restriction.hard_mode,''),coalesce(restriction.hard_end,'epoch'),
	coalesce(restriction.challenge_end,'epoch'),coalesce(restriction.moderation_end,'epoch')
	from users account left join user_experience experience on experience.user_id=account.id
	left join anti_abuse_user_states state on state.user_id=account.id
	left join lateral (
		with matching as (
			select restriction.mode,restriction.starts_at,coalesce(restriction.ends_at,now()+interval '100 years') effective_end
			from anti_abuse_restrictions restriction
			where restriction.lifted_at is null and restriction.starts_at<=now()
				and (restriction.ends_at is null or restriction.ends_at>now())
				and (restriction.user_id=account.id or (restriction.ip_hash<>'' and restriction.ip_hash=any($2::text[]))
					or (restriction.device_hash<>'' and restriction.device_hash=any($3::text[])))
				and (restriction.mode in ('read_only','temporary_ban','permanent_ban')
					or restriction.actions&&array[$4,'*']::text[])
		)
		select
			(array_agg(mode order by case mode when 'permanent_ban' then 1 when 'temporary_ban' then 2 when 'read_only' then 3 else 4 end,starts_at desc)
				filter(where mode not in ('challenge','moderation')))[1] hard_mode,
			(array_agg(effective_end order by case mode when 'permanent_ban' then 1 when 'temporary_ban' then 2 when 'read_only' then 3 else 4 end,starts_at desc)
				filter(where mode not in ('challenge','moderation')))[1] hard_end,
			max(effective_end) filter(where mode='challenge') challenge_end,
			max(effective_end) filter(where mode='moderation') moderation_end
		from matching
	) restriction on true
	where account.id=$1`

func (s *Service) account(ctx context.Context, userID int64, ipHashes, deviceHashes []string, action string) (accountProfile, error) {
	if userID <= 0 {
		return accountProfile{}, pgx.ErrNoRows
	}
	// Committed restrictions, including IP and device rules, apply across instances.
	var profile accountProfile
	err := s.db.QueryRow(ctx, accountProfileSQL, userID, ipHashes, deviceHashes, action).Scan(
		&profile.CreatedAt, &profile.EmailVerified, &profile.Status, &profile.Level,
		&profile.TrustLevel, &profile.RiskScore, &profile.ManuallyTrusted, &profile.ChallengeRequiredUntil,
		&profile.ReviewRequiredUntil, &profile.RestrictedUntil, &profile.RestrictionMode, &profile.RestrictionEnd,
		&profile.RestrictionChallengeEnd, &profile.RestrictionModerationEnd)
	return profile, err
}

func classifyTrust(profile accountProfile, settings Settings, now time.Time) string {
	if profile.ManuallyTrusted {
		return "trusted"
	}
	if profile.TrustLevel == "high_risk" || profile.TrustLevel == "restricted" {
		return profile.TrustLevel
	}
	age := now.Sub(profile.CreatedAt)
	if age < time.Duration(settings.NewAccountDays)*24*time.Hour || !profile.EmailVerified {
		return "new"
	}
	if age >= time.Duration(settings.TrustedAccountDays)*24*time.Hour && profile.Level >= settings.TrustedMinimumLevel {
		return "trusted"
	}
	return "normal"
}

func restrictionApplies(profile accountProfile, now time.Time) bool {
	return profile.RestrictionMode != "" && profile.RestrictionEnd.After(now)
}

func (s *Service) pendingReviewCount(ctx context.Context, userID int64) (int, error) {
	var count int
	err := s.db.QueryRow(ctx, `select count(*) from change_requests where submitted_by=$1 and status='pending'`, userID).Scan(&count)
	return count, err
}

func (s *Service) privateHash(namespace, value string) string {
	return privateHashWithKey(s.cfg.IPHashSecret, namespace, value)
}

// Only matching existing records may use the previous key. New events,
// fingerprints and challenges always use privateHash with the current key.
func (s *Service) readHashes(namespace, value, current string) []string {
	hashes := []string{current}
	if previous := s.cfg.IPHashSecretPrevious; previous != "" && strings.TrimSpace(value) != "" {
		hashes = append(hashes, privateHashWithKey(previous, namespace, value))
	}
	return hashes
}

func privateHashWithKey(key, namespace, value string) string {
	value = strings.TrimSpace(strings.ToLower(value))
	if value == "" {
		return ""
	}
	mac := hmac.New(sha256.New, []byte(key))
	_, _ = mac.Write([]byte(namespace + "\x00" + value))
	return hex.EncodeToString(mac.Sum(nil))
}

func subnetForIP(value string) string {
	ip := net.ParseIP(strings.TrimSpace(value))
	if ip == nil {
		return ""
	}
	if four := ip.To4(); four != nil {
		return fmt.Sprintf("%d.%d.%d.0/24", four[0], four[1], four[2])
	}
	bytes := ip.To16()
	if bytes == nil {
		return ""
	}
	for index := 7; index < len(bytes); index++ {
		bytes[index] = 0
	}
	return (&net.IPNet{IP: bytes, Mask: net.CIDRMask(56, 128)}).String()
}

func contentAction(action string) bool {
	return strings.HasPrefix(action, "comment.") || action == "message.send" || strings.Contains(action, "submit") || action == "report.create"
}

func duplicateFingerprintContent(input Evaluation) string {
	if input.ContentClass == ContentClassCreatorTeamRoleMetadata || input.ContentClass == ContentClassLayoutSettings {
		return ""
	}
	return input.Content
}

func suspiciousUserAgent(value string) bool {
	value = strings.ToLower(strings.TrimSpace(value))
	return value == "" || value == "curl" || strings.HasPrefix(value, "python-requests") || strings.HasPrefix(value, "go-http-client")
}

func contentHash(value string) string {
	normalized := NormalizeContent(value)
	if normalized == "" {
		return ""
	}
	return ContentHash(normalized)
}

func compactStrings(values []string) []string {
	seen := map[string]bool{}
	result := make([]string, 0, len(values))
	for _, value := range values {
		if value != "" && !seen[value] {
			seen[value] = true
			result = append(result, value)
		}
	}
	return result
}

func randomToken(bytesCount int) (string, error) {
	value := make([]byte, bytesCount)
	if _, err := rand.Read(value); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(value), nil
}

func tokenHash(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

func nullableID(value int64) any {
	if value <= 0 {
		return nil
	}
	return value
}

// ObjectKey applies the same byte budget to challenge scopes and recorded events.
func ObjectKey(value string) string {
	return truncate(strings.TrimSpace(value), 160)
}

func truncate(value string, limit int) string {
	if len(value) <= limit {
		return value
	}
	for limit > 0 && !utf8.RuneStart(value[limit]) {
		limit--
	}
	return value[:limit]
}

type derivedContent struct {
	auditHash, exact string
	sim              uint64
	ready            bool
}

func deriveContent(input Evaluation, normalized string) derivedContent {
	f := derivedContent{ready: true}
	if normalized != "" {
		f.exact = ContentHash(normalized)
		f.auditHash = f.exact
		f.sim = SimHash(normalized)
	} else if input.ContentClass == ContentClassCreatorTeamRoleMetadata {
		f.auditHash = contentHash(input.Content)
	}
	return f
}

func prepareRecord(input *Evaluation, decision *Decision) {
	if !decision.fingerprint.ready {
		decision.fingerprint = deriveContent(*input, NormalizeContent(duplicateFingerprintContent(*input)))
	}
	bounded := func(v string, n int) string { return strings.Clone(truncate(v, n)) }
	*input = Evaluation{UserID: input.UserID, Action: bounded(input.Action, 96), ObjectKey: bounded(ObjectKey(input.ObjectKey), 256), ObjectType: bounded(input.ObjectType, 80), IP: bounded(input.IP, 64), DeviceID: bounded(input.DeviceID, 512), SessionID: bounded(input.SessionID, 256), RequestID: bounded(input.RequestID, 128), Now: input.Now}
	rules := make([]string, min(len(decision.Rules), 32))
	for i := range rules {
		rules[i] = bounded(decision.Rules[i], 96)
	}
	decision.Rules = rules
	decision.Challenge = nil
	decision.Message = ""
	decision.Code = bounded(decision.Code, 96)
	decision.restrictionSource = bounded(decision.restrictionSource, 128)
}

func firstString(values []string) string {
	if len(values) == 0 {
		return ""
	}
	return values[0]
}

func bounded(value, minimum, maximum, fallback int) int {
	if value < minimum || value > maximum {
		return fallback
	}
	return value
}

func boundedAllowZero(value, maximum int) int {
	if value < 0 || value > maximum {
		return 0
	}
	return value
}
