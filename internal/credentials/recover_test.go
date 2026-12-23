package credentials

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
)

// pooled is a test provider spec with account-wide limits.
type pooled struct{}

func (pooled) Specs() []provider.Spec {
	return []provider.Spec{{Name: "pooled", DisplayName: "Pooled", BaseURL: "https://pooled.invalid/v1", Mode: provider.ModeChatCompletions,
		Auth: provider.AuthAPIKey}}
}

// pooledProvider creates a rotating test provider with one account per key and returns the registry, instance, and profile dir.
func pooledProvider(t *testing.T, keys ...string) (*Credentials, provider.Instance, string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	cfg := config.New(filepath.Join(dir, "icebath"))
	providers := provider.New(cfg)
	providers.Register(pooled{})
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	settings := cfg.In("default")
	if _, err := providers.Add(settings, "pooled", "", "", ""); err != nil {
		t.Fatal(err)
	}
	for i, key := range keys {
		title := "Account " + strconv.Itoa(i+1)
		if _, err := providers.Connect(settings, "pooled", "", title, "", map[string]any{providerconfig.APIKeyField: key}); err != nil {
			t.Fatal(err)
		}
	}
	added, _ := providers.Instance(settings, "pooled")
	if err := added.Settings.Set(providerconfig.OnExhausted, providerconfig.Rotate); err != nil {
		t.Fatal(err)
	}
	creds := New()
	creds.Keep(cfg)
	creds.Register(Keyed{Provider: "pooled"})
	t.Cleanup(func() { creds.Close() })
	instance, ok := providers.Instance(settings, "pooled")
	if !ok || len(instance.Accounts) != len(keys) {
		t.Fatalf("unexpected provider state: %+v", instance)
	}
	return creds, instance, cfg.ProfileDir("default")
}

// Synthetic keys that do not match standard credential shapes, testing pool-specific redaction.
const (
	keyAlpha = "acme-alpha-0001"
	keyBeta  = "acme-beta-0002"
	keyGamma = "acme-gamma-0003"
)

// benchOf returns the account's status and computed cooldown duration.
func benchOf(t *testing.T, creds *Credentials, instance provider.Instance, name string) (Status, time.Duration) {
	t.Helper()
	status := creds.Status(Of(instance, name))
	if status.State != Exhausted {
		return status, 0
	}
	return status, status.Until(creds.sole(instance)).Sub(status.At)
}

// resetAll clears all cooldowns, strikes, and refusals on instance's accounts.
func resetAll(t *testing.T, creds *Credentials, instance provider.Instance) {
	t.Helper()
	for _, name := range instance.Accounts {
		if _, err := creds.Reset(Of(instance, name)); err != nil {
			t.Fatal(err)
		}
		if status := creds.Status(Of(instance, name)); status.State != "" || len(status.Cooldowns) > 0 || status.Strikes > 0 {
			t.Fatalf("account %q was not cleared: %+v", name, status)
		}
	}
}

// lasts reports whether got is within 5 seconds of want.
func lasts(got, want time.Duration) bool {
	return got > want-5*time.Second && got < want+5*time.Second
}

// watch captures a start timestamp to bound elapsed duration checks.
type watch time.Time

func watching() watch { return watch(time.Now()) }

// spans reports whether got is at least want and within elapsed test time.
func (w watch) spans(got, want time.Duration) bool {
	return got >= want && got <= want+time.Since(time.Time(w))
}

// left reports whether time.Until(until) is within elapsed test time of want.
func (w watch) left(until time.Time, want time.Duration) bool {
	got := time.Until(until)
	return got <= want && got >= want-time.Since(time.Time(w))
}

