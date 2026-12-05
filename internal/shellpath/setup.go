package shellpath

import (
	"context"
	"errors"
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

// One thing setting up did or could not do, in the state it leaves
type Line struct {
	Text  string
	State State
}

// SetUp fixes what the report finds wrong: the icebath command in the command folder points to this program (on Windows, the program's
// folder comes first on the user PATH), every shell family's startup files that lack it get the marked PATH line, the profile command
// folder goes on PATH when there are profile commands, lines icebath added for a missing folder and commands of deleted profiles are
// removed, the completions are written, and the install stamp records what was added so an uninstall removes it. It returns each step,
// and the words for the user's current shell, or an error when there is no program to set up. It writes only the given files, which the
// report's rows list (Report.Files).
func (s *ShellPath) SetUp(ctx context.Context, files []string) ([]Line, string, error) {
	s.changing.Lock()
	defer s.changing.Unlock()
	l := s.look()
	in := l.in
	if in.Program == "" {
		return nil, "", errors.New("The icebath program's location can't be determined, so it can't be put on PATH.")
	}
	may := func(file string) bool {
		return slices.ContainsFunc(files, func(given string) bool { return sameFolder(given, file) })
	}
	var lines []Line
	say := func(state State, text string) { lines = append(lines, Line{Text: text, State: state}) }
	var launchers, rcs, userPath []string
	aliasDir, _ := profile.AliasDir()
	aliases, _ := profile.Aliases()
	if runtime.GOOS == "windows" {
		for _, dir := range windowsFolders(l, aliasDir, len(aliases) > 0) {
			if !may(UserPath) {
				break
			}
			added, err := install.AddUserPath(dir)
			switch {
			case err != nil:
				say(Bad, "The user PATH could not be given "+dir+": "+said(err))
			case added:
				say(Good, "Added "+dir+" to the front of the user PATH and notified Windows.")
			}
			if err == nil {
				userPath = append(userPath, dir)
			}
		}
	} else {
		// A program a package manager holds keeps the command that package manager gives it when a shell finds that command already
		if !l.stewarded && may(l.launcher) {
			changed, err := install.Publish(in.Program, l.bin)
			switch {
			case err != nil:
				say(Bad, err.Error())
			case changed:
				say(Good, "The command "+filepath.Clean(l.launcher)+" runs "+in.Program+" now.")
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
				say(Bad, "The line of "+gone.dir+" could not be taken out of "+filepath.Clean(gone.rc)+": "+said(err))
			} else if removed {
				say(Good, "Took the line of "+gone.dir+", which is gone, out of "+filepath.Clean(gone.rc)+".")
			}
		}
	}
	for name, alias := range aliases {
		if path, _ := profile.AliasPath(alias); s.config.Exists(name) || !may(path) {
			continue
		}
		if removed, err := profile.RemoveAlias(alias); err != nil {
			say(Bad, "The shell command "+alias+" of the profile "+name+", which is gone, could not be removed: "+said(err))
		} else if removed {
			say(Good, "Removed the shell command "+alias+", which opened the profile "+name+" that is gone.")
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
		say(Good, "Everything was set up already.")
	}
	after := s.look()
	words := ""
	if len(after.commands) == 0 || !runs(after.commands[0], in.Program) {
		words = running(after)
	}
	return lines, words, nil
}

// Folders the user PATH of Windows holds for this install: the program's own, unless a package manager gives it a command a shell finds,
// and that of the profiles' commands when there are some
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

// putOnPath puts the folder on PATH for every shell family the user uses, with the marked line in each of the family's files that lacks it,
// or, for root and the shared command folder, with the /etc/profile.d startup script when no sign-in has it on PATH. It returns the
// changed files, and writes only the files that may allows.
func (s *ShellPath) putOnPath(l look, dir string, say func(State, string), may func(string) bool) []string {
	var changed []string
	// Termux puts its bin folder on the PATH of every shell it starts
	if termuxBin(dir) {
		return nil
	}
	if everyone(dir) {
		if onPath(l.base, dir) || install.SetsPath(install.ProfileScript, dir, "") || !fsx.IsDir(filepath.Dir(install.ProfileScript)) ||
			!may(install.ProfileScript) {
			return nil
		}
		if _, err := install.AddShellLine(install.ProfileScript, install.PathLine(install.Sh, dir, "")); err != nil {
			say(Bad, install.ProfileScript+" could not be written: "+said(err))
			return nil
		}
		os.Chmod(install.ProfileScript, 0o644)
		say(Good, "Every sign-in puts "+dir+" on PATH through "+install.ProfileScript+".")
		return []string{install.ProfileScript}
	}
	for _, shell := range install.Shells {
		if !shell.Used(l.home, l.login) {
			continue
		}
		line := install.PathLine(shell, dir, l.home)
		if line == "" {
			say(Warn, dir+" has characters that can't be written plainly in a startup file, so add it to the "+shell.Title()+" PATH yourself.")
			continue
		}
		for _, rc := range shell.Finds(dir, l.home, l.base).Lacking {
			if !may(rc) {
				continue
			}
			added, err := install.AddShellLine(rc, line)
			switch {
			case err != nil:
				say(Bad, filepath.Clean(rc)+" could not be given the line that puts "+filepath.Clean(dir)+" on PATH: "+said(err))
			case added:
				changed = append(changed, rc)
				say(Good, filepath.Clean(rc)+" now puts "+filepath.Clean(dir)+" on the "+shell.Title()+" PATH.")
			}
		}
	}
	return changed
}

// An error as the end of a sentence that says what failed
func said(err error) string {
	return strs.Sentence(strs.Lower(strings.TrimSpace(err.Error())))
}

// Whether the PATH holds the folder
func onPath(path []string, dir string) bool {
	for _, entry := range path {
		if entry != "" && sameFolder(entry, dir) {
			return true
		}
	}
	return false
}
