package provider_test

import (
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// TestResetsOfEveryVendor checks vendor reset formats (OpenAI durations, Azure seconds/ms, Anthropic RFC 3339, OpenRouter epoch ms).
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
	// Azure retry-after-ms takes precedence over Retry-After; OpenRouter uses x-ratelimit-reset; informational windows alone do not trigger Wait.
	if wait, ok := provider.Wait(header("retry-after-ms", "2000", "Retry-After", "56"), now); wait != 2*time.Second || !ok {
		t.Errorf("retry-after-ms Wait = %v, %v", wait, ok)
	}
	if wait, ok := provider.Wait(header("Retry-After", "56"), now); wait != 56*time.Second || !ok {
		t.Errorf("Retry-After Wait = %v, %v", wait, ok)
	}
	reset := strconv.FormatInt(now.Add(9*time.Second).UnixMilli(), 10)
	if wait, ok := provider.Wait(header("X-RateLimit-Limit", "20", "X-RateLimit-Remaining", "0", "X-RateLimit-Reset", reset), now); wait != 9*time.Second ||
		!ok {
		t.Errorf("OpenRouter reset Wait = %v, %v", wait, ok)
	}
	if wait, ok := provider.Wait(header("X-RateLimit-Limit", "20", "X-RateLimit-Remaining", "5", "X-RateLimit-Reset", reset), now); ok {
		t.Errorf("unexhausted x-ratelimit-reset triggered Wait = %v", wait)
	}
	spendCap := header("anthropic-ratelimit-tokens-remaining", "0", "anthropic-ratelimit-tokens-reset", now.Add(time.Minute).Format(time.RFC3339))
	if wait, ok := provider.Wait(spendCap, now); ok {
		t.Errorf("informational window headers unexpectedly triggered Wait = %v", wait)
	}
	if wait, ok := provider.Refill(spendCap, now); wait != time.Minute || !ok {
		t.Errorf("spent window Refill = %v, %v", wait, ok)
	}

	// Exhausted windows take priority; unexhausted windows with remaining > 0 are skipped; omitted remaining counts fall back to earliest reset.
	openai := header("x-ratelimit-remaining-requests", "0", "x-ratelimit-reset-requests", "1s", "x-ratelimit-remaining-tokens", "149984",
		"x-ratelimit-reset-tokens", "6m0s")
	if wait, ok := provider.Refill(openai, now); wait != time.Second || !ok {
		t.Errorf("OpenAI exhausted request Refill = %v, %v", wait, ok)
	}
	openai.Set("x-ratelimit-remaining-requests", "59")
	if wait, ok := provider.Refill(openai, now); wait != 0 || ok {
		t.Errorf("unexhausted Refill = %v, %v; want 0, false", wait, ok)
	}
	openai.Del("x-ratelimit-remaining-requests")
	if wait, ok := provider.Refill(openai, now); wait != time.Second || !ok {
		t.Errorf("earliest Refill = %v, %v", wait, ok)
	}

	limits := provider.ParseRateLimits(header("anthropic-ratelimit-requests-limit", "4000", "anthropic-ratelimit-requests-remaining", "3999",
		"anthropic-ratelimit-requests-reset", now.Add(time.Second).Format(time.RFC3339), "anthropic-fast-output-tokens-limit", "100000",
		"anthropic-fast-output-tokens-remaining", "90000"), "anthropic", now)
	if limits == nil || len(limits.Buckets) != 2 || limits.Buckets[0].Name != "Requests" || limits.Buckets[0].Reset != 1 ||
		limits.Buckets[1].Name != "Fast output tokens" || limits.Buckets[1].Used() != 10000 {
		t.Fatalf("parsed Anthropic limits = %+v", limits)
	}
	if provider.ParseRateLimits(header("Content-Type", "application/json"), "anthropic", now) != nil {
		t.Fatal("expected nil RateLimits when no window headers are present")
	}
	if !provider.LimitHeader("anthropic-priority-input-tokens-reset") || !provider.LimitHeader("Retry-After-Ms") ||
		provider.LimitHeader("x-api-key") {
		t.Fatal("LimitHeader mismatch on vendor headers")
	}
}
