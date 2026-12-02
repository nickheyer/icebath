package uninstall

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	terminalconfig "github.com/nickheyer/icebath/v2/internal/terminal/config"
	"github.com/nickheyer/icebath/v2/internal/uninstall"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type left struct {
	terminal *terminal.Terminal
}

func Register(host *uninstall.Uninstall, tm *terminal.Terminal) {
	host.Register(left{terminal: tm})
}

// The long lived programs icebath started that still run, such as a background process kept after its session, a language server or an
// extension's program, as the ledger of the settings folder records them: they go with the program, and with the data of the profile they
// were started for. The processes of icebath itself in the ledger are the install's to stop
func (l left) Leftovers(_ context.Context, cfg *config.Config) []uninstall.Leftover {
	out := sandboxes(cfg)
	for _, entry := range terminal.Ledger(cfg) {
		if entry.Icebath() {
			continue
		}
		out = append(out, uninstall.Leftover{Title: "Program icebath started", Where: fmt.Sprintf("%s, process %d", strs.Clip(entry.Argv, 80),
			entry.Pid), Part: uninstall.Program | uninstall.Data, Profile: profileOf(cfg, entry.Profile), Runs: true,
			Remove: func(context.Context) error { return l.end(cfg, entry) }})
	}
	return out
}

// The folders the profiles keep their sandbox files in when the Sandboxes setting puts them outside the settings folder: each goes with the
// data of its profile, one that several profiles name with the data of every profile
func sandboxes(cfg *config.Config) []uninstall.Leftover {
	names, err := profile.Names(cfg)
	if err != nil {
		return nil
	}
	var dirs []string
	of := map[string][]string{}
	for _, name := range names {
		dir := strings.TrimSpace(cfg.In(name).GetString(terminalconfig.SandboxDir))
		if dir == "" {
			continue
		}
		dir = filepath.Clean(fsx.ExpandHome(dir))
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
		out = append(out, uninstall.Leftover{Title: "Sandbox files", Where: dir, Part: uninstall.Data, Profile: owner, Paths: []string{dir}})
	}
	return out
}

// Profile whose folder the program was started for, empty for one of no profile of the settings folder
func profileOf(cfg *config.Config, folder string) string {
	if folder == "" || !fsx.Within(folder, filepath.Join(cfg.Dir(), "profiles")) {
		return ""
	}
	name := filepath.Base(folder)
	if !config.Named(name) {
		return ""
	}
	return name
}

// Ends the program and its tree once its start time proves it is still the one recorded
func (l left) end(cfg *config.Config, entry terminal.LedgerEntry) error {
	if !entry.Running() {
		return nil
	}
	l.terminal.Terminate(cfg, entry.Pid, entry.Start, true)
	if entry.Running() {
		return fmt.Errorf("Process %d did not end.", entry.Pid)
	}
	return nil
}