// TestARefusalBenchesTheAccountByWhatItSays verifies cooldown durations, rotation, and non-credential passthrough by refusal reason.
func TestARefusalBenchesTheAccountByWhatItSays(t *testing.T) {
	cases := []struct {
		name    string
		failure *provider.APIError
		// Failure count before rotation; transient limits retry once first.
		tries   int
		moves   bool
		verdict provider.Reason
		kind    string
		bench   time.Duration
	}{
		{"402 spent account", &provider.APIError{StatusCode: 402, Reason: provider.ReasonBilling, Hints: provider.Hints{Rotate: true,
			Fallback: true}, Message: "Insufficient credits."}, 1, true, provider.ReasonBilling, CooldownQuota, time.Hour},
		{"429 quota wall", &provider.APIError{StatusCode: 429, Reason: provider.ReasonBilling, Spent: true,
			Message: "Monthly quota reached."}, 1, true, provider.ReasonBilling, CooldownQuota, time.Hour},
		{"unverified billing verdict", &provider.APIError{StatusCode: 400, Reason: provider.ReasonBilling,
			Unverified: true, Message: "You're out of extra usage."}, 1, true, provider.ReasonBilling, "", time.Minute},
		{"rate limit with 2h RetryAfter", &provider.APIError{StatusCode: 429, Reason: provider.ReasonRateLimit,
			RetryAfter: 2 * time.Hour, Message: "Rate limit exceeded."}, 1, true, provider.ReasonRateLimit, CooldownWindow, 2 * time.Hour},
		{"rate limit with 8h reset in text", &provider.APIError{StatusCode: 429, Reason: provider.ReasonRateLimit,
			Message: "usage limit reached, resets in 8 hours"}, 1, true, provider.ReasonRateLimit, CooldownWindow, 8 * time.Hour},
		{"spent allowance without reset", &provider.APIError{StatusCode: 429, Reason: provider.ReasonRateLimit, Spent: true,
			Code: "usage_limit_reached", Message: "The usage limit has been reached"}, 1, true, provider.ReasonRateLimit, CooldownQuota,
			time.Hour},
		{"transient throttle", &provider.APIError{StatusCode: 429, Reason: provider.ReasonRateLimit,
			Message: "Rate limit exceeded."}, 2, true, provider.ReasonRateLimit, CooldownTransient, 30 * time.Second},
		{"throttle with open windows", &provider.APIError{StatusCode: 429, Reason: provider.ReasonRateLimit,
			WindowOpen: true, Message: "Rate limit exceeded."}, 2, true, provider.ReasonRateLimit, CooldownTransient, 30 * time.Second},
		{"revoked key", &provider.APIError{StatusCode: 401, Reason: provider.ReasonAuth, Code: "token_revoked",
			Message: "The token was revoked."}, 1, true, provider.ReasonAuth, "", 0},
		{"overload", &provider.APIError{StatusCode: 529, Reason: provider.ReasonOverloaded, Message: "Overloaded"}, 1, false, "", "", 0},
		{"upstream rate limit", &provider.APIError{StatusCode: 429, Reason: provider.ReasonUpstreamRateLimit,
			Upstream: "Upstream-A", Message: "Provider returned error"}, 1, false, "", "", 0},
		{"region blocked", &provider.APIError{StatusCode: 403, Reason: provider.ReasonRegionBlocked, Message: "Not in your region."}, 1, false,
			"", "", 0},
		{"policy blocked", &provider.APIError{StatusCode: 403, Reason: provider.ReasonPolicyBlocked, Message: "Not allowed."}, 1, false, "", "",
			0},
		{"hook disables rotation on 402", &provider.APIError{StatusCode: 402, Reason: provider.ReasonBilling,
			Rotate: new(false), Message: "Insufficient credits."}, 1, false, "", "", 0},
		{"hook forces rotation on 500", &provider.APIError{StatusCode: 500, Reason: provider.ReasonServerError,
			Rotate: new(true), Message: "Internal Server Error"}, 1, true, provider.ReasonServerError, "", time.Hour},
	}
	creds, instance, _ := pooledProvider(t, keyAlpha, keyBeta)
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			resetAll(t, creds, instance)
			ctx := context.Background()
			route, err := creds.Route(ctx, instance, "", nil)
			if err != nil {
				t.Fatal(err)
			}
			var next provider.Route
			moved := false
			w := watching()
			for try := 1; try <= c.tries; try++ {
				next, moved = route.Keeper.Recover(ctx, c.failure)
				if try < c.tries && moved {
					t.Fatalf("attempt %d rotated unexpectedly", try)
				}
			}
			if moved != c.moves || moved && (next.Account == route.Account || next.APIKey == route.APIKey) {
				t.Fatalf("moved to %q (moved=%v), want moved=%v", next.Account, moved, c.moves)
			}
			status, bench := benchOf(t, creds, instance, route.Account)
			if c.verdict == "" {
				if status.State != "" || len(status.Cooldowns) > 0 {
					t.Errorf("non-credential failure benched account: %+v", status)
				}
				return
			}
			if status.Verdict != c.verdict || status.Kind != c.kind || status.Code != c.failure.StatusCode {
				t.Errorf("benched as %s %q with %d, want %s %q", status.Verdict, status.Kind, status.Code, c.verdict, c.kind)
			}
			if c.bench == 0 {
				if status.State != Dead {
					t.Errorf("permanently refused credential state = %q, want %q", status.State, Dead)
				}
				return
			}
			if !w.spans(bench, c.bench) {
				t.Errorf("cooldown = %s, want >= %s", bench, c.bench)
			}
			if c.failure.Unverified != status.Unverified {
				t.Errorf("Unverified = %v, want %v", status.Unverified, c.failure.Unverified)
			}
		})
	}
}

