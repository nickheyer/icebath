package provider_test

import (
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/provider"
)

// Resets as each vendor writes them, from their pages fetched on Dec 1, 2026: OpenAI's "1s" and "6m0s", Azure's "10" and "300" and its
// retry-after-ms "2000", Anthropic's RFC 3339 times, OpenRouter's milliseconds since the Unix epoch
func TestResetsOfEveryVendor(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		value string
		want  time.Duration
		ok    bool
	}{
		{"1s", time.Second, true},
		{"6m0s", 6 * time.Minute, true},
		{"20ms", 20 * time.Millisecond, true},
		{"300", 300 * time.Second, true},
		{now.Add(30 * time.Second).Format(time.RFC3339), 30 * time.Second, true},
		{now.Add(-time.Minute).Format(time.RFC3339), 0, true},
		{strconv.FormatInt(now.Add(5*time.Second).UnixMilli(), 10), 5 * time.Second, true},
		{strconv.FormatInt(now.Add(7*time.Second).Unix(), 10), 7 * time.Second, true},
		{"", 0, false},
		{"soon", 0, false},
	}
	for _, c := range cases {
		if got, ok := provider.ResetIn(c.value, now); got != c.want || ok != c.ok {
			t.Errorf("%q: %v, %v; want %v, %v", c.value, got, ok, c.want, c.ok)
		}
	}

	header := func(pairs ...string) http.Header {
		h := http.Header{}
		for i := 0; i+1 < len(pairs); i += 2 {
			h.Set(pairs[i], pairs[i+1])
		}
		return h
	}
	// Azure's milliseconds before Retry-After, OpenRouter's reset of a limit hit, and nothing asked by a spend cap that states its windows
	if wait, ok := provider.Wait(header("retry-after-ms", "2000", "Retry-After", "56"), now); wait != 2*time.Second || !ok {
		t.Errorf("retry-after-ms asks %v, %v", wait, ok)
	}
	if wait, ok := provider.Wait(header("Retry-After", "56"), now); wait != 56*time.Second || !ok {
		t.Errorf("Retry-After asks %v, %v", wait, ok)
	}
	reset := strconv.FormatInt(now.Add(9*time.Second).UnixMilli(), 10)
	if wait, ok := provider.Wait(header("X-RateLimit-Limit", "20", "X-RateLimit-Remaining", "0", "X-RateLimit-Reset", reset), now); wait != 9*time.Second ||
		!ok {
		t.Errorf("OpenRouter's reset asks %v, %v", wait, ok)
	}
	spendCap := header("anthropic-ratelimit-tokens-remaining", "0", "anthropic-ratelimit-tokens-reset", now.Add(time.Minute).Format(time.RFC3339))
	if wait, ok := provider.Wait(spendCap, now); ok {
		t.Errorf("an answer that only states its windows asks %v", wait)
	}
	if wait := provider.RetryWait(spendCap, now); wait != time.Minute {
		t.Errorf("the spent window refills in %v", wait)
	}

	// The window spent decides; with none spent, the earliest reset
	openai := header("x-ratelimit-remaining-requests", "0", "x-ratelimit-reset-requests", "1s", "x-ratelimit-remaining-tokens", "149984",
		"x-ratelimit-reset-tokens", "6m0s")
	if wait, ok := provider.Refill(openai, now); wait != time.Second || !ok {
		t.Errorf("OpenAI's spent requests refill in %v, %v", wait, ok)
	}
	openai.Set("x-ratelimit-remaining-requests", "59")
	if wait, ok := provider.Refill(openai, now); wait != time.Second || !ok {
		t.Errorf("with nothing spent, the earliest reset is %v, %v", wait, ok)
	}

	limits := provider.ParseRateLimits(header("anthropic-ratelimit-requests-limit", "4000", "anthropic-ratelimit-requests-remaining", "3999",
		"anthropic-ratelimit-requests-reset", now.Add(time.Second).Format(time.RFC3339), "anthropic-fast-output-tokens-limit", "100000",
		"anthropic-fast-output-tokens-remaining", "90000"), "anthropic", now)
	if limits == nil || len(limits.Buckets) != 2 || limits.Buckets[0].Name != "Requests" || limits.Buckets[0].Reset != 1 ||
		limits.Buckets[1].Name != "Fast output tokens" || limits.Buckets[1].Used() != 10000 {
		t.Fatalf("Anthropic's windows read as %+v", limits)
	}
	if provider.ParseRateLimits(header("Content-Type", "application/json"), "anthropic", now) != nil {
		t.Fatal("an answer with no windows has limits")
	}
	if !provider.LimitHeader("anthropic-priority-input-tokens-reset") || !provider.LimitHeader("Retry-After-Ms") ||
		provider.LimitHeader("x-api-key") {
		t.Fatal("the headers a client may read are not the vendors'")
	}
}
