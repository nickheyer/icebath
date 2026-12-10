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

// A kind whose limits are each model's own
type limited struct{}

func (limited) Specs() []provider.Spec {
	return []provider.Spec{{Name: "limited", DisplayName: "Limited", BaseURL: "https://limited.invalid/v1", Mode: provider.ModeChatCompletions,
		Auth: provider.AuthAPIKey, ModelLimits: true}}
}

// A provider of the kind with two accounts, and the credentials that route its requests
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
	// The provider moves on to its next account once one reaches a limit
	added, _ := providers.Instance(settings, "limited")
	if err := added.Settings.Set(providerconfig.OnExhausted, providerconfig.Rotate); err != nil {
		t.Fatal(err)
	}
	creds := New()
	creds.Keep(cfg)
	creds.Register(Keyed{Provider: "limited"})
	instance, ok := providers.Instance(settings, "limited")
	if !ok || len(instance.Accounts) != 2 {
		t.Fatalf("the provider is %+v", instance)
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
		t.Fatalf("a spent quota moved to %+v, %v", next, ok)
	}
	account := Account{Name: first, Provider: instance, Fields: instance.AccountFields(first)}
	status := creds.Status(account)
	if until := status.Cooled("pro"); until.Before(time.Now().Add(50*time.Minute)) || status.State == Exhausted || !status.Cooled("flash").IsZero() {
		t.Errorf("the account is %+v", status)
	}
	// The model set aside goes out with the other account, and any other model with the first
	if again, err := creds.Route(ctx, instance, "pro", nil); err != nil || again.Account == first {
		t.Errorf("the model set aside went out with %q, %v", again.Account, err)
	}
	if other, err := creds.Route(ctx, instance, "flash", nil); err != nil || other.Account != first {
		t.Errorf("another model went out with %q, %v", other.Account, err)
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
		t.Error("a first rate limit moved on at once")
	}
	account := Account{Name: route.Account, Provider: instance, Fields: instance.AccountFields(route.Account)}
	if !creds.Status(account).Cooled("pro").IsZero() {
		t.Error("a first rate limit set the model aside")
	}
	next, moved := route.Keeper.Recover(ctx, limit)
	if !moved || next.Account == route.Account || creds.Status(account).Cooled("pro").IsZero() {
		t.Errorf("a second rate limit moved to %q, %v", next.Account, moved)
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
		t.Fatalf("entitlement refusal moved to %q, %v", next.Account, moved)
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
