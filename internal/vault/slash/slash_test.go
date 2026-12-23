package slash

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/status"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/internal/vault"
	vaultconfig "github.com/lotekrelay/icebath/v2/internal/vault/config"
	vaultserver "github.com/lotekrelay/icebath/v2/internal/vault/server"
	vaultstatus "github.com/lotekrelay/icebath/v2/internal/vault/status"
)

// locker is a test password manager that has to be unlocked and holds no item.
type locker struct{}

func (locker) Ready() bool                                              { return false }
func (locker) Unlock(context.Context, string) (string, error)           { return "a-session", nil }
func (locker) Items(context.Context, string) ([]vault.Item, error)      { return nil, nil }
func (locker) Password(context.Context, string, string) (string, error) { return "", vault.ErrLocked }
func (locker) OTP(context.Context, string, string) (string, bool)       { return "", false }

// fixture is /vault over a settings folder of its own with the test password manager keeper.
type fixture struct {
	cfg     *config.Config
	vault   *vault.Vault
	command slash.Command
}

func compose(t *testing.T) fixture {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(filepath.Join(dir, "icebath"))
	host := vault.New(cfg)
	cfg.Register(config.Sections{{Key: vaultconfig.Key + ".keeper", Parent: vaultconfig.Key, Title: "Keeper", Settings: []config.Setting{
		{Key: vaultconfig.Of("keeper", vaultconfig.Enabled), Title: "Accounts", Default: true},
	}}})
	host.Register(vault.Backends{{Name: "keeper", Title: "Keeper", Installed: func(*config.Config) bool { return true },
		Open: func(*config.Config) vault.Manager { return locker{} }}})
	su := status.New(cfg)
	var registry slash.Registry
	Register(&registry, vaultserver.Register(server.New(cfg), cfg, host), vaultstatus.Register(su, host))
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	for _, command := range registry.Commands(cfg) {
		if command.Name == "vault" {
			return fixture{cfg: cfg, vault: host, command: command}
		}
	}
	t.Fatal("/vault is not registered")
	return fixture{}
}

// run sends /vault with argument as the caller in ctx.
func (f fixture) run(ctx context.Context, argument string) (string, error) {
	return f.command.Run(ctx, &slash.Call{Argument: argument, Config: f.cfg, Platform: "tui"})
}

// must sends /vault with argument and fails the test when it is refused.
func (f fixture) must(t *testing.T, argument string) string {
	t.Helper()
	said, err := f.run(context.Background(), argument)
	if err != nil {
		t.Fatalf("/vault %s: %v", argument, err)
	}
	return said
}

// TestVaultItemsAreListedAddedChangedAndRemoved verifies /vault list, add, item, change and remove: an address is added in chat with
// its fields, an account or a card is not, a field that holds no secret is changed and a secret one is refused, and an item is
// removed for good.
func TestVaultItemsAreListedAddedChangedAndRemoved(t *testing.T) {
	f := compose(t)
	if said := f.must(t, "list"); !strings.HasPrefix(said, "The vault holds no item.") {
		t.Fatalf("/vault list = %q", said)
	}
	said := f.must(t, `add address Home https://shop.example.com address_line1="1 Main St" city=Springfield postal_code=12345 country=US`)
	if !strings.HasPrefix(said, "Saved Home, an address for https://shop.example.com, as vault_") {
		t.Fatalf("/vault add address = %q", said)
	}
	for _, refused := range []string{"add login GitHub https://github.com", "add card Visa https://shop.example.com"} {
		if _, err := f.run(context.Background(), refused); err == nil || !strings.Contains(err.Error(), "never typed in chat") {
			t.Fatalf("/vault %s = %v, want a refusal", refused, err)
		}
	}
	if said := f.must(t, "add address Home https://shop.example.com cvc=123"); !strings.Contains(said, "is not a field") {
		t.Fatalf("/vault add with an unknown field = %q, want a usage answer", said)
	}
	items, err := f.vault.Store(f.cfg).Items()
	if err != nil || len(items) != 1 {
		t.Fatalf("items = %v, %v; want the address", items, err)
	}
	handle := items[0].ID
	if said := f.must(t, "list"); !strings.Contains(said, "`"+handle+"` Home: Address, https://shop.example.com") {
		t.Fatalf("/vault list = %q", said)
	}
	if said := f.must(t, "item "+handle); !strings.Contains(said, "- City (city): Springfield") ||
		!strings.Contains(said, "- Address line 2 (address_line2): not set") {
		t.Fatalf("/vault item = %q", said)
	}
	if said := f.must(t, "change "+handle+" name Home address"); said != "Changed the name of Home address." {
		t.Fatalf("/vault change name = %q", said)
	}
	if _, err := f.run(context.Background(), "change "+handle+" site shop.example.com"); err == nil {
		t.Fatal("/vault change site to an address without https:// was not refused")
	}
	login := map[string]string{"identifier_type": "email", "identifier": "me@example.com", "password": "a-password-never-shown"}
	account, err := f.vault.Add(f.cfg, "login", "GitHub", "https://github.com", login)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.run(context.Background(), "change "+account.ID+" password hunter2"); err == nil ||
		!strings.Contains(err.Error(), "never typed in chat") {
		t.Fatalf("/vault change password = %v, want a refusal", err)
	}
	if said := f.must(t, "change "+account.ID+" identifier_type username"); !strings.Contains(said, "signs in with") {
		t.Fatalf("/vault change identifier_type = %q", said)
	}
	if said := f.must(t, "remove "+handle); !strings.HasPrefix(said, "Removed Home address from the vault.") {
		t.Fatalf("/vault remove = %q", said)
	}
	if said := f.must(t, "remove "+handle); !strings.Contains(said, "No vault item has the handle") {
		t.Fatalf("/vault remove again = %q", said)
	}
}

