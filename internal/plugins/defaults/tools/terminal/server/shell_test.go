package server

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	terminalconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/terminal/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// lined returns the settings of profile default with the terminal tool's settings declared.
func lined(t *testing.T) *config.Config {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	host := terminal.New(cfg, nil)
	toolsconfig.Register(cfg, func() []config.Option { return nil }, nil, nil)
	terminalconfig.Register(cfg)
	t.Cleanup(func() {
		host.Close()
		cfg.Close()
	})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	return cfg
}

// Verify a typed line runs in the shell its request names, else in the shell the profile chose for typed lines, else in the login
// shell, and that the shell picker lists the server's own shells after the login shell.
func TestTypedLinesRunInTheChosenShell(t *testing.T) {
	cfg := lined(t)
	if got := lineShell(cfg, ""); got != "" {
		t.Errorf("lineShell with nothing chosen = %q, want the login shell", got)
	}
	if err := cfg.Set(terminalconfig.LineShell, "/usr/bin/zsh"); err != nil {
		t.Fatal(err)
	}
	if got := lineShell(cfg, ""); got != "/usr/bin/zsh" {
		t.Errorf("lineShell with an empty request = %q, want the chosen shell", got)
	}
	if got := lineShell(cfg, " /bin/bash "); got != "/bin/bash" {
		t.Errorf("lineShell with a shell in the request = %q, want the request's", got)
	}
	picked, err := pickShells(context.Background(), cfg, config.PickerQuery{Key: terminalconfig.LineShell})
	if err != nil {
		t.Fatal(err)
	}
	if len(picked.Options) != len(proc.Shells())+1 || picked.Options[0].Value != "" {
		t.Errorf("pickShells = %v, want the login shell and then %v", picked.Options, proc.Shells())
	}
	for i, shell := range proc.Shells() {
		if option := picked.Options[i+1]; option.Value != shell || option.Title != filepath.Base(shell) {
			t.Errorf("option %d = %+v, want %s", i+1, option, shell)
		}
	}
	pickers := (&service{}).Pickers()
	if len(pickers) != 1 || pickers[0].Kind != terminalconfig.PickShell || pickers[0].Local {
		t.Errorf("Pickers = %+v, want the server's own shell list", pickers)
	}
}
