package shellpath

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/install"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Line describes a single step outcome from SetUp.
type Line struct {
	Text  string
	State State
}

// SetUp repairs shell PATH configuration, launches/aliases, stale entries, and completions,
// modifying only files listed in files. It returns step status lines and shell reload hints.
func (s *ShellPath) SetUp(ctx context.Context, files []string) ([]Line, string, error) {
	s.changing.Lock()
	defer s.changing.Unlock()
	l := s.look()
	in := l.in
	if in.Program == "" {
		return nil, "", errors.New("Could not determine the icebath binary path to add to PATH.")
	}
	may := func(file string) bool {
		return slices.ContainsFunc(files, func(given string) bool { return sameFolder(given, file) })
	}
	var lines []Line
	say := func(state State, text string) { lines = append(lines, Line{Text: text, State: state}) }
	var launchers, rcs, userPath []string
	aliasDir, _ := profile.AliasDir()
	aliases, _ := profile.AllAliasesIn(s.config.Dir())
	if runtime.GOOS == "windows" {
		for _, dir := range windowsFolders(l, aliasDir, len(aliases) > 0) {
			if !may(UserPath) {
				break
			}
			added, err := install.AddUserPath(dir)
			switch {
			case err != nil:
				say(Bad, "Failed to add "+dir+" to user PATH: "+said(err))
			case added:
				say(Good, "Prepended "+dir+" to user PATH and notified Windows.")
			}
			if err == nil {
				userPath = append(userPath, dir)
			}
		}
	} else {
		// Preserve package-manager-owned commands when already found on PATH.
		if !l.stewarded && may(l.launcher) {
			changed, err := install.Publish(in.Program, l.bin)
			switch {
			case err != nil:
				say(Bad, err.Error())
			case changed:
				say(Good, "Command "+filepath.Clean(l.launcher)+" now runs "+in.Program+".")
			}
			if err == nil {
				launchers = append(launchers, l.launcher)
			}
		}
		folders := []string{l.folder()}
		if len(aliases) > 0 && aliasDir != "" && !sameFolder(aliasDir, folders[0]) {
			folders = append(folders, aliasDir)
		}
		for _, dir := range folders {
			rcs = append(rcs, s.putOnPath(l, dir, say, may)...)
		}
		for _, gone := range staleLines(l.home) {
			if fsx.IsDir(gone.dir) || !may(gone.rc) {
				continue
			}
			if removed, err := install.RemoveShellLine(gone.rc, gone.line); err != nil {
				say(Bad, "Failed to remove "+gone.dir+" from "+filepath.Clean(gone.rc)+": "+said(err))
			} else if removed {
				say(Good, "Removed missing directory "+gone.dir+" from "+filepath.Clean(gone.rc)+".")
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(aliases)) {
		for _, alias := range aliases[name] {
			if path, _ := profile.AliasPath(alias); s.config.Exists(name) || !may(path) {
				continue
			}
			if removed, err := profile.RemoveAliasIn(s.config.Dir(), alias); err != nil {
				say(Bad, "Failed to remove shell command "+alias+" for deleted profile "+name+": "+said(err))
			} else if removed {
				say(Good, "Removed shell command "+alias+" for deleted profile "+name+".")
			}
		}
	}
	shells, err := s.writeCompletions(ctx, in, may)
	if err != nil {
		say(Bad, err.Error())
	}
	if len(shells) > 0 {
		say(Good, "Wrote icebath completions for "+strs.And(shells)+".")
	}
	record(in, func(stamp *install.Stamp) {
		stamp.Launchers = joined(stamp.Launchers, launchers)
		stamp.RCFiles = joined(stamp.RCFiles, rcs)
		stamp.UserPath = joined(stamp.UserPath, userPath)
	})
	if len(lines) == 0 {
		say(Good, "Everything is already configured.")
	}
	after := s.look()
	words := ""
	if len(after.commands) == 0 || !runs(after.commands[0], in.Program) {
		words = running(after)
	}
	return lines, words, nil
}

// windowsFolders returns directories to prepend to the Windows user PATH.
func windowsFolders(l look, aliasDir string, aliases bool) []string {
	var out []string
	if !l.stewarded {
		out = append(out, l.folder())
	}
	if aliases && aliasDir != "" && !sameFolder(aliasDir, l.folder()) {
		out = append(out, aliasDir)
	}
	return out
}

// putOnPath adds dir to PATH in allowed shell startup files or /etc/profile.d for root installs.
func (s *ShellPath) putOnPath(l look, dir string, say func(State, string), may func(string) bool) []string {
	var changed []string
	// Termux adds its bin directory to PATH for all shells automatically.
	if termuxBin(dir) {
		return nil
	}
	if everyone(dir) {
		if onPath(l.base, dir) || install.SetsPath(install.ProfileScript, dir, "") || !fsx.IsDir(filepath.Dir(install.ProfileScript)) ||
			!may(install.ProfileScript) {
			return nil
		}
		if _, err := install.AddShellLine(install.ProfileScript, install.PathLine(install.Sh, dir, "")); err != nil {
			say(Bad, "Failed to write "+install.ProfileScript+": "+said(err))
			return nil
		}
		os.Chmod(install.ProfileScript, 0o644)
		say(Good, "Configured sign-in PATH for "+dir+" in "+install.ProfileScript+".")
		return []string{install.ProfileScript}
	}
	for _, shell := range install.Shells {
		if !shell.Used(l.home, l.login) {
			continue
		}
		line := install.PathLine(shell, dir, l.home)
		if line == "" {
			say(Warn, dir+" contains characters unsuitable for a startup file; add it to your "+shell.Title()+" PATH manually.")
			continue
		}
		for _, rc := range shell.Finds(dir, l.home, l.base).Lacking {
			if !may(rc) {
				continue
			}
			added, err := install.AddShellLine(rc, line)
			switch {
			case err != nil:
				say(Bad, "Failed to add "+filepath.Clean(dir)+" to "+filepath.Clean(rc)+": "+said(err))
			case added:
				changed = append(changed, rc)
				say(Good, "Added "+filepath.Clean(dir)+" to "+shell.Title()+" PATH in "+filepath.Clean(rc)+".")
			}
		}
	}
	return changed
}

// said formats err as a lowercase sentence clause.
func said(err error) string {
	return strs.Sentence(strs.Lower(strings.TrimSpace(err.Error())))
}

// onPath reports whether path contains dir.
func onPath(path []string, dir string) bool {
	for _, entry := range path {
		if entry != "" && sameFolder(entry, dir) {
			return true
		}
	}
	return false
}
