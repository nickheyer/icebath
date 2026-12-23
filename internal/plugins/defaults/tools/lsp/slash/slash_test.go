package slash

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	lspconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/lsp/config"
	lsptools "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/lsp/tools"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
	"github.com/lotekrelay/icebath/v2/internal/worktrees"
)

// lspCommands returns /lsp over a language server manager of a profile of its own.
func lspCommands(t *testing.T) (commands, *config.Config) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	cfg.Register(config.Sections{{Key: toolsconfig.Key, Title: "Tools"}})
	lspconfig.Register(cfg)
	tm := terminal.New(cfg, hooks.New(cfg))
	manager := lsptools.Register(cfg, &tools.Registry{}, &profile.Registry{}, &sessions.Registry{}, &worktrees.Registry{}, tm,
		packages.New(cfg))
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		manager.Close()
		tm.Close()
		cfg.Close()
	})
	return commands{manager: manager}, cfg
}

// TestLspVerbsRunOnTheServer checks that /lsp lists the language servers, describes one and asks a client for its view of it, holds
// its changing verbs to the rule LspService holds its RPCs to (a caller that is not a client on the server's computer is refused), and
// answers a verb it does not have with its usage.
func TestLspVerbsRunOnTheServer(t *testing.T) {
	c, cfg := lspCommands(t)
	call := func(argument string) (*slash.Call, string, error) {
		t.Helper()
		asked := &slash.Call{Config: cfg, Argument: argument}
		said, err := c.run(t.Context(), asked)
		return asked, said, err
	}
	if _, said, err := call(""); err != nil || !strings.Contains(said, "- gopls: ") {
		t.Errorf("/lsp = (%q, %v), want every server listed, gopls among them", said, err)
	}
	asked, said, err := call("gopls")
	if err != nil || !strings.Contains(said, "**gopls**") || !strings.Contains(said, ".go") {
		t.Errorf("/lsp gopls = (%q, %v), want gopls described with the files it checks", said, err)
	}
	if asked.UiAction == nil || asked.UiAction.Target != "lsp" || asked.UiAction.Argument != "gopls" {
		t.Errorf("/lsp gopls UiAction = %+v, want the lsp view on gopls", asked.UiAction)
	}
	for _, argument := range []string{"stop", "trust", "off gopls", "remove custom"} {
		if _, said, err := call(argument); connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Errorf("/lsp %s from a caller off the server's computer = (%q, %v), want PermissionDenied", argument, said, err)
		}
	}
	if _, said, err := call("frobnicate now"); err != nil || !strings.Contains(said, "/lsp usage:") {
		t.Errorf("/lsp frobnicate now = (%q, %v), want the usage", said, err)
	}
}
