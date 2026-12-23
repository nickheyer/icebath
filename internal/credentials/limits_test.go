package credentials

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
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
	route, err := creds.Route(ctx, instance, "model-a", nil)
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
	if until := status.Cooled("model-a"); until.Before(time.Now().Add(50*time.Minute)) || status.State == Exhausted || !status.Cooled("model-b").IsZero() {
		t.Errorf("unexpected account status: %+v", status)
	}
	// Cooled model routes to the other account; other models still use the first.
	if again, err := creds.Route(ctx, instance, "model-a", nil); err != nil || again.Account == first {
		t.Errorf("cooled model routed to %q, err=%v", again.Account, err)
	}
	if other, err := creds.Route(ctx, instance, "model-b", nil); err != nil || other.Account != first {
		t.Errorf("other model routed to %q instead of %q, err=%v", other.Account, first, err)
	}
}

func TestAModelBillingQuotaSetsOnlyThatModelAsideUnlessAccountWide(t *testing.T) {
	creds, instance := limitedProvider(t)
	ctx := context.Background()
	route, err := creds.Route(ctx, instance, "model-a", nil)
	if err != nil {
		t.Fatal(err)
	}
	first := route.Account
	modelQuota := &provider.APIError{StatusCode: 429, Kind: provider.ErrQuota, Reason: provider.ReasonBilling,
		RetryAfter: time.Hour, Message: "This account's quota for this model is exhausted."}
	next, ok := route.Keeper.Recover(ctx, modelQuota)
	if !ok || next.Account == first {
		t.Fatalf("expected rotation after model quota exhaustion, got %+v, %v", next, ok)
	}
	account := Account{Name: first, Provider: instance, Fields: instance.AccountFields(first)}
	status := creds.Status(account)
	if status.State == Exhausted || status.Cooled("model-a").IsZero() || !status.Cooled("model-b").IsZero() {
		t.Fatalf("expected only model-a cooled on account %q, got %+v", first, status)
	}
	cooldown := status.Cooldowns["model-a"]
	if cooldown.Resets.IsZero() {
		t.Fatalf("expected provider reset time on model-a cooldown, got %+v", cooldown)
	}
	pinned := instance
	pinned.Accounts = []string{first}
	pinned.Account = first
	pinned.Pinned = true
	if _, err := creds.View(pinned, "model-a", "", nil); err == nil ||
		!strings.Contains(err.Error(), "The provider says the limit resets at "+Resets(cooldown.Resets)) {
		t.Fatalf("pinned refusal = %v, want reset time %q", err, Resets(cooldown.Resets))
	}
	if limits := creds.Limits(pinned, []string{"model-a"}); limits.Models["model-a"].Resets.IsZero() {
		t.Fatalf("expected Limits to expose model-a provider reset, got %+v", limits)
	}
	other, err := creds.Route(ctx, instance, "model-b", nil)
	if err != nil || other.Account != first {
		t.Errorf("model-b routed to %q instead of %q, err=%v", other.Account, first, err)
	}
	// Account-wide billing errors still exhaust the entire account across models.
	accountSpent := &provider.APIError{StatusCode: 402, Kind: provider.ErrQuota, Reason: provider.ReasonBilling,
		Code: "insufficient_credits", Message: "Insufficient credits."}
	rotated, ok := other.Keeper.Recover(ctx, accountSpent)
	if !ok || rotated.Account == first {
		t.Fatalf("expected rotation on 402 account-wide billing exhaustion, got %+v, %v", rotated, ok)
	}
	if creds.Status(account).State != Exhausted {
		t.Fatalf("expected account %q exhausted on 402, got %+v", first, creds.Status(account))
	}
}

func TestARateLimitOfAModelIsTriedOnceMoreBeforeItIsSetAside(t *testing.T) {
	creds, instance := limitedProvider(t)
	ctx := context.Background()
	route, err := creds.Route(ctx, instance, "model-a", nil)
	if err != nil {
		t.Fatal(err)
	}
	limit := &provider.APIError{StatusCode: 429, Kind: provider.ErrRateLimit, RetryAfter: 30 * time.Second, Message: "slow down"}
	if _, moved := route.Keeper.Recover(ctx, limit); moved {
		t.Error("expected first rate limit not to rotate immediately")
	}
	account := Account{Name: route.Account, Provider: instance, Fields: instance.AccountFields(route.Account)}
	if !creds.Status(account).Cooled("model-a").IsZero() {
		t.Error("expected first rate limit not to cool model")
	}
	next, moved := route.Keeper.Recover(ctx, limit)
	if !moved || next.Account == route.Account || creds.Status(account).Cooled("model-a").IsZero() {
		t.Errorf("expected second rate limit to rotate and cool model, got %q, %v", next.Account, moved)
	}
}

