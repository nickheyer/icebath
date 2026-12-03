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

// Puts right what the report finds wrong: the command icebath of the folder of commands leading to this program (on Windows the program's
// folder first on the user PATH), the marked line in the startup files of every family of shells the person uses that do not put that
// folder on PATH, the folder of the profiles' commands on PATH when there are some, the lines icebath added for a folder that is gone and
// the commands of profiles that are gone taken out, the completions written, and what it added recorded in the stamp of the install so an
// uninstall removes it. What it did, line by line, and the words for the shell the person is in; an error when there is no program to set up.
// It writes only the given files, which the report's rows named (Report.Files).
func (s *ShellPath) SetUp(ctx context.Context, files []string) ([]Line, string, error) {
	s.changing.Lock()
	defer s.changing.Unlock()
	l := s.look()
	in := l.in
	if in.Program == "" {
		return nil, "", errors.New("This computer does not say where the program of icebath is, so nothing can put it on PATH.")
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
				say(Good, "The user PATH holds "+dir+" now, first, and Windows was told.")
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
				say(Good, "The command "+fsx.Tilde(l.launcher)+" runs "+in.Program+" now.")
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
				say(Bad, "The line of "+gone.dir+" could not be taken out of "+fsx.Tilde(gone.rc)+": "+said(err))
			} else if removed {
				say(Good, "Took the line of "+gone.dir+", which is gone, out of "+fsx.Tilde(gone.rc)+".")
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
		say(Good, "Wrote the completions of icebath for "+strs.And(shells)+".")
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

// Puts the folder on the PATH of every family of shells the person uses, through the marked line in each file of the family that does not
// put it there, or, for root and the folder of commands of everyone, through the startup script of /etc/profile.d when no sign-in has it on
// PATH: the files it changed. It writes only the files may allows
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
			say(Warn, dir+" holds characters no line of a startup file takes plainly, so put it on the PATH of "+shell.Title()+" yourself.")
			continue
		}
		for _, rc := range shell.Finds(dir, l.home, l.base).Lacking {
			if !may(rc) {
				continue
			}
			added, err := install.AddShellLine(rc, line)
			switch {
			case err != nil:
				say(Bad, fsx.Tilde(rc)+" could not be given the line that puts "+fsx.Tilde(dir)+" on PATH: "+said(err))
			case added:
				changed = append(changed, rc)
				say(Good, fsx.Tilde(rc)+" puts "+fsx.Tilde(dir)+" on the PATH of "+shell.Title()+" now.")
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