// TestAReasonLessRefusedKeyIsBenchedNotKilled verifies that an auth error without a terminal code enters a 5-minute cooldown instead of Dead.
func TestAReasonLessRefusedKeyIsBenchedNotKilled(t *testing.T) {
	creds, instance, _ := pooledProvider(t, keyAlpha, keyBeta)
	ctx := context.Background()
	route, err := creds.Route(ctx, instance, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	refused := &provider.APIError{StatusCode: 401, Reason: provider.ReasonAuth, Hints: provider.Hints{Rotate: true, Fallback: true},
		Message: "Unauthorized"}
	if next, moved := route.Keeper.Recover(ctx, refused); !moved || next.Account == route.Account {
		t.Fatalf("refused key moved to %q, moved=%v", next.Account, moved)
	}
	status, bench := benchOf(t, creds, instance, route.Account)
	if status.State != Exhausted || status.Code != 401 || !lasts(bench, 5*time.Minute) {
		t.Errorf("status = %q for %s, want exhausted for 5m", status.State, bench)
	}
	if state, _ := creds.State(Of(instance, route.Account)); state == Gone {
		t.Error("401 without terminal code should not mark account dead")
	}
}

// TestARefusalForGoodStaysAndItsCauseIsMasked verifies permanent refusals persist across routes and redact echoed API keys.
func TestARefusalForGoodStaysAndItsCauseIsMasked(t *testing.T) {
	creds, instance, profile := pooledProvider(t, keyAlpha, keyBeta)
	ctx := context.Background()
	route, err := creds.Route(ctx, instance, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	used := route.APIKey
	refused := &provider.APIError{StatusCode: 401, Reason: provider.ReasonAuth, Code: "invalid_api_key",
		Message: "Incorrect API key provided: " + used + ". You can find your API key in your account settings."}
	if _, moved := route.Keeper.Recover(ctx, refused); !moved {
		t.Fatal("expected rotation on permanently refused key")
	}
	account := Of(instance, route.Account)
	status := creds.Status(account)
	if status.State != Dead || !status.Until(false).IsZero() {
		t.Fatalf("unexpected dead status: %+v", status)
	}
	if strings.Contains(status.Message, used) || strings.Contains(status.Reason, used) {
		t.Errorf("status leaked key: %q %q", status.Reason, status.Message)
	}
	if !strings.HasPrefix(status.Message, "Incorrect API key provided:") {
		t.Errorf("unexpected masked message: %q", status.Message)
	}
	raw, err := os.ReadFile(filepath.Join(profile, "state", ledgerFile))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), used) {
		t.Error("ledger on disk leaked refused key")
	}
	if state, _ := creds.State(account); state != Gone {
		t.Errorf("state = %q, want %q", state, Gone)
	}
	for range 3 {
		again, err := creds.Route(ctx, instance, "", nil)
		if err != nil || again.Account == route.Account {
			t.Fatalf("routed to dead account %q, err=%v", again.Account, err)
		}
	}
}

