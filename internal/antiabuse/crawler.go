package antiabuse

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"golang.org/x/sync/singleflight"

	"mcmods-cn-backend/internal/querycache"
)

type botRule struct {
	network    *net.IPNet
	address    *net.IP
	Kind       string     `json:"kind"`
	Matcher    string     `json:"matcher"`
	SecretHash string     `json:"secretHash"`
	ExpiresAt  *time.Time `json:"expiresAt,omitempty"`
}

type dnsCacheEntry struct {
	class     CrawlerClass
	expiresAt time.Time
}

var dnsSlots = make(chan struct{}, 16)
var dnsLookups singleflight.Group
var crawlerDNSCache = struct {
	sync.Mutex
	values map[string]dnsCacheEntry
}{values: map[string]dnsCacheEntry{}}

func (s *Service) ClassifyCrawler(ctx context.Context, ip, userAgent, botToken string) (CrawlerClass, error) {
	if !s.Enabled() {
		return HumanCrawler, nil
	}
	userAgentLower := strings.ToLower(strings.TrimSpace(userAgent))
	rules, err := s.botRules(ctx)
	if err != nil {
		return SuspiciousBot, err
	}
	var databaseTime time.Time
	var hash string
	if botToken != "" {
		hash = tokenHash(botToken)
	}
	// The cached order puts denials before IP allowances, then token rules.
	for _, rule := range rules {
		var class CrawlerClass
		switch rule.Kind {
		case "blocked_bot", "ip_block":
			class = BlockedBot
		case "ip_allow":
			class = AllowedBot
		case "allowed_bot", "monitoring_bot":
			if hash == "" || hash != rule.SecretHash {
				continue
			}
			class = AllowedBot
			if rule.Kind == "monitoring_bot" {
				class = MonitoringBot
			}
		default:
			continue
		}
		if !rule.matches(ip, userAgentLower) {
			continue
		}
		if rule.ExpiresAt != nil {
			// Read the authoritative clock only for a matching temporary rule.
			if databaseTime.IsZero() {
				if err := s.db.QueryRow(ctx, "select clock_timestamp()").Scan(&databaseTime); err != nil {
					s.botRuleLoadFailed.Add(1)
					return SuspiciousBot, err
				}
			}
			if !databaseTime.Before(*rule.ExpiresAt) {
				continue
			}
		}
		return class, nil
	}
	known, suffixes := knownSearchCrawler(userAgentLower)
	if known {
		if s.verifySearchEngineDNS(ctx, ip, suffixes) {
			return VerifiedSearchEngine, nil
		}
		return SuspiciousBot, nil
	}
	if crawlerUserAgent(userAgentLower) {
		return UnknownCrawler, nil
	}
	return HumanCrawler, nil
}

func (s *Service) ReadLimit(ctx context.Context, class CrawlerClass, ip, path string) querycache.RateLimitResult {
	if class == HumanCrawler {
		return querycache.RateLimitResult{Allowed: true, Backend: "disabled"}
	}
	limit := 60
	switch class {
	case VerifiedSearchEngine:
		limit = 600
	case AllowedBot:
		limit = 300
	case MonitoringBot:
		limit = 120
	case SuspiciousBot:
		limit = 20
	case BlockedBot:
		return querycache.RateLimitResult{RetryAfter: 24 * time.Hour, Backend: "policy"}
	}
	if strings.Contains(path, "/search") {
		limit = max(5, limit/4)
	}
	key := s.quotaKey("ip", ip).WithPrefix("crawler:" + string(class) + ":")
	return s.cache.ConsumeRateLimitPolicyWithKeys(ctx, key, limit, limit, time.Minute)
}

// ExpensiveReadLimit applies a separate budget to bounded-but-nontrivial public
// reads. Unlike crawler policy, this budget intentionally includes ordinary
// anonymous clients so rotating user agents cannot bypass database protection.
func (s *Service) ExpensiveReadLimit(ctx context.Context, scope, identity string, limit int, window time.Duration) querycache.RateLimitResult {
	if !s.Enabled() {
		return querycache.RateLimitResult{Allowed: true, Backend: "disabled"}
	}
	limit = max(1, min(limit, 10_000))
	if window < time.Second {
		window = time.Second
	}
	if window > time.Hour {
		window = time.Hour
	}
	key := s.quotaKey("read", identity).WithPrefix("expensive-read:" + truncate(scope, 80) + ":")
	return s.cache.ConsumeRateLimitPolicyWithKeys(ctx, key, limit, limit, window)
}

