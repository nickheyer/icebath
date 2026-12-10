package credentials

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
)

// A kind whose limits hold the whole account
type pooled struct{}

func (pooled) Specs() []provider.Spec {
	return []provider.Spec{{Name: "pooled", DisplayName: "Pooled", BaseURL: "https://pooled.invalid/v1", Mode: provider.ModeChatCompletions,
		Auth: provider.AuthAPIKey}}
}

// A provider of the kind with one account for each key, that moves on to its next account once one reaches a limit, the credentials that
// route its requests, and the folder of the profile that keeps what they learn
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
		t.Fatalf("the provider is %+v", instance)
	}
	return creds, instance, cfg.ProfileDir("default")
}

// Keys that no credential shape names, so only the pool's own masking hides them
const (
	keyAlpha = "acme-alpha-0001"
	keyBeta  = "acme-beta-0002"
	keyGamma = "acme-gamma-0003"
)

// The bench an account got: its status and how long it lasts from when it began
func benchOf(t *testing.T, creds *Credentials, instance provider.Instance, name string) (Status, time.Duration) {
	t.Helper()
	status := creds.Status(Of(instance, name))
	if status.State != Exhausted {
		return status, 0
	}
	return status, status.Until(creds.sole(instance)).Sub(status.At)
}

// resetAll clears what stands against every account of the provider, so a case starts from accounts nothing ever refused
func resetAll(t *testing.T, creds *Credentials, instance provider.Instance) {
	t.Helper()
	for _, name := range instance.Accounts {
		if _, err := creds.Reset(Of(instance, name)); err != nil {
			t.Fatal(err)
		}
		if status := creds.Status(Of(instance, name)); status.State != "" || len(status.Cooldowns) > 0 || status.Strikes > 0 {
			t.Fatalf("the account %q was not cleared: %+v", name, status)
		}
	}
}

// lasts reports whether a bench sized from its own start by a table of lengths lasts the length wanted, its end and start both read from
// what the pool keeps, so no real time passes between them
func lasts(got, want time.Duration) bool {
	return got > want-5*time.Second && got < want+5*time.Second
}

// watch is real time begun right before an operation, which bounds how far the clock moved while the operation took its moments
type watch time.Time

func watching() watch { return watch(time.Now()) }

// spans reports whether a span between two moments the operation took, the later one set the wanted span ahead, lasts the span: never less,
// and no more than the span with the time the watch has run
func (w watch) spans(got, want time.Duration) bool {
	return got >= want && got <= want+time.Since(time.Time(w))
}

// left reports whether a moment the operation set the wanted span ahead is that span away: never further, and never nearer than the span
// less the time the watch has run, however slow the machine
func (w watch) left(until time.Time, want time.Duration) bool {
	got := time.Until(until)
	return got <= want && got >= want-time.Since(time.Time(w))
}

