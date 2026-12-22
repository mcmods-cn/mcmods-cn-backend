package antiabuse

import (
	"context"
	"errors"
	"testing"
	"time"

	"mcmods-cn-backend/internal/config"
	"mcmods-cn-backend/internal/querycache"
)

type fakeResolver struct {
	reverse map[string][]string
	forward map[string][]string
}

func (r fakeResolver) LookupAddr(_ context.Context, value string) ([]string, error) {
	return r.reverse[value], nil
}
func (r fakeResolver) LookupHost(_ context.Context, value string) ([]string, error) {
	return r.forward[value], nil
}

func crawlerTestService(resolver DNSResolver) *Service {
	cfg := config.AntiAbuseConfig{Enabled: true, IPHashSecret: "test-private-hash-secret-at-least-32-bytes", DNSLookupTimeout: time.Second, DNSCacheTTL: time.Minute}
	service := New(context.Background(), cfg, nil, querycache.New(config.RedisConfig{}))
	service.resolver = resolver
	return service
}

func TestVerifiedSearchCrawlerRequiresReverseAndForwardDNS(t *testing.T) {
	ip := "203.0.113.91"
	service := crawlerTestService(fakeResolver{reverse: map[string][]string{ip: {"crawl.googlebot.com."}}, forward: map[string][]string{"crawl.googlebot.com": {ip}}})
	if got, err := service.ClassifyCrawler(context.Background(), ip, "Mozilla Googlebot/2.1", ""); err != nil || got != VerifiedSearchEngine {
		t.Fatalf("crawler class = %s err=%v", got, err)
	}
}

func TestSpoofedSearchCrawlerIsSuspicious(t *testing.T) {
	ip := "203.0.113.92"
	service := crawlerTestService(fakeResolver{reverse: map[string][]string{ip: {"googlebot.com.attacker.test."}}, forward: map[string][]string{}})
	if got, err := service.ClassifyCrawler(context.Background(), ip, "Googlebot/2.1", ""); err != nil || got != SuspiciousBot {
		t.Fatalf("spoofed crawler class = %s err=%v", got, err)
	}
	if hasDNSHostnameSuffix("googlebot.com.attacker.test", []string{".googlebot.com"}) {
		t.Fatal("suffix boundary accepted a forged hostname")
	}
}

func TestUnknownCrawlerGetsSeparateReadBudget(t *testing.T) {
	service := crawlerTestService(fakeResolver{})
	if got, err := service.ClassifyCrawler(context.Background(), "198.51.100.4", "ExampleSpider/1.0", ""); err != nil || got != UnknownCrawler {
		t.Fatalf("unknown crawler class = %s err=%v", got, err)
	}
	for index := 0; index < 16; index++ {
		result := service.ReadLimit(context.Background(), UnknownCrawler, "198.51.100.4", "/api/v1/search")
		if result.Unavailable || result.Allowed != (index < 15) {
			t.Fatalf("expensive search crawler request %d = %+v", index+1, result)
		}
	}
}

func TestExpensiveReadBudgetAlsoAppliesToHumanClients(t *testing.T) {
	service := crawlerTestService(fakeResolver{})
	for index := 0; index < 4; index++ {
		result := service.ExpensiveReadLimit(context.Background(), "mod-content-cards", "198.51.100.8", 3, time.Minute)
		if index < 3 && !result.Allowed {
			t.Fatalf("request %d was limited early", index+1)
		}
		if index == 3 && (result.Allowed || result.Unavailable || result.RetryAfter <= 0) {
			t.Fatalf("fourth request = %+v", result)
		}
	}
	result := service.ExpensiveReadLimit(context.Background(), "mod-content-graph", "198.51.100.8", 3, time.Minute)
	if !result.Allowed {
		t.Fatal("independent expensive-read scope shared a budget")
	}
}

type failingLookup struct{ fakeResolver }

func (f failingLookup) LookupAddr(context.Context, string) ([]string, error) {
	return nil, errors.New("temporary DNS failure")
}
func TestTemporaryDNSFailureHasShortTTL(t *testing.T) {
	ip := "192.0.2.205"
	suffix := []string{".crawler.test"}
	key := ip + "\x00" + suffix[0]
	crawlerDNSCache.Lock()
	delete(crawlerDNSCache.values, key)
	crawlerDNSCache.Unlock()
	s := crawlerTestService(failingLookup{})
	defer s.Close(context.Background())
	now := time.Now()
	s.now = func() time.Time { return now }
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	if s.verifySearchEngineDNS(cancelled, ip, suffix) {
		t.Fatal("cancelled lookup accepted")
	}
	crawlerDNSCache.Lock()
	_, ok := crawlerDNSCache.values[key]
	crawlerDNSCache.Unlock()
	if ok || s.verifySearchEngineDNS(t.Context(), ip, suffix) {
		t.Fatal("cancelled or failed cached as success")
	}
	s.resolver = fakeResolver{reverse: map[string][]string{ip: {"valid.crawler.test."}}, forward: map[string][]string{"valid.crawler.test": {ip}}}
	if s.verifySearchEngineDNS(t.Context(), ip, suffix) {
		t.Fatal("negative storm not throttled")
	}
	now = now.Add(16 * time.Second)
	if !s.verifySearchEngineDNS(t.Context(), ip, suffix) {
		t.Fatal("transient error poisoned long cache")
	}
}
