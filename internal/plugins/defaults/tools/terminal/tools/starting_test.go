package tools

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/approvals"
	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	terminalconfig "github.com/lotekrelay/icebath/v2/internal/terminal/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
)

// still is a sandbox that runs nothing and reports every command as finished.
type still struct{ cwd string }

func (s *still) Execute(context.Context, string, terminal.Exec) (*terminal.Result, error) {
	return &terminal.Result{}, nil
}
func (s *still) Cleanup(bool) error      { return nil }
func (s *still) Backend() string         { return "still" }
func (s *still) Cwd() string             { return s.cwd }
func (s *still) SetCwd(cwd string)       { s.cwd = cwd }
func (s *still) TempDir() string         { return "/tmp" }
func (s *still) Mount() (string, string) { return "", "" }
func (s *still) SandboxHome() string     { return "/root" }
func (s *still) Persistent() bool        { return false }
func (s *still) SessionScoped() bool     { return true }
func (s *still) HostFiles() bool         { return false }
func (s *still) FetchFile(context.Context, string, string, int) error {
	return errors.New("the sandbox holds no files")
}
func (s *still) FetchRealpath(context.Context, string) string { return "" }

// counted counts the starts a Starter registrant hears of.
type counted struct{ starts int }

func (c *counted) Tools() []tools.Def { return nil }

func (c *counted) Starting(context.Context, *tools.Call) { c.starts++ }

// stilled creates a terminal registrant whose commands run in a still sandbox, with default profile settings.
func stilled(t *testing.T) (*registrant, *config.Config) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv("ICEBATH_YOLO_MODE", "")
	cfg := config.New(dir)
	points := hooks.New(cfg)
	host := terminal.New(cfg, points)
	checks := approvals.New(cfg, &auxiliary.Auxiliary{}, points)
	toolsconfig.Register(cfg, func() []config.Option { return nil }, nil, nil)
	t.Cleanup(func() {
		host.Close()
		cfg.Close()
	})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	host.Register(places{{Name: cfg.GetString(terminalconfig.Backend), Title: "Sandbox", Container: true, Isolated: true,
		Create: func(context.Context, *terminal.Spec) (terminal.Environment, error) {
			return &still{cwd: "/workspace"}, nil
		}}})
	return &registrant{host: host, config: cfg, approvals: checks, skills: &skills.Registry{}, tools: &tools.Registry{}, hooks: points}, cfg
}

// TestCommandStartsOnlyOnceApproved runs a command the approval check allows and one it refuses through the tool registry, and checks
// that Starter registrants hear the first start once and never hear of the refused one.
func TestCommandStartsOnlyOnceApproved(t *testing.T) {
	r, cfg := stilled(t)
	heard := &counted{}
	registry := &tools.Registry{}
	registry.Register(r)
	registry.Register(heard)
	def := r.Tools()[0]
	for _, c := range []struct {
		name  string
		check *asking
		want  int
	}{
		{name: "approved", check: &asking{}, want: 1},
		{name: "refused", check: refusing(), want: 0},
	} {
		heard.starts = 0
		call := &tools.Call{Name: Terminal, ToolCallID: "call-" + c.name, SessionID: "s", Args: map[string]any{"command": "ls"},
			Env: &tools.Env{Config: cfg, Command: c.check.check}}
		registry.Whole(t.Context(), def, call)
		if c.check.asked != 1 || heard.starts != c.want {
			t.Errorf("%s: asked %d times, heard %d starts, want asked once and %d starts", c.name, c.check.asked, heard.starts, c.want)
		}
	}
}