func (s *Service) RecordCrawler(ctx context.Context, class CrawlerClass, ip, userAgent, path string, allowed bool) error {
	if class == HumanCrawler || !s.cache.ClaimThrottle(ctx, "crawler-log:"+string(class)+":"+s.privateHash("ip", ip), time.Minute) {
		return nil
	}
	outcome := AllowWithLog
	code := "crawler_read"
	if !allowed {
		outcome, code = Delay, "crawler_rate_limited"
	}
	input := Evaluation{Action: "read.crawl", IP: ip, UserAgent: userAgent, ObjectType: "path", ObjectKey: path}
	decision := Decision{Outcome: outcome, Code: code, RiskScore: 0, Rules: []string{code}}
	_, err := s.insertEvent(ctx, input, decision, class)
	if err != nil {
		s.riskEventFailed.Add(1)
	}
	return err
}

func (s *Service) botRules(ctx context.Context) ([]botRule, error) {
	if s.db == nil {
		return nil, nil
	}
	s.botMu.Lock()
	defer s.botMu.Unlock()
	if time.Now().Before(s.botUntil) {
		return s.prepared, nil
	}
	key, err := s.policyKey(ctx, botRulesCacheKey)
	if err == nil && key == s.botVersion {
		s.botUntil = time.Now().Add(250 * time.Millisecond)
		return s.prepared, nil
	}
	if err != nil {
		s.botRuleLoadFailed.Add(1)
		return nil, err
	}
	raw, err := s.cache.GetOrLoad(ctx, key, func(loadCtx context.Context) ([]byte, error) {
		values, loadErr := loadBotRules(loadCtx, s.db)
		if loadErr != nil {
			return nil, loadErr
		}
		return json.Marshal(values)
	})
	if err != nil {
		s.botRuleLoadFailed.Add(1)
		return nil, err
	}
	var values []botRule
	if err = json.Unmarshal(raw, &values); err != nil {
		s.botRuleLoadFailed.Add(1)
		return nil, err
	}
	if len(values) > 4096 {
		return nil, fmt.Errorf("bot rule inventory exceeds limit")
	}
	for i := range values {
		r := &values[i]
		r.Matcher = strings.ToLower(strings.TrimSpace(r.Matcher))
		_, r.network, _ = net.ParseCIDR(r.Matcher)
		if address := net.ParseIP(r.Matcher); address != nil {
			r.address = &address
		}
	}
	s.prepared, s.botVersion, s.botUntil = values, key, time.Now().Add(250*time.Millisecond)
	return values, nil
}
func (r botRule) matches(ip, ua string) bool {
	if r.network != nil {
		return r.network.Contains(net.ParseIP(ip))
	}
	if r.address != nil {
		return r.address.Equal(net.ParseIP(ip))
	}
	return strings.Contains(ua, r.Matcher)
}

type botRuleQueryer interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}