func TestModelEntitlementDenialDoesNotBenchEntireAccount(t *testing.T) {
	creds, instance := limitedProvider(t)
	ctx := context.Background()
	route, err := creds.Route(ctx, instance, "model-a", nil)
	if err != nil {
		t.Fatal(err)
	}
	first := route.Account
	denied := &provider.APIError{StatusCode: 403, Kind: provider.ErrModelNotFound, Reason: provider.ReasonEntitlement,
		Message: "Your subscription does not include model model-a"}
	next, moved := route.Keeper.Recover(ctx, denied)
	if !moved || next.Account == first {
		t.Fatalf("expected entitlement refusal to rotate, got %q, %v", next.Account, moved)
	}
	account := Account{Name: first, Provider: instance, Fields: instance.AccountFields(first)}
	status := creds.Status(account)
	if status.State == Exhausted {
		t.Fatalf("model-specific entitlement refusal benched entire account: %+v", status)
	}
	if status.Cooled("model-a").IsZero() {
		t.Fatalf("expected denied model 'model-a' to be cooled on account %q", first)
	}
	// Requests for the denied model skip the first account, while other models still use it.
	if again, err := creds.Route(ctx, instance, "model-a", nil); err != nil || again.Account == first {
		t.Errorf("denied model 'model-a' routed to %q, %v", again.Account, err)
	}
	if other, err := creds.Route(ctx, instance, "model-b", nil); err != nil || other.Account != first {
		t.Errorf("other model 'model-b' routed to %q instead of %q, %v", other.Account, first, err)
	}
}

// rotatingSpec and rotatingSource exercise cross-process pending rotation storage when Account.Rewrite fails.
type rotatingSpec struct{}

func (rotatingSpec) Specs() []provider.Spec {
	return []provider.Spec{{
		Name:        "rotating",
		DisplayName: "Rotating",
		BaseURL:     "https://rotating.invalid/v1",
		Mode:        provider.ModeChatCompletions,
		Auth:        provider.AuthOAuth,
		Account: []config.Setting{
			{Key: "access_token", Title: "Access token", Secret: true},
			{Key: "refresh_token", Title: "Refresh token", Secret: true},
			{Key: "token_expires", Title: "Expires", Default: 0},
		},
	}}
}

type rotatingSource struct {
	renews int
}

func (s *rotatingSource) Credential(account Account) (Credential, bool) {
	if account.Spec() != "rotating" || account.Name == "" {
		return Credential{}, false
	}
	token := strings.TrimSpace(account.Fields.GetString("access_token"))
	if token == "" {
		return Credential{}, false
	}
	return Credential{APIKey: token, Auth: provider.AuthOAuth, Origin: Saved,
		Expires: time.UnixMilli(int64(account.Fields.GetInt("token_expires")))}, true
}

func (s *rotatingSource) Due(account Account) bool {
	if account.Spec() != "rotating" || account.Name == "" || account.Fields.GetString("refresh_token") == "" {
		return false
	}
	return time.Now().UnixMilli() >= int64(account.Fields.GetInt("token_expires"))
}

func (s *rotatingSource) Rotates(account Account) bool {
	return account.Spec() == "rotating" && account.Name != "" && account.Fields.GetString("refresh_token") != ""
}

func (s *rotatingSource) Renew(_ context.Context, account Account) (bool, error) {
	if account.Spec() != "rotating" || account.Name == "" {
		return false, nil
	}
	refresh := strings.TrimSpace(account.Fields.GetString("refresh_token"))
	if refresh == "" {
		return false, nil
	}
	s.renews++
	if refresh != "refresh-1" {
		return true, Failed("rotating", "invalid_grant", "Spent refresh token reused.", true, nil)
	}
	return true, account.Rewrite(map[string]any{
		"access_token":  "access-2",
		"refresh_token": "refresh-2",
		"token_expires": time.Now().Add(time.Hour).UnixMilli(),
	})
}