// Each refusal benches the account it came on by its verdict: a spent account for the long bench, a billing verdict a content filter also
// words for a minute, a limit that states its reset until then, a throttle that names nothing for a short bench on its second refusal,
// and the refusals that are no fault of the credential bench nothing and move nowhere
func TestARefusalBenchesTheAccountByWhatItSays(t *testing.T) {
	cases := []struct {
		name    string
		failure *provider.APIError
		// Refusals the request takes before the pool moves on: a first throttle that names nothing is tried once more in place
		tries   int
		moves   bool
		verdict provider.Reason
		kind    string
		bench   time.Duration
	}{
		{"a 402 spent account", &provider.APIError{StatusCode: 402, Reason: provider.ReasonBilling, Hints: provider.Hints{Rotate: true,
			Fallback: true}, Message: "Insufficient credits."}, 1, true, provider.ReasonBilling, CooldownQuota, time.Hour},
		{"a 429 quota wall", &provider.APIError{StatusCode: 429, Reason: provider.ReasonBilling, Spent: true,
			Message: "Monthly quota reached."}, 1, true, provider.ReasonBilling, CooldownQuota, time.Hour},
		{"a billing verdict a content filter also words", &provider.APIError{StatusCode: 400, Reason: provider.ReasonBilling,
			Unverified: true, Message: "You're out of extra usage."}, 1, true, provider.ReasonBilling, "", time.Minute},
		{"a limit that lifts in two hours", &provider.APIError{StatusCode: 429, Reason: provider.ReasonRateLimit,
			RetryAfter: 2 * time.Hour, Message: "Rate limit exceeded."}, 1, true, provider.ReasonRateLimit, CooldownWindow, 2 * time.Hour},
		{"a limit whose reset only its words name", &provider.APIError{StatusCode: 429, Reason: provider.ReasonRateLimit,
			Message: "usage limit reached, resets in 8 hours"}, 1, true, provider.ReasonRateLimit, CooldownWindow, 8 * time.Hour},
		{"a spent allowance that names no reset", &provider.APIError{StatusCode: 429, Reason: provider.ReasonRateLimit, Spent: true,
			Code: "usage_limit_reached", Message: "The usage limit has been reached"}, 1, true, provider.ReasonRateLimit, CooldownQuota,
			time.Hour},
		{"a throttle that names nothing", &provider.APIError{StatusCode: 429, Reason: provider.ReasonRateLimit,
			Message: "Rate limit exceeded."}, 2, true, provider.ReasonRateLimit, CooldownTransient, 30 * time.Second},
		{"a throttle while the account's windows stand open", &provider.APIError{StatusCode: 429, Reason: provider.ReasonRateLimit,
			WindowOpen: true, Message: "Rate limit exceeded."}, 2, true, provider.ReasonRateLimit, CooldownTransient, 30 * time.Second},
		{"a revoked key", &provider.APIError{StatusCode: 401, Reason: provider.ReasonAuth, Code: "token_revoked",
			Message: "The token was revoked."}, 1, true, provider.ReasonAuth, "", 0},
		{"an overload", &provider.APIError{StatusCode: 529, Reason: provider.ReasonOverloaded, Message: "Overloaded"}, 1, false, "", "", 0},
		{"an aggregator's upstream limit", &provider.APIError{StatusCode: 429, Reason: provider.ReasonUpstreamRateLimit,
			Upstream: "Upstream-A", Message: "Provider returned error"}, 1, false, "", "", 0},
		{"a region", &provider.APIError{StatusCode: 403, Reason: provider.ReasonRegionBlocked, Message: "Not in your region."}, 1, false,
			"", "", 0},
		{"a policy", &provider.APIError{StatusCode: 403, Reason: provider.ReasonPolicyBlocked, Message: "Not allowed."}, 1, false, "", "",
			0},
		{"a hook that keeps the account on a spent one", &provider.APIError{StatusCode: 402, Reason: provider.ReasonBilling,
			Rotate: new(false), Message: "Insufficient credits."}, 1, false, "", "", 0},
		{"a hook that moves past the account on a server error", &provider.APIError{StatusCode: 500, Reason: provider.ReasonServerError,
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
					t.Fatalf("refusal %d moved on at once", try)
				}
			}
			if moved != c.moves || moved && (next.Account == route.Account || next.APIKey == route.APIKey) {
				t.Fatalf("moved to %q (%v), want a move %v", next.Account, moved, c.moves)
			}
			status, bench := benchOf(t, creds, instance, route.Account)
			if c.verdict == "" {
				if status.State != "" || len(status.Cooldowns) > 0 {
					t.Errorf("a refusal that is no fault of the credential benched it: %+v", status)
				}
				return
			}
			if status.Verdict != c.verdict || status.Kind != c.kind || status.Code != c.failure.StatusCode {
				t.Errorf("benched as %s %q with %d, want %s %q", status.Verdict, status.Kind, status.Code, c.verdict, c.kind)
			}
			if c.bench == 0 {
				if status.State != Dead {
					t.Errorf("a credential refused for good is %q", status.State)
				}
				return
			}
			if !w.spans(bench, c.bench) {
				t.Errorf("benched for %s, want %s", bench, c.bench)
			}
			if c.failure.Unverified != status.Unverified {
				t.Errorf("unverified %v kept as %v", c.failure.Unverified, status.Unverified)
			}
		})
	}
}

// A sign-in refused with no reason may be a passing glitch, so the account is benched for five minutes and comes back, as a refusal for
// good it is not: only a reason that names the credential gone keeps it out until it is signed in again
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
		t.Fatalf("a refused key moved to %q, %v", next.Account, moved)
	}
	status, bench := benchOf(t, creds, instance, route.Account)
	if status.State != Exhausted || status.Code != 401 || !lasts(bench, 5*time.Minute) {
		t.Errorf("a refused key with no reason is %q for %s, want exhausted for 5m", status.State, bench)
	}
	if state, _ := creds.State(Of(instance, route.Account)); state == Gone {
		t.Error("a refused key with no reason lists as gone for good")
	}
}