// TestAccountsThatShareTheRefusedKeyAreBenchedTogether verifies that sibling accounts sharing a key are benched together.
func TestAccountsThatShareTheRefusedKeyAreBenchedTogether(t *testing.T) {
	creds, instance, _ := pooledProvider(t, keyAlpha, keyAlpha, keyBeta)
	ctx := context.Background()
	route, err := creds.Route(ctx, instance, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if route.APIKey != keyAlpha {
		t.Fatalf("first route used %q, want %q", route.APIKey, keyAlpha)
	}
	spent := &provider.APIError{StatusCode: 402, Reason: provider.ReasonBilling, Message: "Insufficient credits."}
	next, moved := route.Keeper.Recover(ctx, spent)
	if !moved || next.APIKey != keyBeta {
		t.Fatalf("rotated to %q (%q), moved=%v", next.Account, next.APIKey, moved)
	}
	for _, name := range instance.Accounts {
		key, _ := creds.Credential(Of(instance, name))
		status := creds.Status(Of(instance, name))
		if benched := status.State == Exhausted; benched != (key.APIKey == keyAlpha) {
			t.Errorf("account %q (%q) state = %q", name, key.APIKey, status.State)
		}
	}
}

// TestASoleAccountIsTriedAgainSoonUnlessItIsSpent verifies 1-minute cooldowns on sole accounts except for verified billing exhaustion.
func TestASoleAccountIsTriedAgainSoonUnlessItIsSpent(t *testing.T) {
	cases := []struct {
		name    string
		failure *provider.APIError
		bench   time.Duration
	}{
		{"spent allowance on 429", &provider.APIError{StatusCode: 429, Reason: provider.ReasonRateLimit, Spent: true,
			Code: "usage_limit_reached", Message: "The usage limit has been reached"}, time.Minute},
		{"server error with hook rotation", &provider.APIError{StatusCode: 503, Reason: provider.ReasonServerError, Rotate: new(true),
			Message: "Service Unavailable"}, time.Minute},
		{"billing verdict on 403", &provider.APIError{StatusCode: 403, Reason: provider.ReasonBilling,
			Message: "Key limit exceeded."}, time.Hour},
		{"402 Payment Required", &provider.APIError{StatusCode: 402, Reason: provider.ReasonBilling, Message: "Payment Required"}, time.Hour},
		{"unverified billing verdict", &provider.APIError{StatusCode: 400, Reason: provider.ReasonBilling,
			Unverified: true, Message: "You're out of extra usage."}, time.Minute},
		{"402 marked unverified", &provider.APIError{StatusCode: 402, Reason: provider.ReasonBilling, Unverified: true,
			Message: "You're out of extra usage."}, time.Hour},
	}
	creds, instance, _ := pooledProvider(t, keyAlpha)
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			resetAll(t, creds, instance)
			ctx := context.Background()
			route, err := creds.Route(ctx, instance, "", nil)
			if err != nil {
				t.Fatal(err)
			}
			w := watching()
			if _, moved := route.Keeper.Recover(ctx, c.failure); moved {
				t.Fatal("sole account should not rotate")
			}
			if _, bench := benchOf(t, creds, instance, route.Account); !w.spans(bench, c.bench) {
				t.Errorf("cooldown = %s, want >= %s", bench, c.bench)
			}
			if state, until := creds.State(Of(instance, route.Account)); state != AtLimit || !w.left(until, c.bench) {
				t.Errorf("state = %q until %s from now", state, time.Until(until))
			}
		})
	}
}

// TestARepeatedThrottleBacksOffLongerThenStartsOver verifies transient strike escalation (30s, 2m, 5m) and 15m quiet reset.
func TestARepeatedThrottleBacksOffLongerThenStartsOver(t *testing.T) {
	creds, instance, _ := pooledProvider(t, keyAlpha, keyBeta)
	account := Of(instance, instance.Accounts[0])
	credential, _ := creds.Credential(account)
	throttle := &provider.APIError{StatusCode: 429, Reason: provider.ReasonRateLimit, Message: "Too many requests"}
	for i, want := range []time.Duration{30 * time.Second, 2 * time.Minute, 5 * time.Minute, 5 * time.Minute} {
		creds.exhaust(instance, account, credential, credential.APIKey, throttle, provider.ReasonRateLimit, false)
		status, bench := benchOf(t, creds, instance, account.Name)
		if status.Kind != CooldownTransient || status.Strikes != i+1 || !lasts(bench, want) {
			t.Fatalf("repeat %d: kind=%q strikes=%d cooldown=%s, want %s", i+1, status.Kind, status.Strikes, bench, want)
		}
	}
	if err := creds.saveWith(account, credential, func(status *Status) { status.Struck = time.Now().Add(-16 * time.Minute) }); err != nil {
		t.Fatal(err)
	}
	creds.exhaust(instance, account, credential, credential.APIKey, throttle, provider.ReasonRateLimit, false)
	if status, bench := benchOf(t, creds, instance, account.Name); status.Strikes != 1 || !lasts(bench, 30*time.Second) {
		t.Errorf("after quiet window: strikes=%d cooldown=%s", status.Strikes, bench)
	}
	if status := creds.Status(account); status.Kind != CooldownTransient {
		t.Errorf("unexpected status kind: %+v", status)
	}
}