func TestRotatedRefreshTokenSurvivesFailedSaveAcrossRegistries(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	root := filepath.Join(dir, "icebath")

	setup := func() (*config.Config, *provider.Provider, *Credentials, *rotatingSource, provider.Instance) {
		cfg := config.New(root)
		providers := provider.New(cfg)
		providers.Register(rotatingSpec{})
		if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := cfg.Use("default"); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { cfg.Close() })
		creds := New()
		creds.Keep(cfg)
		src := &rotatingSource{}
		creds.Register(src)
		instance, _ := providers.Instance(cfg.In("default"), "rotating")
		return cfg, providers, creds, src, instance
	}

	cfg1, providers1, creds1, src1, _ := setup()
	settings1 := cfg1.In("default")
	if _, err := providers1.Add(settings1, "rotating", "", "", ""); err != nil {
		t.Fatal(err)
	}
	name, err := providers1.Connect(settings1, "rotating", "", "main", "", map[string]any{
		"access_token":  "access-1",
		"refresh_token": "refresh-1",
		"token_expires": time.Now().Add(-time.Minute).UnixMilli(),
	})
	if err != nil {
		t.Fatal(err)
	}
	instance1, ok := providers1.Instance(settings1, "rotating")
	if !ok {
		t.Fatal("missing rotating provider instance")
	}
	account1 := Of(instance1, name)

	// Force Account.Rewrite to fail while state/pending-rotations.json remains writable.
	lockDir := fsx.LockPath(filepath.Join(cfg1.ProfileDir("default"), "config.yaml"))
	_ = os.Remove(lockDir)
	if err := os.MkdirAll(lockDir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(lockDir) })
	if err := creds1.Refresh(context.Background(), account1, false); err == nil {
		t.Fatal("expected first Refresh to fail when config lock path is blocked")
	}
	if src1.renews != 1 {
		t.Fatalf("first registry renews = %d, want 1", src1.renews)
	}

	// A second Registry on the same profile directory reads the rotated token immediately without reusing the spent refresh token.
	cfg2, _, creds2, src2, instance2 := setup()
	account2 := Of(instance2, name)
	got, ok := creds2.Credential(account2)
	if !ok || got.APIKey != "access-2" {
		t.Fatalf("second registry Credential() = (%+v, %v), want APIKey %q", got, ok, "access-2")
	}

	// Once config writes recover, Refresh flushes pending tokens to config without calling Renew again.
	if err := os.Remove(lockDir); err != nil {
		t.Fatal(err)
	}
	if err := creds2.Refresh(context.Background(), account2, false); err != nil {
		t.Fatalf("second registry Refresh() error = %v", err)
	}
	if src2.renews != 0 {
		t.Fatalf("second registry renews = %d, want 0", src2.renews)
	}
	if err := cfg2.Load(); err != nil {
		t.Fatal(err)
	}
	if stored := cfg2.In("default").GetString("providers.rotating.accounts." + name + ".refresh_token"); stored != "refresh-2" {
		t.Fatalf("persisted refresh_token = %q, want %q", stored, "refresh-2")
	}
}