// TestVaultManagersAreTurnedLockedAndNeverUnlockedInChat verifies /vault managers, on, off and lock, and that /vault unlock asks for no
// master password in chat.
func TestVaultManagersAreTurnedLockedAndNeverUnlockedInChat(t *testing.T) {
	f := compose(t)
	if said := f.must(t, "managers"); !strings.Contains(said, "- Keeper (keeper): In use, locked.") {
		t.Fatalf("/vault managers = %q", said)
	}
	if said := f.must(t, "off Keeper"); !strings.HasPrefix(said, "Keeper is off and locked.") {
		t.Fatalf("/vault off Keeper = %q", said)
	}
	if f.cfg.GetBool(vaultconfig.Of("keeper", vaultconfig.Enabled)) {
		t.Fatal("/vault off left the password manager on")
	}
	if said := f.must(t, "on keeper"); !strings.HasPrefix(said, "Keeper is in use.") {
		t.Fatalf("/vault on keeper = %q", said)
	}
	if said := f.must(t, "keeper"); !strings.Contains(said, "- Keeper (keeper)") {
		t.Fatalf("/vault keeper = %q, want the password manager", said)
	}
	if said := f.must(t, "lock keeper"); !strings.HasPrefix(said, "Keeper is locked.") {
		t.Fatalf("/vault lock keeper = %q", said)
	}
	if said := f.must(t, "lock"); !strings.HasPrefix(said, "Every password manager is locked.") {
		t.Fatalf("/vault lock = %q", said)
	}
	if _, err := f.run(context.Background(), "unlock keeper"); err == nil || !strings.Contains(err.Error(), "never typed in chat") {
		t.Fatalf("/vault unlock = %v, want a refusal", err)
	}
	if _, err := f.run(context.Background(), "on nothing"); err == nil {
		t.Fatal("/vault on of an unknown password manager was not refused")
	}
}

// TestVaultKeySaysAndMovesTheKey verifies that /vault key says where the key is and where it can move, and /vault key move moves it.
func TestVaultKeySaysAndMovesTheKey(t *testing.T) {
	f := compose(t)
	if said := f.must(t, "key"); !strings.Contains(said, "There is no vault key yet") || !strings.Contains(said, "/vault key move keychain") {
		t.Fatalf("/vault key = %q", said)
	}
	if said := f.must(t, "key move file"); !strings.Contains(said, "There is no vault key yet") {
		t.Fatalf("/vault key move file = %q", said)
	}
	if said := f.must(t, "key move drawer"); !strings.Contains(said, "keychain or file") {
		t.Fatalf("/vault key move drawer = %q, want a usage answer", said)
	}
}

// TestVaultRefusesWhatChangesSignInsToAGuardedSender verifies that turning a password manager on and moving the key are refused in a
// chat that limits its commands and to a sender who may not lower a protection, while listing still answers.
func TestVaultRefusesWhatChangesSignInsToAGuardedSender(t *testing.T) {
	f := compose(t)
	guarded := tools.WithGuard(context.Background(), "This session answers everyone in this chat.")
	for _, argument := range []string{"on keeper", "key move keychain"} {
		if _, err := f.run(guarded, argument); err == nil || !strings.Contains(err.Error(), "answers everyone") {
			t.Fatalf("/vault %s from a guarded sender = %v, want the guard's reason", argument, err)
		}
		limited := &slash.Call{Argument: argument, Config: f.cfg, Platform: "tui", Commands: []string{"vault"}}
		if _, err := f.command.Run(context.Background(), limited); err == nil ||
			!strings.Contains(err.Error(), "changes what the agent may sign in with, so it runs only from an icebath client.") {
			t.Fatalf("/vault %s in a limited chat = %v, want a refusal", argument, err)
		}
	}
	if _, err := f.run(guarded, "list"); err != nil {
		t.Fatalf("/vault list from a guarded sender = %v", err)
	}
	if said := f.must(t, "help"); !strings.Contains(said, "key move keychain|file") {
		t.Fatalf("/vault help = %q", said)
	}
}