func loadBotRules(ctx context.Context, queryer botRuleQueryer) ([]botRule, error) {
	rows, err := queryer.Query(ctx, `select kind,matcher,secret_hash,expires_at from anti_abuse_bot_rules
		where enabled and (expires_at is null or expires_at>now())
		order by case when kind in ('blocked_bot','ip_block') then 0 when kind='ip_allow' then 1 else 2 end, id limit 4097`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	values := make([]botRule, 0)
	for rows.Next() {
		var value botRule
		if err = rows.Scan(&value.Kind, &value.Matcher, &value.SecretHash, &value.ExpiresAt); err != nil {
			return nil, err
		}
		if len(values) >= 4096 || len(value.Matcher) > 1024 {
			return nil, fmt.Errorf("bot rule inventory exceeds limit")
		}
		values = append(values, value)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	return values, nil
}

func ruleMatches(matcher, ip, userAgent string) bool {
	matcher = strings.ToLower(strings.TrimSpace(matcher))
	if matcher == "" {
		return true
	}
	if _, network, err := net.ParseCIDR(matcher); err == nil {
		return network.Contains(net.ParseIP(ip))
	}
	if address := net.ParseIP(matcher); address != nil {
		return address.Equal(net.ParseIP(ip))
	}
	return strings.Contains(userAgent, matcher)
}

func knownSearchCrawler(userAgent string) (bool, []string) {
	switch {
	case strings.Contains(userAgent, "googlebot"):
		return true, []string{".googlebot.com", ".google.com"}
	case strings.Contains(userAgent, "bingbot"):
		return true, []string{".search.msn.com"}
	case strings.Contains(userAgent, "baiduspider"):
		return true, []string{".baidu.com", ".baidu.jp"}
	case strings.Contains(userAgent, "yandexbot"):
		return true, []string{".yandex.ru", ".yandex.net", ".yandex.com"}
	default:
		return false, nil
	}
}

func crawlerUserAgent(value string) bool {
	for _, marker := range []string{"bot", "crawler", "spider", "slurp", "httpclient", "headless", "scrapy", "uptime", "monitor"} {
		if strings.Contains(value, marker) {
			return true
		}
	}
	return false
}

func (s *Service) verifySearchEngineDNS(ctx context.Context, ip string, suffixes []string) bool {
	now := s.now()
	// A successful Google reverse/forward check must not authorize a Bing
	// user agent, and a negative check for one provider must not poison another.
	cacheKey := ip + "\x00" + strings.Join(suffixes, "\x00")
	crawlerDNSCache.Lock()
	if cached, exists := crawlerDNSCache.values[cacheKey]; exists && now.Before(cached.expiresAt) {
		crawlerDNSCache.Unlock()
		return cached.class == VerifiedSearchEngine
	}
	crawlerDNSCache.Unlock()
	if ctx.Err() != nil {
		return false
	}
	result := dnsLookups.DoChan(cacheKey, func() (any, error) {
		return s.lookupCrawler(ctx, ip, suffixes, cacheKey, now), nil
	})
	select {
	case <-ctx.Done():
		return false
	case r := <-result:
		return r.Val.(bool)
	}
}
func (s *Service) lookupCrawler(ctx context.Context, ip string, suffixes []string, cacheKey string, now time.Time) bool {
	select {
	case dnsSlots <- struct{}{}:
		defer func() { <-dnsSlots }()
	default:
		return false
	}
	lookupCtx, cancel := context.WithTimeout(ctx, s.cfg.DNSLookupTimeout)
	defer cancel()
	hosts, err := s.resolver.LookupAddr(lookupCtx, ip)
	verified := false
	if err == nil {
		for _, host := range hosts {
			host = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
			if !hasDNSHostnameSuffix(host, suffixes) {
				continue
			}
			addresses, forwardErr := s.resolver.LookupHost(lookupCtx, host)
			if forwardErr != nil {
				err = forwardErr
				continue
			}
			for _, address := range addresses {
				if parsed := net.ParseIP(address); parsed != nil && parsed.Equal(net.ParseIP(ip)) {
					verified = true
					break
				}
			}
			if verified {
				break
			}
		}
	}
	if ctx.Err() != nil {
		return false
	}
	ttl := s.cfg.DNSCacheTTL
	if err != nil && !verified {
		ttl = min(ttl, 15*time.Second)
	}
	class := SuspiciousBot
	if verified {
		class = VerifiedSearchEngine
	}
	crawlerDNSCache.Lock()
	if len(crawlerDNSCache.values) >= 2048 {
		for key := range crawlerDNSCache.values {
			delete(crawlerDNSCache.values, key)
			break
		}
	}
	crawlerDNSCache.values[cacheKey] = dnsCacheEntry{class: class, expiresAt: now.Add(ttl)}
	crawlerDNSCache.Unlock()
	return verified
}

func hasDNSHostnameSuffix(host string, suffixes []string) bool {
	for _, suffix := range suffixes {
		suffix = strings.ToLower(suffix)
		if strings.HasSuffix(host, suffix) && len(host) > len(suffix) {
			return true
		}
	}
	return false
}
