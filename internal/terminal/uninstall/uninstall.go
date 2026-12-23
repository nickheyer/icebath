package uninstall

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/running"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	terminalconfig "github.com/lotekrelay/icebath/v2/internal/terminal/config"
	"github.com/lotekrelay/icebath/v2/internal/uninstall"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

type left struct {
	terminal *terminal.Terminal
}

func Register(host *uninstall.Uninstall, tm *terminal.Terminal) {
	host.Register(left{terminal: tm})
}

// Leftovers returns running child processes recorded by icebath, external sandbox folders, and leftover sync temporary files.
// Child processes are stopped during program or profile data removal, and external sandbox folders are removed with profile data.
func (l left) Leftovers(_ context.Context, cfg *config.Config) []uninstall.Leftover {
	out := sandboxes(cfg)
	for _, path := range terminal.SyncTemp() {
		out = append(out, uninstall.Leftover{Title: "Sandbox sync temporary file", Where: path, Part: uninstall.Program, Paths: []string{path}})
	}
	for _, child := range terminal.Children(cfg) {
		profile := ""
		if cfg.Exists(child.Profile) {
			profile = child.Profile
		}
		out = append(out, uninstall.Leftover{Title: "Background process", Where: fmt.Sprintf("%d %s", child.PID, child.Argv),
			Part: uninstall.Program | uninstall.Data, Profile: profile, Runs: true,
			Remove: func(context.Context) error { return l.end(cfg, child) }})
	}
	return out
}

// sandboxes returns external sandbox folders configured by the Sandboxes setting, scoped to one profile or all profiles if shared.
func sandboxes(cfg *config.Config) []uninstall.Leftover {
	names, err := profile.Names(cfg)
	if err != nil {
		return nil
	}
	var dirs []string
	of := map[string][]string{}
	for _, name := range names {
		dir := cfg.In(name).GetPath(terminalconfig.SandboxDir)
		if dir == "" {
			continue
		}
		dir = filepath.Clean(dir)
		if !filepath.IsAbs(dir) || !fsx.IsDir(dir) || fsx.Within(fsx.Resolved(dir), fsx.Resolved(cfg.Dir())) {
			continue
		}
		if len(of[dir]) == 0 {
			dirs = append(dirs, dir)
		}
		of[dir] = append(of[dir], name)
	}
	var out []uninstall.Leftover
	for _, dir := range dirs {
		owner := ""
		if len(of[dir]) == 1 {
			owner = of[dir][0]
		}
		out = append(out, uninstall.Leftover{Title: "Sandbox folder", Where: dir, Part: uninstall.Data, Profile: owner, Paths: []string{dir}})
	}
	return out
}

// end terminates the process and its children after verifying its start time matches the recorded process.
func (l left) end(cfg *config.Config, child running.Child) error {
	if !terminal.ChildRunning(child) {
		return nil
	}
	l.terminal.Terminate(cfg, child.PID, child.Start, true)
	if terminal.ChildRunning(child) {
		return errors.New("Process is still running after stop signal.")
	}
	return nil
}