// A credential refused for good stays out however long passes, until the account holds another; a key a refusal named for good is masked
// wherever the pool keeps or shows what the provider said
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
		t.Fatal("a key refused for good did not move on")
	}
	account := Of(instance, route.Account)
	status := creds.Status(account)
	if status.State != Dead || !status.Until(false).IsZero() {
		t.Fatalf("a key refused for good is %+v", status)
	}
	if strings.Contains(status.Message, used) || strings.Contains(status.Reason, used) {
		t.Errorf("the kept cause shows the key: %q %q", status.Reason, status.Message)
	}
	if !strings.HasPrefix(status.Message, "Incorrect API key provided:") {
		t.Errorf("the kept cause lost its words: %q", status.Message)
	}
	raw, err := os.ReadFile(filepath.Join(profile, "state", ledgerFile))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), used) {
		t.Error("the ledger on disk holds the refused key")
	}
	if state, _ := creds.State(account); state != Gone {
		t.Errorf("a key refused for good lists as %q", state)
	}
	for range 3 {
		again, err := creds.Route(ctx, instance, "", nil)
		if err != nil || again.Account == route.Account {
			t.Fatalf("a request went out with %q, %v", again.Account, err)
		}
	}
}

// Every account that carries the refused key is benched with it, so the pool never hands the spent key back under another name
func TestAccountsThatShareTheRefusedKeyAreBenchedTogether(t *testing.T) {
	creds, instance, _ := pooledProvider(t, keyAlpha, keyAlpha, keyBeta)
	ctx := context.Background()
	route, err := creds.Route(ctx, instance, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if route.APIKey != keyAlpha {
		t.Fatalf("the first request went out with %q", route.APIKey)
	}
	spent := &provider.APIError{StatusCode: 402, Reason: provider.ReasonBilling, Message: "Insufficient credits."}
	next, moved := route.Keeper.Recover(ctx, spent)
	if !moved || next.APIKey != keyBeta {
		t.Fatalf("a spent key moved to %q (%q), %v", next.Account, next.APIKey, moved)
	}
	for _, name := range instance.Accounts {
		key, _ := creds.Credential(Of(instance, name))
		status := creds.Status(Of(instance, name))
		if benched := status.State == Exhausted; benched != (key.APIKey == keyAlpha) {
			t.Errorf("the account %q with %q is %q", name, key.APIKey, status.State)
		}
	}
}

// With nothing else to move to, a throttle or a refusal of the account's access waits a minute, never the hour; a spent account and a 402
// keep the full bench
func TestASoleAccountIsTriedAgainSoonUnlessItIsSpent(t *testing.T) {
	cases := []struct {
		name    string
		failure *provider.APIError
		bench   time.Duration
	}{
		{"a spent allowance on a 429", &provider.APIError{StatusCode: 429, Reason: provider.ReasonRateLimit, Spent: true,
			Code: "usage_limit_reached", Message: "The usage limit has been reached"}, time.Minute},
		{"a server error a hook moves past", &provider.APIError{StatusCode: 503, Reason: provider.ReasonServerError, Rotate: new(true),
			Message: "Service Unavailable"}, time.Minute},
		{"a billing verdict on a 403", &provider.APIError{StatusCode: 403, Reason: provider.ReasonBilling,
			Message: "Key limit exceeded."}, time.Hour},
		{"a 402", &provider.APIError{StatusCode: 402, Reason: provider.ReasonBilling, Message: "Payment Required"}, time.Hour},
		{"a billing verdict a content filter also words", &provider.APIError{StatusCode: 400, Reason: provider.ReasonBilling,
			Unverified: true, Message: "You're out of extra usage."}, time.Minute},
		{"a 402 marked unverified", &provider.APIError{StatusCode: 402, Reason: provider.ReasonBilling, Unverified: true,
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
				t.Fatal("a sole account moved somewhere")
			}
			if _, bench := benchOf(t, creds, instance, route.Account); !w.spans(bench, c.bench) {
				t.Errorf("benched for %s, want %s", bench, c.bench)
			}
			if state, until := creds.State(Of(instance, route.Account)); state != AtLimit || !w.left(until, c.bench) {
				t.Errorf("lists as %q until %s from now", state, time.Until(until))
			}
		})
	}
}