// TestAnAccountComesBackWhenItsBenchEnds verifies that an exhausted account becomes routable again once its reset time passes.
func TestAnAccountComesBackWhenItsBenchEnds(t *testing.T) {
	creds, instance, _ := pooledProvider(t, keyAlpha)
	ctx := context.Background()
	route, err := creds.Route(ctx, instance, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	limit := &provider.APIError{StatusCode: 429, Reason: provider.ReasonRateLimit, RetryAfter: 10 * time.Minute,
		Message: "Rate limit exceeded."}
	w := watching()
	route.Keeper.Recover(ctx, limit)
	if _, moved := route.Keeper.Recover(ctx, limit); moved {
		t.Fatal("sole account should not rotate")
	}
	account := Of(instance, route.Account)
	if state, until := creds.State(account); state != AtLimit || !w.left(until, 10*time.Minute) {
		t.Fatalf("state = %q until %s from now", state, time.Until(until))
	}
	if _, err := creds.Route(ctx, instance, "", nil); err == nil {
		t.Fatal("expected route error while sole account is in cooldown")
	}
	credential, _ := creds.Credential(account)
	if err := creds.saveWith(account, credential, func(status *Status) { status.Resets = time.Now().Add(-time.Second) }); err != nil {
		t.Fatal(err)
	}
	if state, _ := creds.State(account); state != Ready {
		t.Errorf("state after reset = %q, want %q", state, Ready)
	}
	again, err := creds.Route(ctx, instance, "", nil)
	if err != nil || again.Account != route.Account {
		t.Errorf("expired cooldown account not selected: %q, err=%v", again.Account, err)
	}
}

// TestAPlanWindowOfTheWholeAccountBenchesEveryModel verifies account-wide windows, per-family windows, transient model cooldowns, and windowCap.
func TestAPlanWindowOfTheWholeAccountBenchesEveryModel(t *testing.T) {
	ctx := context.Background()
	creds, instance := limitedProvider(t)
	t.Run("account-wide window", func(t *testing.T) {
		resetAll(t, creds, instance)
		route, err := creds.Route(ctx, instance, "model-a", nil)
		if err != nil {
			t.Fatal(err)
		}
		window := &provider.APIError{StatusCode: 429, Reason: provider.ReasonRateLimit, RetryAfter: 3 * time.Hour, Window: "five_hour",
			Message: "Rate limit exceeded."}
		w := watching()
		if next, moved := route.Keeper.Recover(ctx, window); !moved || next.Account == route.Account {
			t.Fatalf("window refusal rotated to %q, moved=%v", next.Account, moved)
		}
		status := creds.Status(Of(instance, route.Account))
		if status.State != Exhausted || !w.left(status.Resets, 3*time.Hour) {
			t.Errorf("account-wide window left status %+v", status)
		}
		if other, err := creds.Route(ctx, instance, "model-b", nil); err != nil || other.Account == route.Account {
			t.Errorf("other model routed to benched account %q, err=%v", other.Account, err)
		}
	})
	t.Run("single-family window", func(t *testing.T) {
		resetAll(t, creds, instance)
		route, err := creds.Route(ctx, instance, "model-a", nil)
		if err != nil {
			t.Fatal(err)
		}
		window := &provider.APIError{StatusCode: 429, Reason: provider.ReasonRateLimit, RetryAfter: 3 * time.Hour,
			Window: "seven_day_family", Message: "Rate limit exceeded."}
		w := watching()
		if _, moved := route.Keeper.Recover(ctx, window); !moved {
			t.Fatal("expected plan window refusal to rotate immediately")
		}
		status := creds.Status(Of(instance, route.Account))
		if status.State == Exhausted || !w.left(status.Cooled("model-a"), 3*time.Hour) || !status.Cooled("model-b").IsZero() {
			t.Errorf("single-family window left status %+v", status)
		}
	})
	t.Run("transient model throttle", func(t *testing.T) {
		resetAll(t, creds, instance)
		route, err := creds.Route(ctx, instance, "model-a", nil)
		if err != nil {
			t.Fatal(err)
		}
		throttle := &provider.APIError{StatusCode: 429, Reason: provider.ReasonRateLimit, Message: "Please try again later."}
		w := watching()
		route.Keeper.Recover(ctx, throttle)
		if _, moved := route.Keeper.Recover(ctx, throttle); !moved {
			t.Fatal("expected second throttle to rotate")
		}
		status := creds.Status(Of(instance, route.Account))
		cooldown := status.Cooldowns["model-a"]
		if status.State == Exhausted || cooldown.Kind != CooldownTransient || !w.left(cooldown.Until, 30*time.Second) ||
			status.Strikes != 1 {
			t.Errorf("model throttle left status %+v", status)
		}
	})
	t.Run("far-future reset capped", func(t *testing.T) {
		resetAll(t, creds, instance)
		route, err := creds.Route(ctx, instance, "model-a", nil)
		if err != nil {
			t.Fatal(err)
		}
		far := &provider.APIError{StatusCode: 429, Reason: provider.ReasonRateLimit, RetryAfter: 90 * 24 * time.Hour,
			Message: "Rate limit exceeded."}
		w := watching()
		if _, moved := route.Keeper.Recover(ctx, far); !moved {
			t.Fatal("expected far-future limit to rotate immediately")
		}
		if until := creds.Status(Of(instance, route.Account)).Cooled("model-a"); !w.left(until, 8*24*time.Hour) {
			t.Errorf("far-future reset cooled model for %s", time.Until(until))
		}
	})
}

// TestTheLimitsThePoolReports verifies Limits and Blocked reporting for account-wide exhaustion and per-model cooldowns.
func TestTheLimitsThePoolReports(t *testing.T) {
	ctx := context.Background()
	t.Run("all accounts exhausted", func(t *testing.T) {
		creds, instance, _ := pooledProvider(t, keyAlpha, keyBeta)
		last := ""
		w := watching()
		for i, wait := range []time.Duration{2 * time.Hour, 3 * time.Hour} {
			account := Of(instance, instance.Accounts[i])
			credential, _ := creds.Credential(account)
			limit := &provider.APIError{StatusCode: 429, Reason: provider.ReasonRateLimit, RetryAfter: wait, Message: "Rate limit exceeded."}
			creds.exhaust(instance, account, credential, credential.APIKey, limit, provider.ReasonRateLimit, false)
			last = credential.APIKey
		}
		limits := creds.Limits(instance, []string{"model-a"})
		if !w.left(limits.Account, 2*time.Hour) || len(limits.Models) > 0 {
			t.Errorf("unexpected limits: %+v", limits)
		}
		if until, blocked := creds.Blocked(instance, last, ""); !blocked || !w.left(until, 3*time.Hour) {
			t.Errorf("Blocked = %s, %v", time.Until(until), blocked)
		}
		if _, blocked := creds.Blocked(instance, "acme-unknown-0009", ""); blocked {
			t.Error("unknown key should not be blocked")
		}
	})
	t.Run("model cooled on all accounts", func(t *testing.T) {
		creds, instance := limitedProvider(t)
		w := watching()
		for i, wait := range []time.Duration{2 * time.Hour, time.Hour} {
			account := Of(instance, instance.Accounts[i])
			credential, _ := creds.Credential(account)
			limit := &provider.APIError{StatusCode: 429, Reason: provider.ReasonRateLimit, RetryAfter: wait, Message: "Rate limit exceeded."}
			creds.cool(instance, account, credential, credential.APIKey, "model-a", limit, provider.ReasonRateLimit)
			denied := &provider.APIError{StatusCode: 403, Reason: provider.ReasonEntitlement, Message: "Your plan does not include model model-c"}
			creds.cool(instance, account, credential, credential.APIKey, "model-c", denied, provider.ReasonEntitlement)
		}
		limits := creds.Limits(instance, []string{"model-a", "model-c", "model-b"})
		if !limits.Account.IsZero() || len(limits.Models) != 1 || !w.left(limits.Models["model-a"].Until, time.Hour) ||
			!w.left(limits.Models["model-a"].Resets, time.Hour) {
			t.Errorf("unexpected limits: %+v", limits)
		}
		key, _ := creds.Credential(Of(instance, instance.Accounts[0]))
		if until, blocked := creds.Blocked(instance, key.APIKey, "model-a"); !blocked || !w.left(until, 2*time.Hour) {
			t.Errorf("Blocked(model-a) = %s, %v", time.Until(until), blocked)
		}
		if _, blocked := creds.Blocked(instance, key.APIKey, "model-b"); blocked {
			t.Error("uncooled model model-b should not be blocked")
		}
		if _, err := creds.Route(ctx, instance, "model-b", nil); err != nil {
			t.Errorf("uncooled model model-b failed to route: %v", err)
		}
	})
}
