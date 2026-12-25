package antiabuse

import (
	"testing"

	"mcmods-cn-backend/internal/config"
	"mcmods-cn-backend/internal/querycache"
)

func TestProjectContentReleaseOnlyAffectsOwningAttempt(t *testing.T) {
	ctx := t.Context()
	s := &Service{cache: querycache.New(config.RedisConfig{})}
	defer s.cache.Close()
	claim := func(actor int64, action, content string, blocked bool) *ContentReservation {
		t.Helper()
		input := Evaluation{UserID: actor, Action: action, Content: content, ConditionalContent: &ContentReservation{}}
		normalized := NormalizeContent(content)
		_, _, duplicate, err := s.duplicateRisk(ctx, input, normalized, "", DefaultSettings(), deriveContent(input, normalized))
		if err != nil || duplicate != blocked {
			t.Fatalf("actor=%d action=%s duplicate=%t err=%v", actor, action, duplicate, err)
		}
		return input.ConditionalContent
	}
	first := claim(11, "review.submit", "Machine Workshop", false)
	claim(11, "review.submit", "machine workshop", true)
	claim(12, "review.submit", "machine workshop", false)
	claim(11, "community.submit", "machine workshop", false)
	if err := first.Release(ctx); err != nil {
		t.Fatal(err)
	}
	next := claim(11, "review.submit", "machine workshop", false)
	if err := first.Release(ctx); err != nil {
		t.Fatal(err)
	}
	claim(11, "review.submit", "Machine Workshop", true)
	if err := next.Release(ctx); err != nil {
		t.Fatal(err)
	}
	claim(11, "review.submit", "machine workshop", false)
}