// A throttle that names nothing benches the key 30 seconds, then 2 minutes, then 5 minutes for each repeat, and a key quiet for 15
// minutes starts from the first again
func TestARepeatedThrottleBacksOffLongerThenStartsOver(t *testing.T) {
	creds, instance, _ := pooledProvider(t, keyAlpha, keyBeta)
	account := Of(instance, instance.Accounts[0])
	credential, _ := creds.Credential(account)
	throttle := &provider.APIError{StatusCode: 429, Reason: provider.ReasonRateLimit, Message: "Too many requests"}
	for i, want := range []time.Duration{30 * time.Second, 2 * time.Minute, 5 * time.Minute, 5 * time.Minute} {
		creds.exhaust(instance, account, credential, credential.APIKey, throttle, provider.ReasonRateLimit, false)
		status, bench := benchOf(t, creds, instance, account.Name)
		if status.Kind != CooldownTransient || status.Strikes != i+1 || !lasts(bench, want) {
			t.Fatalf("repeat %d benched %q strike %d for %s, want %s", i+1, status.Kind, status.Strikes, bench, want)
		}
	}
	if err := creds.saveWith(account, credential, func(status *Status) { status.Struck = time.Now().Add(-16 * time.Minute) }); err != nil {
		t.Fatal(err)
	}
	creds.exhaust(instance, account, credential, credential.APIKey, throttle, provider.ReasonRateLimit, false)
	if status, bench := benchOf(t, creds, instance, account.Name); status.Strikes != 1 || !lasts(bench, 30*time.Second) {
		t.Errorf("a key quiet for 15 minutes benched strike %d for %s", status.Strikes, bench)
	}
	if status := creds.Status(account); status.Kind != CooldownTransient {
		t.Errorf("the kind that sizes the bench was not kept: %+v", status)
	}
}

// An account benched until a moment comes back once the moment passes, and the pool takes it again. The bench is ten minutes, which no
// slowness of the machine runs through, and its end is moved into the past as the clock would move past it, never waited for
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
		t.Fatal("a sole account moved somewhere")
	}
	account := Of(instance, route.Account)
	if state, until := creds.State(account); state != AtLimit || !w.left(until, 10*time.Minute) {
		t.Fatalf("a benched account lists as %q until %s from now", state, time.Until(until))
	}
	if _, err := creds.Route(ctx, instance, "", nil); err == nil {
		t.Fatal("a request went out with an account still benched")
	}
	credential, _ := creds.Credential(account)
	if err := creds.saveWith(account, credential, func(status *Status) { status.Resets = time.Now().Add(-time.Second) }); err != nil {
		t.Fatal(err)
	}
	if state, _ := creds.State(account); state != Ready {
		t.Errorf("an account whose bench ended lists as %q", state)
	}
	again, err := creds.Route(ctx, instance, "", nil)
	if err != nil || again.Account != route.Account {
		t.Errorf("the account whose bench ended was not taken again: %q, %v", again.Account, err)
	}
}

// A kind whose limits are each model's own sets the model alone aside on a throttle, for the short bench a throttle earns, unless a plan
// window that holds the whole account refused it: then the whole account is benched, as the window holds every model. A window stated
// months out sets the model aside no longer than a week and a day
func TestAPlanWindowOfTheWholeAccountBenchesEveryModel(t *testing.T) {
	ctx := context.Background()
	creds, instance := limitedProvider(t)
	t.Run("a window of the whole account", func(t *testing.T) {
		resetAll(t, creds, instance)
		route, err := creds.Route(ctx, instance, "pro", nil)
		if err != nil {
			t.Fatal(err)
		}
		window := &provider.APIError{StatusCode: 429, Reason: provider.ReasonRateLimit, RetryAfter: 3 * time.Hour, Window: "five_hour",
			Message: "Rate limit exceeded."}
		w := watching()
		if next, moved := route.Keeper.Recover(ctx, window); !moved || next.Account == route.Account {
			t.Fatalf("a refusal of a plan window moved to %q, %v", next.Account, moved)
		}
		status := creds.Status(Of(instance, route.Account))
		if status.State != Exhausted || !w.left(status.Resets, 3*time.Hour) {
			t.Errorf("a window of the whole account left the account %+v", status)
		}
		if other, err := creds.Route(ctx, instance, "flash", nil); err != nil || other.Account == route.Account {
			t.Errorf("another model went out with the benched account %q, %v", other.Account, err)
		}
	})
	t.Run("a window of one family", func(t *testing.T) {
		resetAll(t, creds, instance)
		route, err := creds.Route(ctx, instance, "pro", nil)
		if err != nil {
			t.Fatal(err)
		}
		window := &provider.APIError{StatusCode: 429, Reason: provider.ReasonRateLimit, RetryAfter: 3 * time.Hour,
			Window: "seven_day_family", Message: "Rate limit exceeded."}
		w := watching()
		if _, moved := route.Keeper.Recover(ctx, window); !moved {
			t.Fatal("a refusal of a plan window was tried once more in place")
		}
		status := creds.Status(Of(instance, route.Account))
		if status.State == Exhausted || !w.left(status.Cooled("pro"), 3*time.Hour) || !status.Cooled("flash").IsZero() {
			t.Errorf("a window of one family left the account %+v", status)
		}
	})
	t.Run("a throttle that names nothing", func(t *testing.T) {
		resetAll(t, creds, instance)
		route, err := creds.Route(ctx, instance, "pro", nil)
		if err != nil {
			t.Fatal(err)
		}
		throttle := &provider.APIError{StatusCode: 429, Reason: provider.ReasonRateLimit, Message: "Please try again later."}
		w := watching()
		route.Keeper.Recover(ctx, throttle)
		if _, moved := route.Keeper.Recover(ctx, throttle); !moved {
			t.Fatal("a second throttle did not move on")
		}
		status := creds.Status(Of(instance, route.Account))
		cooldown := status.Cooldowns["pro"]
		if status.State == Exhausted || cooldown.Kind != CooldownTransient || !w.left(cooldown.Until, 30*time.Second) ||
			status.Strikes != 1 {
			t.Errorf("a throttle of one model left the account %+v", status)
		}
	})
	t.Run("a reset months out", func(t *testing.T) {
		resetAll(t, creds, instance)
		route, err := creds.Route(ctx, instance, "pro", nil)
		if err != nil {
			t.Fatal(err)
		}
		far := &provider.APIError{StatusCode: 429, Reason: provider.ReasonRateLimit, RetryAfter: 90 * 24 * time.Hour,
			Message: "Rate limit exceeded."}
		w := watching()
		if _, moved := route.Keeper.Recover(ctx, far); !moved {
			t.Fatal("a limit that lifts months out was tried once more in place")
		}
		if until := creds.Status(Of(instance, route.Account)).Cooled("pro"); !w.left(until, 8*24*time.Hour) {
			t.Errorf("a reset months out set the model aside for %s", time.Until(until))
		}
	})
}

