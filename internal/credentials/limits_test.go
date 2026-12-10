package credentials

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
)

// limited is a test provider spec with per-model rate limits.
type limited struct{}

func (limited) Specs() []provider.Spec {
	return []provider.Spec{{Name: "limited", DisplayName: "Limited", BaseURL: "https://limited.invalid/v1", Mode: provider.ModeChatCompletions,
		Auth: provider.AuthAPIKey, ModelLimits: true}}
}

// limitedProvider creates a test provider with two rotating accounts.
func limitedProvider(t *testing.T) (*Credentials, provider.Instance) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	cfg := config.New(filepath.Join(dir, "icebath"))
	providers := provider.New(cfg)
	providers.Register(limited{})
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	settings := cfg.In("default")
	if _, err := providers.Add(settings, "limited", "", "", ""); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"key-a", "key-b"} {
		if _, err := providers.Connect(settings, "limited", "", key, "", map[string]any{providerconfig.APIKeyField: key}); err != nil {
			t.Fatal(err)
		}
	}
	// Rotate to the next account when one hits a limit.
	added, _ := providers.Instance(settings, "limited")
	if err := added.Settings.Set(providerconfig.OnExhausted, providerconfig.Rotate); err != nil {
		t.Fatal(err)
	}
	creds := New()
	creds.Keep(cfg)
	creds.Register(Keyed{Provider: "limited"})
	instance, ok := providers.Instance(settings, "limited")
	if !ok || len(instance.Accounts) != 2 {
		t.Fatalf("unexpected provider state: %+v", instance)
	}
	return creds, instance
}

func TestAModelLimitSetsOnlyThatModelAsideOnTheAccount(t *testing.T) {
	creds, instance := limitedProvider(t)
	ctx := context.Background()
	route, err := creds.Route(ctx, instance, "pro", nil)
	if err != nil {
		t.Fatal(err)
	}
	first := route.Account
	spent := &provider.APIError{StatusCode: 429, Kind: provider.ErrQuota, RetryAfter: time.Hour, Message: "quota used up"}
	next, ok := route.Keeper.Recover(ctx, spent)
	if !ok || next.Account == first || next.APIKey == route.APIKey {
		t.Fatalf("expected rotation after quota exhaustion, got %+v, %v", next, ok)
	}
	account := Account{Name: first, Provider: instance, Fields: instance.AccountFields(first)}
	status := creds.Status(account)
	if until := status.Cooled("pro"); until.Before(time.Now().Add(50*time.Minute)) || status.State == Exhausted || !status.Cooled("flash").IsZero() {
		t.Errorf("unexpected account status: %+v", status)
	}
	// Cooled model routes to the other account; other models still use the first.
	if again, err := creds.Route(ctx, instance, "pro", nil); err != nil || again.Account == first {
		t.Errorf("cooled model routed to %q, err=%v", again.Account, err)
	}
	if other, err := creds.Route(ctx, instance, "flash", nil); err != nil || other.Account != first {
		t.Errorf("other model routed to %q instead of %q, err=%v", other.Account, first, err)
	}
}

func TestARateLimitOfAModelIsTriedOnceMoreBeforeItIsSetAside(t *testing.T) {
	creds, instance := limitedProvider(t)
	ctx := context.Background()
	route, err := creds.Route(ctx, instance, "pro", nil)
	if err != nil {
		t.Fatal(err)
	}
	limit := &provider.APIError{StatusCode: 429, Kind: provider.ErrRateLimit, RetryAfter: 30 * time.Second, Message: "slow down"}
	if _, moved := route.Keeper.Recover(ctx, limit); moved {
		t.Error("expected first rate limit not to rotate immediately")
	}
	account := Account{Name: route.Account, Provider: instance, Fields: instance.AccountFields(route.Account)}
	if !creds.Status(account).Cooled("pro").IsZero() {
		t.Error("expected first rate limit not to cool model")
	}
	next, moved := route.Keeper.Recover(ctx, limit)
	if !moved || next.Account == route.Account || creds.Status(account).Cooled("pro").IsZero() {
		t.Errorf("expected second rate limit to rotate and cool model, got %q, %v", next.Account, moved)
	}
}

func TestModelEntitlementDenialDoesNotBenchEntireAccount(t *testing.T) {
	creds, instance := limitedProvider(t)
	ctx := context.Background()
	route, err := creds.Route(ctx, instance, "pro", nil)
	if err != nil {
		t.Fatal(err)
	}
	first := route.Account
	denied := &provider.APIError{StatusCode: 403, Kind: provider.ErrModelNotFound, Reason: provider.ReasonEntitlement,
		Message: "Your subscription does not include model pro"}
	next, moved := route.Keeper.Recover(ctx, denied)
	if !moved || next.Account == first {
		t.Fatalf("expected entitlement refusal to rotate, got %q, %v", next.Account, moved)
	}
	account := Account{Name: first, Provider: instance, Fields: instance.AccountFields(first)}
	status := creds.Status(account)
	if status.State == Exhausted {
		t.Fatalf("model-specific entitlement refusal benched entire account: %+v", status)
	}
	if status.Cooled("pro").IsZero() {
		t.Fatalf("expected denied model 'pro' to be cooled on account %q", first)
	}
	// Requests for the denied model skip the first account, while other models still use it.
	if again, err := creds.Route(ctx, instance, "pro", nil); err != nil || again.Account == first {
		t.Errorf("denied model 'pro' routed to %q, %v", again.Account, err)
	}
	if other, err := creds.Route(ctx, instance, "flash", nil); err != nil || other.Account != first {
		t.Errorf("other model 'flash' routed to %q instead of %q, %v", other.Account, first, err)
	}
}
