package slash

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	onepasswordconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/secrets/onepassword/config"
	onepasswordsecrets "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/secrets/onepassword/secrets"
	onepasswordserver "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/secrets/onepassword/server"
	"github.com/lotekrelay/icebath/v2/internal/secrets"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	vaultconfig "github.com/lotekrelay/icebath/v2/internal/vault/config"
)

// compose builds /onepassword over a settings folder of its own, with a PATH that holds no op and no token saved.
func compose(t *testing.T) (*config.Config, slash.Command) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv("PATH", filepath.Join(dir, "bin"))
	t.Setenv(onepasswordconfig.DefaultTokenEnv, "")
	cfg := config.New(filepath.Join(dir, "icebath"))
	host := secrets.New(cfg)
	vaultconfig.Register(cfg)
	onepasswordconfig.Register(cfg)
	registry := &secrets.Registry{}
	store := onepasswordsecrets.Register(registry)
	host.Register(registry)
	var commands slash.Registry
	Register(&commands, onepasswordserver.Register(&server.Registry{}, cfg, store))
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	for _, command := range commands.Commands(cfg) {
		if command.Name == onepasswordconfig.Name {
			return cfg, command
		}
	}
	t.Fatal("/onepassword is not registered")
	return nil, slash.Command{}
}

// TestOnePasswordStatusSaysTheSettingsAndTheGuide verifies that the bare /onepassword says the settings and where to get op when it is
// missing, and that /onepassword accounts says how to install op.
func TestOnePasswordStatusSaysTheSettingsAndTheGuide(t *testing.T) {
	cfg, command := compose(t)
	said, err := command.Run(context.Background(), &slash.Call{Config: cfg, Platform: "tui"})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"**1Password**: Off", "- Token: " + onepasswordconfig.DefaultTokenEnv + ", not set",
		"- Program: Not found. Install it from " + onepasswordconfig.Docs} {
		if !strings.Contains(said, want) {
			t.Fatalf("/onepassword does not say %q:\n%s", want, said)
		}
	}
	accounts, err := command.Run(context.Background(), &slash.Call{Argument: "accounts", Config: cfg, Platform: "tui"})
	if err != nil || accounts != onepasswordsecrets.InstallHint {
		t.Fatalf("/onepassword accounts = %q, %v; want how to install op", accounts, err)
	}
}

// TestOnePasswordNeverTakesATokenInChat verifies that /onepassword token takes no token, and that /onepassword setup says how to install
// op when it is missing, and is refused to a guarded sender and in a chat that limits its commands.
func TestOnePasswordNeverTakesATokenInChat(t *testing.T) {
	cfg, command := compose(t)
	ctx := context.Background()
	if _, err := command.Run(ctx, &slash.Call{Argument: "token ops_a-token", Config: cfg, Platform: "tui"}); err == nil ||
		!strings.Contains(err.Error(), "never typed in chat") {
		t.Fatalf("/onepassword token = %v, want a refusal", err)
	}
	if _, err := command.Run(ctx, &slash.Call{Argument: "setup my.1password.com", Config: cfg, Platform: "tui"}); err == nil ||
		!strings.Contains(err.Error(), onepasswordconfig.Docs) {
		t.Fatalf("/onepassword setup without op = %v, want how to install it", err)
	}
	guarded := tools.WithGuard(ctx, "This session answers everyone in this chat.")
	if _, err := command.Run(guarded, &slash.Call{Argument: "setup", Config: cfg, Platform: "tui"}); err == nil ||
		!strings.Contains(err.Error(), "answers everyone") {
		t.Fatalf("/onepassword setup from a guarded sender = %v, want the guard's reason", err)
	}
	limited := &slash.Call{Argument: "setup", Config: cfg, Platform: "tui", Commands: []string{"onepassword"}}
	if _, err := command.Run(ctx, limited); err == nil || !strings.Contains(err.Error(), "so it runs only from an icebath client.") {
		t.Fatalf("/onepassword setup in a limited chat = %v, want a refusal", err)
	}
	if cfg.GetBool(onepasswordconfig.Enabled) {
		t.Fatal("a refused setup turned 1Password on")
	}
}
