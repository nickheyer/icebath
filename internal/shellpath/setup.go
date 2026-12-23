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

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/install"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Line is one step SetUp took.
type Line struct {
	Text  string
	State State
}

// ErrScoped refuses to set up the shell path for a connection held to one profile, since the files SetUp writes belong to every profile.
var ErrScoped = errors.New("The shell path is set up for every profile on the computer that runs the icebath server, so only an " +
	"icebath client connected for every profile can set it up.")

// SetUp repairs what Report marks repairable and writes only the files listed in files: it links icebath into its bin folder, puts the
// program's folder and the launcher folder in the shells' PATH (the Windows user PATH on Windows), removes icebath's PATH entries for
// missing folders and removes deleted profiles' launchers. It records what it added in the install stamp, where an uninstall finds it,
// and returns its steps and Report.Running. A second SetUp with the same files changes nothing. A connection held to one profile
// (server.Scoped) gets ErrScoped and changes nothing.
func (s *ShellPath) SetUp(ctx context.Context, files []string) ([]Line, string, error) {
	if _, scoped := server.Scoped(ctx); scoped {
		return nil, "", ErrScoped
	}
	s.changing.Lock()
	defer s.changing.Unlock()
	l := s.look(ctx)
	may := func(file string) bool {
		return file != "" && slices.ContainsFunc(files, func(given string) bool { return sameFolder(given, file) })
	}
	var lines []Line
	say := func(state State, text string) { lines = append(lines, Line{Text: text, State: state}) }
	var links, rcs, userPath []string
	aliasDir, dirErr := profile.AliasDir()
	aliases, err := profile.AllAliasesIn(s.config.Dir())
	if err != nil {
		say(Bad, "Could not read this settings folder's launchers: "+said(err))
	}
	launched := len(aliases) > 0 && dirErr == nil
	if runtime.GOOS == "windows" {
		for _, dir := range windowsFolders(l, aliasDir, launched) {
			if !may(UserPath) {
				break
			}
			added, err := install.AddUserPath(dir)
			switch {
			case err != nil:
				say(Bad, "Could not add "+dir+" to the user PATH: "+said(err))
			case added:
				say(Good, "Put "+dir+" first in the user PATH and told Windows.")
			}
			if err == nil {
				userPath = append(userPath, dir)
			}
		}
	} else {
		// A package manager's icebath, which shells find first, stays where it is.
		if l.program != "" && !l.stewarded && may(l.link) {
			changed, err := install.Publish(l.program, l.bin)
			switch {
			case err != nil:
				say(Bad, err.Error())
			case changed:
				say(Good, "Linked "+filepath.Clean(l.link)+" to "+l.program+".")
			}
			if err == nil {
				links = append(links, l.link)
			}
		}
		var folders []string
		if dir := l.folder(); dir != "" {
			folders = append(folders, dir)
		}
		if launched && !slices.ContainsFunc(folders, func(have string) bool { return sameFolder(have, aliasDir) }) {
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
				say(Bad, "Could not remove "+gone.dir+" from "+filepath.Clean(gone.rc)+": "+said(err))
			} else if removed {
				say(Good, "Removed the missing folder "+gone.dir+" from "+filepath.Clean(gone.rc)+".")
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(aliases)) {
		for _, alias := range aliases[name] {
			if path, _ := profile.AliasPath(alias); s.config.Exists(name) || !may(path) {
				continue
			}
			if removed, err := profile.RemoveAliasIn(s.config.Dir(), alias); err != nil {
				say(Bad, "Could not remove the launcher "+alias+" for the deleted profile "+name+": "+said(err))
			} else if removed {
				say(Good, "Removed the launcher "+alias+" for the deleted profile "+name+".")
			}
		}
	}
	if l.program != "" {
		record(l.in, func(stamp *install.Stamp) {
			stamp.Launchers = joined(stamp.Launchers, links)
			stamp.RCFiles = joined(stamp.RCFiles, rcs)
			stamp.UserPath = joined(stamp.UserPath, userPath)
		})
	}
	switch {
	case len(lines) > 0:
	case len(files) == 0:
		say(Good, "No file was given, so nothing changed.")
	default:
		say(Good, "The files given needed no change.")
	}
	after := s.look(ctx)
	words := ""
	if after.program != "" && (len(after.commands) == 0 || !runs(after.commands[0], after.program)) {
		words = running(after)
	}
	return lines, words, nil
}

// windowsFolders returns the folders SetUp puts first in the Windows user PATH: the program's folder, unless a package manager put
// icebath on PATH, and the launcher folder when launchers exist.
func windowsFolders(l look, aliasDir string, launched bool) []string {
	var out []string
	if dir := l.folder(); dir != "" && !l.stewarded {
		out = append(out, dir)
	}
	if launched && aliasDir != "" && !slices.ContainsFunc(out, func(have string) bool { return sameFolder(have, aliasDir) }) {
		out = append(out, aliasDir)
	}
	return out
}

// putOnPath adds dir to PATH in the startup files may allows, or in /etc/profile.d for every account when root installed icebath for
// every account. It returns the files it changed.
func (s *ShellPath) putOnPath(l look, dir string, say func(State, string), may func(string) bool) []string {
	var changed []string
	// Termux puts its bin folder on PATH for every shell.
	if termuxBin(dir) {
		return nil
	}
	if everyone(dir) {
		if onPath(l.base, dir) || install.SetsPath(install.ProfileScript, dir, "") || !fsx.IsDir(filepath.Dir(install.ProfileScript)) ||
			!may(install.ProfileScript) {
			return nil
		}
		if _, err := install.AddShellLine(install.ProfileScript, install.PathLine(install.Sh, dir, "")); err != nil {
			say(Bad, "Could not write "+install.ProfileScript+": "+said(err))
			return nil
		}
		if err := os.Chmod(install.ProfileScript, 0o644); err != nil {
			say(Warn, "Could not let every account read "+install.ProfileScript+": "+said(err))
		}
		say(Good, "Added "+dir+" to every sign-in's PATH in "+install.ProfileScript+".")
		return []string{install.ProfileScript}
	}
	for _, shell := range install.Shells {
		if !shell.Used(l.home, l.login) {
			continue
		}
		lacking := shell.Finds(dir, l.home, l.base).Lacking
		if !slices.ContainsFunc(lacking, may) {
			continue
		}
		line := install.PathLine(shell, dir, l.home)
		if line == "" {
			say(Warn, "The name "+dir+" has characters a startup file cannot carry safely. Add it to the "+shell.Title()+" PATH by hand.")
			continue
		}
		for _, rc := range lacking {
			if !may(rc) {
				continue
			}
			added, err := install.AddShellLine(rc, line)
			switch {
			case err != nil:
				say(Bad, "Could not add "+filepath.Clean(dir)+" to "+filepath.Clean(rc)+": "+said(err))
			case added:
				changed = append(changed, rc)
				say(Good, "Added "+filepath.Clean(dir)+" to the "+shell.Title()+" PATH in "+filepath.Clean(rc)+".")
			}
		}
	}
	return changed
}

// said returns err as a sentence's end.
func said(err error) string {
	return strs.Sentence(strs.Lower(strings.TrimSpace(err.Error())))
}

// onPath reports whether path lists dir.
func onPath(path []string, dir string) bool {
	for _, entry := range path {
		if entry != "" && sameFolder(entry, dir) {
			return true
		}
	}
	return false
}

// joined appends to list the values it lacks, in order.
func joined(list, values []string) []string {
	for _, value := range values {
		if !slices.Contains(list, value) {
			list = append(list, value)
		}
	}
	return list
}

// record changes the install stamp of in and writes it back, so an uninstall finds what SetUp added. An install without a stamp
// records nothing.
func record(in install.Install, change func(stamp *install.Stamp)) {
	if in.Tree == "" {
		return
	}
	stamp, ok := install.ReadStamp(in.Tree)
	if !ok {
		return
	}
	change(&stamp)
	if err := install.WriteStamp(in.Tree, stamp); err != nil {
		log.Debug().Err(err).Str("tree", in.Tree).Msg("Could not update the install stamp, so an uninstall looks for what SetUp added")
	}
}
