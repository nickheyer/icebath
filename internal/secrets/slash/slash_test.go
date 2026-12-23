package slash

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/secrets"
	secretsconfig "github.com/lotekrelay/icebath/v2/internal/secrets/config"
	secretsserver "github.com/lotekrelay/icebath/v2/internal/secrets/server"
	secretsstatus "github.com/lotekrelay/icebath/v2/internal/secrets/status"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/status"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// keeper is a mapped test store whose references under keeper://vault/found hold a value.
type keeper struct{}

func (keeper) Spec() secrets.Spec {
	return secrets.Spec{Name: "keeper", Label: "Keeper", Short: "Keeper", Shape: secrets.Mapped, Scheme: "keeper",
		Example: "keeper://vault/key", TokenSetting: "token_env", TokenEnv: "SLASH_TEST_KEEPER_TOKEN"}
}

func (keeper) Fetch(_ context.Context, f secrets.Fetch) secrets.Result {
	found := map[string]string{}
	table, _ := f.Config.Get(secretsconfig.Of("keeper", secretsconfig.Env)).(map[string]any)
	for variable, reference := range table {
		if text, _ := reference.(string); strings.HasPrefix(text, "keeper://vault/found") {
			found[variable] = "a-value-never-shown"
		}
	}
	return secrets.Result{Secrets: found}
}

func (keeper) Describe(context.Context, secrets.Fetch) []secrets.Fact {
	return []secrets.Fact{{Label: "Vault", Value: "the test vault"}}
}

// drawer is a bulk test store that holds one secret.
type drawer struct{}

func (drawer) Spec() secrets.Spec {
	return secrets.Spec{Name: "drawer", Label: "Drawer", Short: "Drawer", Shape: secrets.Bulk}
}

func (drawer) Fetch(context.Context, secrets.Fetch) secrets.Result {
	return secrets.Result{Secrets: map[string]string{"SLASH_TEST_DRAWER_KEY": "a-value-never-shown"}}
}

// fixture is /secrets over a settings folder of its own with the stores keeper and drawer.
type fixture struct {
	cfg     *config.Config
	host    *secrets.Secrets
	command slash.Command
}

func compose(t *testing.T) fixture {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(filepath.Join(dir, "icebath"))
	host := secrets.New(cfg)
	cfg.Register(config.Sections{
		{Key: secretsconfig.Section("keeper"), Parent: secretsconfig.Key, Title: "Keeper", Settings: []config.Setting{
			{Key: secretsconfig.Of("keeper", secretsconfig.Enabled), Title: "Load", Default: false},
			{Key: secretsconfig.Of("keeper", "token_env"), Title: "Token", Default: "SLASH_TEST_KEEPER_TOKEN"},
			{Key: secretsconfig.Of("keeper", secretsconfig.Env), Title: "Variables", Default: map[string]any{},
				Entry: &config.Entry{Noun: "variable", Fields: []config.Setting{{Title: "Reference", Default: ""}}}},
		}},
		{Key: secretsconfig.Section("drawer"), Parent: secretsconfig.Key, Title: "Drawer", Settings: []config.Setting{
			{Key: secretsconfig.Of("drawer", secretsconfig.Enabled), Title: "Load", Default: false},
		}},
	})
	host.Register(secrets.Sources{keeper{}, drawer{}})
	srv := server.New(cfg)
	su := status.New(cfg)
	var registry slash.Registry
	Register(&registry, secretsserver.Register(srv, cfg, host), secretsstatus.Register(su, host))
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	for _, command := range registry.Commands(cfg) {
		if command.Name == "secrets" {
			return fixture{cfg: cfg, host: host, command: command}
		}
	}
	t.Fatal("/secrets is not registered")
	return fixture{}
}

// run sends /secrets with argument as the caller in ctx and returns the call, so a test can read what it asked the client for.
func (f fixture) run(ctx context.Context, argument string) (string, *slash.Call, error) {
	call := &slash.Call{Argument: argument, Config: f.cfg, Platform: "tui"}
	said, err := f.command.Run(ctx, call)
	return said, call, err
}

