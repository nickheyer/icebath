package uninstall

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/running"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	terminalconfig "github.com/nickheyer/icebath/v2/internal/terminal/config"
	"github.com/nickheyer/icebath/v2/internal/uninstall"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

type left struct {
	terminal *terminal.Terminal
}

func Register(host *uninstall.Uninstall, tm *terminal.Terminal) {
	host.Register(left{terminal: tm})
}

// Leftovers returns the long-running programs icebath started that still run, such as a background process kept after its session, a
// language server or an extension's program, from the settings folder's process records. Each is stopped with the program, and with its
// own profile's data. It also returns the profiles' sandbox folders outside the settings folder and the temporary files that copying
// sandbox files back left behind.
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

// sandboxes returns each folder the profiles keep sandbox files in when the Sandboxes setting puts it outside the settings folder. Each is
// removed with its profile's data, or with every profile's data when several profiles use it.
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

// end ends the program and its child processes, when its start time proves it is still the recorded program.
func (l left) end(cfg *config.Config, child running.Child) error {
	if !terminal.ChildRunning(child) {
		return nil
	}
	l.terminal.Terminate(cfg, child.PID, child.Start, true)
	if terminal.ChildRunning(child) {
		return errors.New("It was still running after it was asked to stop.")
	}
	return nil
}
