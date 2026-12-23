package slash

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	bitwardenconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/secrets/bitwarden/config"
	bitwardenpackages "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/secrets/bitwarden/packages"
	bitwardensecrets "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/secrets/bitwarden/secrets"
	bitwardenserver "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/secrets/bitwarden/server"
	"github.com/lotekrelay/icebath/v2/internal/secrets"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	vaultconfig "github.com/lotekrelay/icebath/v2/internal/vault/config"
)

// compose builds /bitwarden over a settings folder of its own, with a PATH that holds no bws and no access token saved.
func compose(t *testing.T) (*config.Config, slash.Command) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv("PATH", filepath.Join(dir, "bin"))
	t.Setenv(bitwardenconfig.DefaultTokenEnv, "")
	t.Setenv(bitwardenconfig.ServerURLEnv, "")
	cfg := config.New(filepath.Join(dir, "icebath"))
	pk := packages.New(cfg)
	bitwardenpackages.Register(&pk.Registry)
	host := secrets.New(cfg)
	vaultconfig.Register(cfg)
	bitwardenconfig.Register(cfg)
	registry := &secrets.Registry{}
	store := bitwardensecrets.Register(registry, &pk.Registry)
	host.Register(registry)
	var commands slash.Registry
	Register(&commands, bitwardenserver.Register(&server.Registry{}, cfg, store))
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
		if command.Name == bitwardenconfig.Name {
			return cfg, command
		}
	}
	t.Fatal("/bitwarden is not registered")
	return nil, slash.Command{}
}

// TestBitwardenStatusSaysWhatToDoNext verifies that the bare /bitwarden says the settings, that the token check did not run, the US
// cloud as the server, and that a token is saved from the client first.
func TestBitwardenStatusSaysWhatToDoNext(t *testing.T) {
	cfg, command := compose(t)
	said, err := command.Run(context.Background(), &slash.Call{Config: cfg, Platform: "tui"})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"**Bitwarden Secrets Manager**: Off", "- Token: BWS_ACCESS_TOKEN, not set", "- Token check: not run.",
		"- Server: " + bitwardensecrets.USServer, "- Region: US cloud", "- Program: Not installed", "Save an access token from your icebath client"} {
		if !strings.Contains(said, want) {
			t.Fatalf("/bitwarden does not say %q:\n%s", want, said)
		}
	}
	if said, err := command.Run(context.Background(), &slash.Call{Argument: "help", Config: cfg, Platform: "tui"}); err != nil ||
		!strings.Contains(said, "setup <project>") {
		t.Fatalf("/bitwarden help = %q, %v", said, err)
	}
}

// TestBitwardenNeverTakesATokenInChat verifies that /bitwarden token takes no token, and that /bitwarden setup without a saved token
// says to save one from the client, and is refused to a guarded sender and in a chat that limits its commands.
func TestBitwardenNeverTakesATokenInChat(t *testing.T) {
	cfg, command := compose(t)
	ctx := context.Background()
	if _, err := command.Run(ctx, &slash.Call{Argument: "token 0.a-token", Config: cfg, Platform: "tui"}); err == nil ||
		!strings.Contains(err.Error(), "never typed in chat") {
		t.Fatalf("/bitwarden token = %v, want a refusal", err)
	}
	if _, err := command.Run(ctx, &slash.Call{Argument: "setup project-one", Config: cfg, Platform: "tui"}); err == nil ||
		!strings.Contains(err.Error(), "from your icebath client") {
		t.Fatalf("/bitwarden setup without a token = %v, want a refusal saying where to save it", err)
	}
	guarded := tools.WithGuard(ctx, "This session answers everyone in this chat.")
	if _, err := command.Run(guarded, &slash.Call{Argument: "setup project-one eu", Config: cfg, Platform: "tui"}); err == nil ||
		!strings.Contains(err.Error(), "answers everyone") {
		t.Fatalf("/bitwarden setup from a guarded sender = %v, want the guard's reason", err)
	}
	limited := &slash.Call{Argument: "setup project-one", Config: cfg, Platform: "tui", Commands: []string{"bitwarden"}}
	if _, err := command.Run(ctx, limited); err == nil || !strings.Contains(err.Error(), "so it runs only from an icebath client.") {
		t.Fatalf("/bitwarden setup in a limited chat = %v, want a refusal", err)
	}
	if cfg.GetBool(bitwardenconfig.Enabled) {
		t.Fatal("a refused setup turned Bitwarden on")
	}
}