// What the pool says of the limits of a provider's accounts and of a key taken outside it: every account benched as a whole until the
// first frees, a model every usable account sets aside until the first frees it, a model a plan leaves out never a limit that lifts, and a
// key no account carries never held back
func TestTheLimitsThePoolReports(t *testing.T) {
	ctx := context.Background()
	t.Run("every account benched", func(t *testing.T) {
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
		limits := creds.Limits(instance, []string{"pro"})
		if !w.left(limits.Account, 2*time.Hour) || len(limits.Models) > 0 {
			t.Errorf("two benched accounts report %+v", limits)
		}
		if until, blocked := creds.Blocked(instance, last, ""); !blocked || !w.left(until, 3*time.Hour) {
			t.Errorf("a key benched for a 429 is held back until %s, %v", time.Until(until), blocked)
		}
		if _, blocked := creds.Blocked(instance, "acme-unknown-0009", ""); blocked {
			t.Error("a key no account carries was held back")
		}
	})
	t.Run("a model every account sets aside", func(t *testing.T) {
		creds, instance := limitedProvider(t)
		w := watching()
		for i, wait := range []time.Duration{2 * time.Hour, time.Hour} {
			account := Of(instance, instance.Accounts[i])
			credential, _ := creds.Credential(account)
			limit := &provider.APIError{StatusCode: 429, Reason: provider.ReasonRateLimit, RetryAfter: wait, Message: "Rate limit exceeded."}
			creds.cool(instance, account, credential, credential.APIKey, "pro", limit, provider.ReasonRateLimit)
			denied := &provider.APIError{StatusCode: 403, Reason: provider.ReasonEntitlement, Message: "Your plan does not include model max"}
			creds.cool(instance, account, credential, credential.APIKey, "max", denied, provider.ReasonEntitlement)
		}
		limits := creds.Limits(instance, []string{"pro", "max", "flash"})
		if !limits.Account.IsZero() || len(limits.Models) != 1 || !w.left(limits.Models["pro"], time.Hour) {
			t.Errorf("a model set aside on every account reports %+v", limits)
		}
		key, _ := creds.Credential(Of(instance, instance.Accounts[0]))
		if until, blocked := creds.Blocked(instance, key.APIKey, "pro"); !blocked || !w.left(until, 2*time.Hour) {
			t.Errorf("a key whose model is set aside is held back until %s, %v", time.Until(until), blocked)
		}
		if _, blocked := creds.Blocked(instance, key.APIKey, "flash"); blocked {
			t.Error("a key was held back for a model nothing sets aside")
		}
		if _, err := creds.Route(ctx, instance, "flash", nil); err != nil {
			t.Errorf("a model nothing sets aside could not go out: %v", err)
		}
	})
}