func TestPendingRotationMergesAcrossMultipleRefreshesAndGlobalSections(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	root := filepath.Join(dir, "icebath")

	cfg := config.New(root)
	providers := provider.New(cfg)
	providers.Register(rotatingSpec{})
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	settings := cfg.In("default")
	if _, err := providers.Add(settings, "rotating", "", "", ""); err != nil {
		t.Fatal(err)
	}
	name, err := providers.Connect(settings, "rotating", "", "main", "", map[string]any{
		"access_token":  "access-1",
		"refresh_token": "refresh-1",
		"token_expires": time.Now().Add(-time.Minute).UnixMilli(),
	})
	if err != nil {
		t.Fatal(err)
	}
	creds := New()
	creds.Keep(cfg)
	creds.Register(&rotatingSource{})
	instance, _ := providers.Instance(settings, "rotating")
	account := Of(instance, name)
	account.pool = creds.pool
	account.rotates = true

	// Block config.yaml saves while pending-rotations.json stays writable.
	lockDir := fsx.LockPath(filepath.Join(cfg.ProfileDir("default"), "config.yaml"))
	_ = os.Remove(lockDir)
	if err := os.MkdirAll(lockDir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(lockDir) })

	// First failed save rotates both access_token and refresh_token.
	if err := account.Rewrite(map[string]any{
		"access_token":  "access-2",
		"refresh_token": "refresh-2",
	}); err == nil {
		t.Fatal("first Rewrite unexpectedly succeeded with locked config")
	}
	// Second failed save rotates only access_token (common OAuth response when refresh_token does not rotate).
	if err := account.Rewrite(map[string]any{
		"access_token": "access-3",
	}); err == nil {
		t.Fatal("second Rewrite unexpectedly succeeded with locked config")
	}

	// Overlay and flush must retain BOTH access-3 AND refresh-2 from the first rotation.
	if err := os.Remove(lockDir); err != nil {
		t.Fatal(err)
	}
	creds.flushPending(account)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	acctView := cfg.In("default").View("providers.rotating.accounts." + name)
	if got := acctView.GetString("access_token"); got != "access-3" {
		t.Fatalf("flushed access_token = %q, want access-3", got)
	}
	if got := acctView.GetString("refresh_token"); got != "refresh-2" {
		t.Fatalf("flushed refresh_token = %q, want refresh-2 (lost by second partial refresh)", got)
	}

	// A global section is stored once for every profile, so what a failed save leaves pending for it is kept where every profile reads
	// it: one profile's failed rotation shows through another profile at once, and flushes from there.
	cfg.Register(config.Sections{{Key: "sharedauth", Global: true, Title: "Shared Auth", Settings: []config.Setting{
		{Key: "sharedauth.token_expires", Title: "Expires", Default: 0},
	}}})
	if err := os.MkdirAll(cfg.ProfileDir("work"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set("sharedauth.token_expires", 1); err != nil {
		t.Fatal(err)
	}
	shared := func(profile string) Account {
		held := Account{Name: "shared", Provider: instance, Fields: cfg.In(profile).View("sharedauth")}
		held.pool, held.rotates = creds.pool, true
		return held
	}
	if scope := pendingScope(shared("work").Fields); scope != globalPending ||
		creds.pool.pendingPath(scope) != filepath.Join(cfg.Dir(), "state", pendingFile) {
		t.Fatalf("a global section keeps its pending rotations in scope %q at %q, want the store every profile shares", scope,
			creds.pool.pendingPath(scope))
	}
	sharedLock := fsx.LockPath(filepath.Join(cfg.Dir(), "config.yaml"))
	_ = os.Remove(sharedLock)
	if err := os.MkdirAll(sharedLock, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sharedLock) })
	const expires = int64(4102444800000)
	if err := shared("default").Rewrite(map[string]any{"token_expires": expires}); err == nil {
		t.Fatal("Rewrite of a global section unexpectedly succeeded with the shared config locked")
	}
	if got := creds.pendingFields(shared("work"))["token_expires"]; got != expires {
		t.Fatalf("pending token_expires read through another profile = %v, want %d", got, expires)
	}
	for _, profile := range []string{"default", "work"} {
		if own := creds.pool.readPending(profile).Accounts; len(own) != 0 {
			t.Fatalf("profile %s keeps pending rotations of a global section in its own store: %v", profile, own)
		}
	}
	if err := os.Remove(sharedLock); err != nil {
		t.Fatal(err)
	}
	creds.flushPending(shared("work"))
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if got := cfg.In("default").View("sharedauth").GetInt("token_expires"); int64(got) != expires {
		t.Fatalf("flushed token_expires read through the first profile = %d, want %d", got, expires)
	}
	if left := creds.pool.readPending(globalPending).Accounts; len(left) != 0 {
		t.Fatalf("flushed pending rotations stayed in the shared store: %v", left)
	}

	// An account that is gone from config by the time its rotation is flushed takes the pending rotation with it.
	gone := Of(instance, "gone")
	gone.pool, gone.rotates = creds.pool, true
	if err := creds.pool.savePending(pendingScope(gone.Fields), ledgerKey(instance.ID, gone.Name), gone.Fields,
		pendingEntry{Fields: map[string]any{"access_token": "access-9"}}); err != nil {
		t.Fatal(err)
	}
	creds.flushPending(gone)
	if left := creds.pool.readPending("default").Accounts; len(left) != 0 {
		t.Fatalf("the pending rotation of an account that is gone stayed in the store: %v", left)
	}
}