// must sends /secrets with argument and fails the test when it is refused.
func (f fixture) must(t *testing.T, argument string) string {
	t.Helper()
	said, _, err := f.run(context.Background(), argument)
	if err != nil {
		t.Fatalf("/secrets %s: %v", argument, err)
	}
	return said
}

// TestSecretsBareAndHelpAnswerForAClientWithoutAView verifies that the bare /secrets answers with the stores that are on and asks the
// client for its view, and that /secrets help says every verb.
func TestSecretsBareAndHelpAnswerForAClientWithoutAView(t *testing.T) {
	f := compose(t)
	said, call, err := f.run(context.Background(), "")
	if err != nil || !strings.Contains(said, "None enabled") {
		t.Fatalf("/secrets = %q, %v; want the stores that are on, none", said, err)
	}
	if call.UiAction == nil || call.UiAction.Target != "secrets" {
		t.Fatalf("/secrets asked the client for %v, want the secrets view", call.UiAction)
	}
	help := f.must(t, "help")
	for _, verb := range []string{"status", "reload", "on <store>", "order", "set <store>", "rename", "remove", "sync", "forget"} {
		if !strings.Contains(help, verb) {
			t.Fatalf("/secrets help does not say %q:\n%s", verb, help)
		}
	}
}

// TestSecretsStatusSaysEveryStoreOrOne verifies that /secrets status says every store with its state, what it says about itself and its
// mappings, that it says one store when named by name or label, and that it refuses a store that does not exist.
func TestSecretsStatusSaysEveryStoreOrOne(t *testing.T) {
	f := compose(t)
	if err := f.host.Bind(f.cfg, "keeper", "SLASH_TEST_API_KEY", "keeper://vault/found"); err != nil {
		t.Fatal(err)
	}
	all := f.must(t, "status")
	for _, want := range []string{"**Keeper** (keeper): Off", "**Drawer** (drawer): Off", "- Vault: the test vault",
		"- SLASH_TEST_API_KEY from keeper://vault/found", "- Token: SLASH_TEST_KEEPER_TOKEN, not set"} {
		if !strings.Contains(all, want) {
			t.Fatalf("/secrets status does not say %q:\n%s", want, all)
		}
	}
	one := f.must(t, "status Keeper")
	if !strings.Contains(one, "**Keeper**") || strings.Contains(one, "**Drawer**") {
		t.Fatalf("/secrets status Keeper =\n%s\nwant Keeper alone", one)
	}
	if _, _, err := f.run(context.Background(), "status vault9"); err == nil || !strings.Contains(err.Error(), "keeper") {
		t.Fatalf("/secrets status vault9 = %v, want a refusal naming the stores", err)
	}
	if said := f.must(t, "drawer"); !strings.Contains(said, "**Drawer**") {
		t.Fatalf("/secrets drawer = %q, want the status of Drawer", said)
	}
}

// TestSecretsReloadLoadsAgain verifies that /secrets reload loads the stores again and says them.
func TestSecretsReloadLoadsAgain(t *testing.T) {
	f := compose(t)
	if said := f.must(t, "reload"); !strings.HasPrefix(said, "Loaded every store again.") || !strings.Contains(said, "**Keeper**") {
		t.Fatalf("/secrets reload = %q", said)
	}
	if _, _, err := f.run(context.Background(), "reload now"); err != nil {
		t.Fatalf("/secrets reload now = %v, want a usage answer", err)
	}
}

// TestSecretsOnAndOffTurnAStore verifies that /secrets on and off turn a store on and off, by name or label.
func TestSecretsOnAndOffTurnAStore(t *testing.T) {
	f := compose(t)
	if said := f.must(t, "on Drawer"); !strings.HasPrefix(said, "Drawer is on") {
		t.Fatalf("/secrets on Drawer = %q", said)
	}
	if !f.host.Enabled(f.cfg, "drawer") {
		t.Fatal("/secrets on drawer left the store off")
	}
	if said := f.must(t, "off drawer"); !strings.HasPrefix(said, "Drawer is off.") {
		t.Fatalf("/secrets off drawer = %q", said)
	}
	if f.host.Enabled(f.cfg, "drawer") {
		t.Fatal("/secrets off drawer left the store on")
	}
}

