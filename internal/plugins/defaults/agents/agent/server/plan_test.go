package server

import (
	"path"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	terminalconfig "github.com/lotekrelay/icebath/v2/internal/terminal/config"
)

// machines provides a remote test backend that keeps each profile's files in a folder of its own on a machine several profiles and
// computers share, the way the SSH backend does, and a container backend with one profile folder.
type machines struct{}

func (machines) Backends() []terminal.Backend {
	return []terminal.Backend{
		{Name: "far", Title: "Far", Where: "a far host", Remote: true, Home: "~/.icebath-remote",
			HomeFor: func(cfg *config.Config) string { return terminal.ProfileFolder("~/.icebath-remote", cfg) }},
		{Name: "box", Title: "Box", Where: "a box", Container: true, Home: "/root/.icebath"},
	}
}

// Verify two profiles on a backend that gives each profile its own folder on a shared machine are told different plan paths, each inside
// that profile's folder, and that a container backend with one profile folder places the plan there.
func TestEachProfilePlansInItsOwnSandboxFolder(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(filepath.Join(dir, "icebath"))
	shells := terminal.New(cfg, hooks.New(cfg))
	shells.Register(machines{})
	t.Cleanup(func() {
		shells.Close()
		cfg.Close()
	})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	on := func(profile, backend string) *config.Config {
		return cfg.In(profile).With(&config.Layer{Values: map[string]any{terminalconfig.Backend: backend}})
	}
	a := newTestAgent(t, nil, nil)
	a.terminal = shells
	plans := map[string]string{}
	for _, profile := range []string{"default", "work"} {
		settings := on(profile, "far")
		target, where := a.planTarget(settings)
		if want := path.Join(terminal.ProfileFolder("~/.icebath-remote", settings), "plans", planFile); target != want || where != "a far host" {
			t.Errorf("%s plans at %q on %q, want %q on %q", profile, target, where, want, "a far host")
		}
		if strings.HasPrefix(target, "~/.icebath-remote/plans/") {
			t.Errorf("%s plans in the folder every profile on the machine shares: %q", profile, target)
		}
		plans[profile] = target
	}
	if plans["default"] == plans["work"] {
		t.Errorf("both profiles plan at %q", plans["default"])
	}
	for _, profile := range []string{"default", "work"} {
		if target, _ := a.planTarget(on(profile, "box")); target != "/root/.icebath/plans/"+planFile {
			t.Errorf("%s plans at %q in the box, want /root/.icebath/plans/%s", profile, target, planFile)
		}
	}
}