// TestSecretsOrderSaysAndChangesTheOrder verifies that /secrets order says the order stores are asked in and, with names, writes it.
func TestSecretsOrderSaysAndChangesTheOrder(t *testing.T) {
	f := compose(t)
	if said := f.must(t, "order"); !strings.Contains(said, "Keeper and Drawer") {
		t.Fatalf("/secrets order = %q", said)
	}
	if said := f.must(t, "order drawer keeper"); !strings.HasPrefix(said, "Stores are asked in this order:") {
		t.Fatalf("/secrets order drawer keeper = %q", said)
	}
	if got := f.cfg.GetStringSlice(secretsconfig.Sources); strings.Join(got, ",") != "drawer,keeper" {
		t.Fatalf("secrets.sources = %v, want drawer, keeper", got)
	}
	if _, _, err := f.run(context.Background(), "order drawer drawer"); err == nil {
		t.Fatal("/secrets order drawer drawer was not refused")
	}
}

// TestSecretsSetRenameAndRemoveMapVariables verifies that /secrets set maps a variable after checking its reference, rename renames it
// keeping the reference as written and refusing a name the store maps, and remove unmaps it and refuses a variable it does not map.
func TestSecretsSetRenameAndRemoveMapVariables(t *testing.T) {
	t.Setenv("SLASH_TEST_VAULT", "vault")
	f := compose(t)
	if said := f.must(t, "set keeper SLASH_TEST_API_KEY keeper://${SLASH_TEST_VAULT}/found"); !strings.Contains(said, "SLASH_TEST_API_KEY") {
		t.Fatalf("/secrets set = %q", said)
	}
	if got := f.host.WrittenBindings(f.cfg, "keeper")["SLASH_TEST_API_KEY"]; got != "keeper://${SLASH_TEST_VAULT}/found" {
		t.Fatalf("binding = %q, want the reference as written", got)
	}
	if _, _, err := f.run(context.Background(), "set keeper SLASH_TEST_OTHER vault/found"); err == nil ||
		!strings.Contains(err.Error(), "keeper://") {
		t.Fatalf("/secrets set without the scheme = %v, want a refusal naming keeper://", err)
	}
	if _, _, err := f.run(context.Background(), "set drawer SLASH_TEST_OTHER keeper://vault/found"); err == nil {
		t.Fatal("/secrets set on a bulk store was not refused")
	}
	if err := f.host.Bind(f.cfg, "keeper", "SLASH_TEST_TAKEN", "keeper://vault/taken"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.run(context.Background(), "rename keeper SLASH_TEST_API_KEY SLASH_TEST_TAKEN"); err == nil {
		t.Fatal("/secrets rename onto a mapped variable was not refused")
	}
	if _, _, err := f.run(context.Background(), "rename keeper SLASH_TEST_API_KEY 1BAD"); err == nil {
		t.Fatal("/secrets rename to an invalid name was not refused")
	}
	if said := f.must(t, "rename keeper SLASH_TEST_API_KEY SLASH_TEST_RENAMED"); !strings.Contains(said, "SLASH_TEST_RENAMED") {
		t.Fatalf("/secrets rename = %q", said)
	}
	bindings := f.host.WrittenBindings(f.cfg, "keeper")
	if _, left := bindings["SLASH_TEST_API_KEY"]; left || bindings["SLASH_TEST_RENAMED"] != "keeper://${SLASH_TEST_VAULT}/found" {
		t.Fatalf("bindings after rename = %v, want the reference as written under the new name", bindings)
	}
	if said := f.must(t, "remove keeper SLASH_TEST_RENAMED"); !strings.Contains(said, "no longer fills SLASH_TEST_RENAMED") {
		t.Fatalf("/secrets remove = %q", said)
	}
	if _, _, err := f.run(context.Background(), "remove keeper SLASH_TEST_RENAMED"); err == nil {
		t.Fatal("/secrets remove of a variable the store does not map was not refused")
	}
}

// TestSecretsSyncPreviewsAndApplies verifies that /secrets sync says what a load does with each variable without changing anything,
// that sync apply sets the variables now, and that any other word after the store is refused.
func TestSecretsSyncPreviewsAndApplies(t *testing.T) {
	f := compose(t)
	if err := f.host.Bind(f.cfg, "keeper", "SLASH_TEST_API_KEY", "keeper://vault/found"); err != nil {
		t.Fatal(err)
	}
	if err := f.host.Bind(f.cfg, "keeper", "SLASH_TEST_GONE_KEY", "keeper://vault/gone"); err != nil {
		t.Fatal(err)
	}
	said := f.must(t, "sync keeper")
	for _, want := range []string{"Nothing changed", "- SLASH_TEST_API_KEY: Sets it", "- SLASH_TEST_GONE_KEY: Not found in the store"} {
		if !strings.Contains(said, want) {
			t.Fatalf("/secrets sync keeper does not say %q:\n%s", want, said)
		}
	}
	applied := f.must(t, "sync keeper apply")
	if !strings.Contains(applied, "Keeper set 1 variable in this profile now.") || !strings.Contains(applied, "- SLASH_TEST_API_KEY: Set") {
		t.Fatalf("/secrets sync keeper apply =\n%s", applied)
	}
	if _, _, err := f.run(context.Background(), "sync keeper now"); err != nil {
		t.Fatalf("/secrets sync keeper now = %v, want a usage answer", err)
	}
	if said := f.must(t, "sync drawer"); !strings.Contains(said, "- SLASH_TEST_DRAWER_KEY: Sets it") {
		t.Fatalf("/secrets sync drawer = %q", said)
	}
}

// TestSecretsForgetRemovesTheToken verifies that /secrets forget removes the store's token from the keys file, and refuses when there
// is none.
func TestSecretsForgetRemovesTheToken(t *testing.T) {
	f := compose(t)
	if err := f.cfg.SaveEnv("SLASH_TEST_KEEPER_TOKEN", "a-token-never-shown"); err != nil {
		t.Fatal(err)
	}
	if said := f.must(t, "forget keeper"); !strings.HasPrefix(said, "Removed the Keeper token from your keys file.") {
		t.Fatalf("/secrets forget keeper = %q", said)
	}
	if _, _, err := f.run(context.Background(), "forget keeper"); err == nil {
		t.Fatal("/secrets forget with no token in the keys file was not refused")
	}
	if _, _, err := f.run(context.Background(), "forget drawer"); err == nil {
		t.Fatal("/secrets forget of a store without a token was not refused")
	}
}

// TestSecretsRefusesWhatLoadsSecretsToAGuardedSender verifies that turning a store on, mapping, renaming, reordering and syncing are
// refused in a chat that limits its commands and to a sender who may not lower a protection, while status still answers.
func TestSecretsRefusesWhatLoadsSecretsToAGuardedSender(t *testing.T) {
	f := compose(t)
	if err := f.host.Bind(f.cfg, "keeper", "SLASH_TEST_API_KEY", "keeper://vault/found"); err != nil {
		t.Fatal(err)
	}
	guarded := tools.WithGuard(context.Background(), "This session answers everyone in this chat.")
	for _, argument := range []string{"on keeper", "set keeper SLASH_TEST_NEW keeper://vault/found", "rename keeper SLASH_TEST_API_KEY SLASH_TEST_B",
		"order drawer", "sync keeper", "sync keeper apply"} {
		if _, _, err := f.run(guarded, argument); err == nil || !strings.Contains(err.Error(), "answers everyone") {
			t.Fatalf("/secrets %s from a guarded sender = %v, want the guard's reason", argument, err)
		}
		limited := &slash.Call{Argument: argument, Config: f.cfg, Platform: "tui", Commands: []string{"secrets"}}
		if _, err := f.command.Run(context.Background(), limited); err == nil ||
			!strings.Contains(err.Error(), "changes the secrets loaded into this profile, so it runs only from an icebath client.") {
			t.Fatalf("/secrets %s in a limited chat = %v, want a refusal", argument, err)
		}
	}
	if f.host.Enabled(f.cfg, "keeper") {
		t.Fatal("a refused /secrets on turned the store on")
	}
	if _, _, err := f.run(guarded, "status"); err != nil {
		t.Fatalf("/secrets status from a guarded sender = %v", err)
	}
}
