package shellpath

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/install"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// State is a check's outcome.
type State string

const (
	// Good says the thing checked works.
	Good State = "good"
	// Warn says it works in part, or works with a problem.
	Warn State = "warn"
	// Bad says it is missing or broken.
	Bad State = "bad"
	// Note says something worth knowing that needs nothing done.
	Note State = "note"
)

// The report sections, in report order.
const (
	GroupIcebath   = "icebath"
	GroupShells    = "Shells"
	GroupLaunchers = "Profile launchers"
	GroupPrograms  = "Programs"
	GroupComputer  = "This computer"
)

// Item is one check in the report.
type Item struct {
	// The report section and the thing checked
	Group, Title string
	// The finding in a few words: a file or folder path, a path and the program it leads to, or a short state
	Value string
	State State
	// The finding and the way to fix it, in full sentences. Fix is empty when nothing needs doing
	Detail, Fix string
	// SetUp repairs the item when it may write every path in Files
	Repairs bool
	// The item's identifier, equal in every report
	Key string
	// The files SetUp writes to repair the item, with UserPath for the Windows user PATH
	Files []string
	// The profile the item is about: a launcher's profile, or the active profile for its programs. "" for an item about no profile
	Profile string
}

// UserPath is the name Files and SetUp give the Windows user PATH, a registry value.
const UserPath = `HKEY_CURRENT_USER\Environment\Path`

// Report is how shells on the server's computer find icebath.
type Report struct {
	Items []Item
	// How a shell already open finds icebath after its PATH changed, or "" when the first icebath on this server's PATH is this
	// server's program, or when this server has no icebath program for shells to find
	Running string
	// The server's work once after an install, or "" while nothing runs
	Settling string
}

// Files returns every file the repairable items list, each once.
func (r Report) Files() []string {
	var out []string
	for _, it := range r.Items {
		if !it.Repairs {
			continue
		}
		for _, file := range it.Files {
			if !slices.ContainsFunc(out, func(have string) bool { return sameFolder(have, file) }) {
				out = append(out, file)
			}
		}
	}
	return out
}

// look is what one Report or SetUp found out about this computer and this process.
type look struct {
	in    install.Install
	home  string
	login string
	// base is this process's PATH
	base []string
	// program is this server's icebath program, or "" when this process runs another program or its path is unknown
	program string
	// bin is the icebath link's folder, and link is the link's path ("" on Windows, which links nothing)
	bin, link string
	// commands holds every icebath on base, in the order shells find them
	commands []string
	// stewarded says a package manager owns the first icebath on base, which runs this server's program
	stewarded bool
}

// binOf returns the icebath link's folder: the folder the installer recorded, the shared bin folder for a system install, or the
// user's own bin folder.
func binOf(in install.Install) string {
	if len(in.Stamp.Launchers) > 0 {
		return filepath.Dir(in.Stamp.Launchers[0])
	}
	if in.System() || install.Contained() && os.Getuid() == 0 {
		return install.Bin(true)
	}
	return install.Bin(false)
}

// look finds out what Report and SetUp need. A canceled ctx ends the questions to package managers about the program.
func (s *ShellPath) look(ctx context.Context) look {
	in := install.Of(ctx, install.Program())
	home, _ := os.UserHomeDir()
	l := look{in: in, home: home, login: install.LoginShell(), base: filepath.SplitList(os.Getenv("PATH")), bin: binOf(in)}
	if install.Standalone() {
		l.program = in.Program
	}
	if runtime.GOOS != "windows" {
		l.link = filepath.Join(l.bin, install.ProgramName(runtime.GOOS))
	}
	l.commands = install.Commands("icebath", l.base)
	l.stewarded = in.Steward != "" && len(l.commands) > 0 && runs(l.commands[0], l.program)
	return l
}

// Folders returns the existing folders icebath puts on PATH: the program's folder, the launcher folder and the folders in icebath's
// PATH lines in startup files.
func (s *ShellPath) Folders(ctx context.Context) []string {
	l := s.look(ctx)
	var out []string
	if dir := l.folder(); dir != "" {
		out = append(out, dir)
	}
	if dir, err := profile.AliasDir(); err == nil {
		out = append(out, dir)
	}
	for _, rc := range install.ShellFiles(l.home) {
		for _, line := range install.ShellLines(rc) {
			if dir := install.LineFolder(line, l.home); dir != "" {
				out = append(out, dir)
			}
		}
	}
	var kept []string
	for _, dir := range out {
		if fsx.IsDir(dir) && !slices.ContainsFunc(kept, func(have string) bool { return sameFolder(have, dir) }) {
			kept = append(kept, dir)
		}
	}
	return kept
}

// runs reports whether cmd leads to program.
func runs(cmd, program string) bool {
	return program != "" && fsx.Resolved(install.Leads(cmd)) == fsx.Resolved(program)
}

// folder returns the folder shells need on PATH to find this server's icebath program, or "" when there is no such program.
func (l look) folder() string {
	switch {
	case l.program == "":
		return ""
	case l.stewarded:
		return filepath.Dir(l.commands[0])
	case runtime.GOOS == "windows":
		return filepath.Dir(l.program)
	}
	return l.bin
}

// Report finds out how shells on this computer find this server's icebath program and its settings folder's profile launchers. It
// changes nothing. A connection held to one profile (server.Scoped) sees only the items about profiles it reaches.
func (s *ShellPath) Report(ctx context.Context) Report {
	l := s.look(ctx)
	r := Report{Settling: s.Settling()}
	add := func(it Item) { r.Items = append(r.Items, it) }
	switch {
	case l.in.Program == "":
		add(Item{Group: GroupIcebath, Title: "Program", Value: "Unknown", State: Bad, Key: "program",
			Detail: "icebath could not find its own program's path, so it cannot put the program on PATH."})
	case l.program == "":
		add(Item{Group: GroupIcebath, Title: "Program", Value: l.in.Program, State: Note, Key: "embedded",
			Detail: "This server runs inside " + filepath.Base(l.in.Program) + ", which is another program than icebath, so shells " +
				"cannot find an icebath program for this server."})
	default:
		item := Item{Group: GroupIcebath, Title: "Program", Value: l.program, State: Note, Key: "program"}
		if said := l.in.Said(); said != "" {
			item.Detail = "How it was installed: " + said + "."
		}
		add(item)
		s.command(l, add)
		if runtime.GOOS == "windows" {
			s.userPath(l, add)
		} else {
			s.shells(l, add)
		}
	}
	if runtime.GOOS != "windows" {
		s.stale(l, add)
	}
	s.aliases(l, add)
	s.programs(add)
	s.computer(l, add)
	if l.program != "" && (len(l.commands) == 0 || !runs(l.commands[0], l.program)) {
		r.Running = running(l)
	}
	if reaches, scoped := server.Scoped(ctx); scoped {
		r.Items = slices.DeleteFunc(r.Items, func(it Item) bool { return it.Profile != "" && !reaches(it.Profile) })
	}
	return r
}

// command checks the first icebath on PATH, the others after it and the icebath link in the bin folder.
func (s *ShellPath) command(l look, add func(Item)) {
	// SetUp writes these files to link icebath into its folder and to put that folder on PATH.
	var files []string
	if l.link != "" && !l.stewarded && !runs(l.link, l.program) {
		files = append(files, l.link)
	}
	files = append(files, pathFiles(l, l.folder())...)
	switch {
	case len(l.commands) == 0:
		item := Item{Group: GroupIcebath, Title: "On PATH", Value: "Not found", State: Bad, Key: "missing",
			Detail: "This server's PATH has no folder with icebath in it, so shells started the same way cannot run icebath by name."}
		if len(files) > 0 {
			item.Repairs, item.Files = true, files
			item.Fix = "Set up the shell path to link icebath into " + l.folder() + " and add that folder to your shells' PATH."
		}
		add(item)
	case runs(l.commands[0], l.program):
		add(Item{Group: GroupIcebath, Title: "On PATH", Value: l.commands[0], State: Good, Key: "found",
			Detail: "The first icebath on PATH is this server's program."})
	default:
		other := install.Leads(l.commands[0])
		item := Item{Group: GroupIcebath, Title: "On PATH", Value: l.commands[0] + " → " + other, State: Warn, Key: "other",
			Detail: "The first icebath on PATH runs another program."}
		// On Windows the system PATH comes before the user PATH, so when this program is on PATH already, behind the other one, putting
		// its folder first in the user PATH changes nothing.
		later := slices.ContainsFunc(l.commands, func(cmd string) bool { return runs(cmd, l.program) })
		if len(files) > 0 && (!later || runtime.GOOS != "windows") {
			item.Repairs, item.Files = true, files
			item.Fix = "Set up the shell path to put " + l.folder() + " ahead of it in your shells' PATH. Remove " + other +
				" if you do not need it."
		} else {
			item.Fix = "Remove " + other + ", or put " + l.folder() + " ahead of " + filepath.Dir(l.commands[0]) + " on PATH."
		}
		add(item)
	}
	for _, cmd := range l.commands[min(1, len(l.commands)):] {
		if runs(cmd, l.program) {
			continue
		}
		add(Item{Group: GroupIcebath, Title: "Another icebath", Value: cmd + " → " + install.Leads(cmd), State: Note, Key: "shadow:" + cmd,
			Detail: "It comes later on PATH than the first icebath, so shells run it only by its full path."})
	}
	if l.link == "" || l.stewarded {
		return
	}
	info, err := os.Lstat(l.link)
	switch {
	case err != nil:
		add(Item{Group: GroupIcebath, Title: "Link", Value: l.link, State: Bad, Repairs: true, Key: "link",
			Detail: l.bin + " has no icebath link.", Fix: "Set up the shell path to link it to " + l.program + ".",
			Files: []string{l.link}})
	case runs(l.link, l.program):
		add(Item{Group: GroupIcebath, Title: "Link", Value: l.link, State: Good, Key: "link",
			Detail: "It leads to this server's program."})
	case info.Mode()&os.ModeSymlink != 0 && !fsx.Exists(l.link):
		target, _ := os.Readlink(l.link)
		add(Item{Group: GroupIcebath, Title: "Link", Value: l.link, State: Bad, Repairs: true, Key: "link",
			Detail: "It leads to " + target + ", which does not exist.", Fix: "Set up the shell path to point it at " + l.program + ".",
			Files: []string{l.link}})
	default:
		other := install.Leads(l.link)
		add(Item{Group: GroupIcebath, Title: "Link", Value: l.link + " → " + other, State: Warn, Repairs: true, Key: "link",
			Detail: "It leads to another program.",
			Fix:    "Set up the shell path to point it at " + l.program + ", which happens only when " + other + " is an icebath program.",
			Files:  []string{l.link}})
	}
}

// onUserPath reports whether the Windows user PATH lists dir.
func onUserPath(dir string) bool {
	return slices.ContainsFunc(install.UserPath(), func(entry string) bool { return sameFolder(entry, dir) })
}

// sameFolder reports whether a and b are one folder.
func sameFolder(a, b string) bool {
	a, b = strings.TrimRight(filepath.Clean(a), `\/`), strings.TrimRight(filepath.Clean(b), `\/`)
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

// userPath checks that the Windows user PATH lists the program's folder.
func (s *ShellPath) userPath(l look, add func(Item)) {
	dir := l.folder()
	if l.stewarded {
		add(Item{Group: GroupShells, Title: "User PATH", Value: l.commands[0], State: Good, Key: "userpath",
			Detail: "New shells find icebath through the program " + l.in.Steward + " installed."})
		return
	}
	if onUserPath(dir) {
		add(Item{Group: GroupShells, Title: "User PATH", Value: dir, State: Good, Key: "userpath",
			Detail: "New shells, such as Command Prompt, PowerShell and Git Bash, find icebath."})
		return
	}
	add(Item{Group: GroupShells, Title: "User PATH", Value: dir, State: Bad, Repairs: true, Key: "userpath",
		Detail: "The user PATH lacks the program's folder, so new shells cannot find icebath.",
		Fix:    "Set up the shell path to put the folder first in the user PATH and tell Windows, so new shells find it.",
		Files:  []string{UserPath}})
}

// pathFiles returns the files SetUp writes to put dir on PATH: startup files, the sign-in script for every account, or UserPath on
// Windows. It returns nothing for "".
func pathFiles(l look, dir string) []string {
	if dir == "" {
		return nil
	}
	if runtime.GOOS == "windows" {
		if onUserPath(dir) {
			return nil
		}
		return []string{UserPath}
	}
	if termuxBin(dir) {
		return nil
	}
	if everyone(dir) {
		if onPath(l.base, dir) || install.SetsPath(install.ProfileScript, dir, "") || !fsx.IsDir(filepath.Dir(install.ProfileScript)) {
			return nil
		}
		return []string{install.ProfileScript}
	}
	var out []string
	for _, shell := range install.Shells {
		if shell.Used(l.home, l.login) && install.PathLine(shell, dir, l.home) != "" {
			out = append(out, shell.Finds(dir, l.home, l.base).Lacking...)
		}
	}
	return out
}

// everyone reports whether dir is root's shared bin folder, which goes on PATH for every account through /etc/profile.d.
func everyone(dir string) bool {
	return os.Getuid() == 0 && sameFolder(dir, install.Bin(true))
}

// shells checks whether new shells in each shell family in use find the program's folder.
func (s *ShellPath) shells(l look, add func(Item)) {
	dir := l.folder()
	// Root puts the shared bin folder on PATH for every account in /etc/profile.d, not in each shell's startup files.
	if files := pathFiles(l, dir); everyone(dir) && len(files) > 0 {
		add(Item{Group: GroupShells, Title: "Every sign-in", Value: install.ProfileScript, State: Bad, Repairs: true, Key: "profile.d",
			Detail: "No sign-in script adds " + dir + " to PATH.",
			Fix:    "Set up the shell path to add the PATH entry to " + install.ProfileScript + ".", Files: files})
	}
	for _, shell := range install.Shells {
		if !shell.Used(l.home, l.login) {
			continue
		}
		found := shell.Finds(dir, l.home, l.base)
		key := "shell:" + string(shell)
		lined := install.PathLine(shell, dir, l.home) != ""
		writes := lined && !everyone(dir) && !termuxBin(dir)
		item := Item{Group: GroupShells, Title: shell.Title(), Value: strings.Join(cleaned(found.Lacking), ", "), Key: key, Repairs: writes}
		switch {
		case found.Finds() && len(found.Setting) > 0:
			how := "your own entry"
			if len(found.Marked) > 0 {
				how = "an entry icebath added"
			}
			add(Item{Group: GroupShells, Title: shell.Title(), Value: strings.Join(cleaned(found.Setting), ", "), State: Good, Key: key,
				Detail: "New " + shell.Title() + " shells find " + filepath.Clean(dir) + " through " + how + "."})
			continue
		case found.Finds():
			add(Item{Group: GroupShells, Title: shell.Title(), Value: "Startup PATH", State: Good, Key: key,
				Detail: "New " + shell.Title() + " shells find " + filepath.Clean(dir) + " in the PATH they start with."})
			continue
		case len(found.Setting) > 0:
			item.State = Warn
			item.Detail = "Some " + shell.Title() + " shells find " + filepath.Clean(dir) + ", but not the shells reading " +
				strs.And(cleaned(found.Lacking)) + "."
			item.Fix = "Set up the shell path to add the PATH entry there."
		default:
			item.State = Bad
			item.Detail = "New " + shell.Title() + " shells do not find " + filepath.Clean(dir) + "."
			item.Fix = "Set up the shell path to add the PATH entry to " + strs.And(cleaned(found.Lacking)) + "."
		}
		switch {
		case writes:
			item.Files = found.Lacking
		case !lined:
			item.Fix = "Add " + filepath.Clean(dir) + " to the " + shell.Title() + " PATH by hand. Its name has characters a startup " +
				"file cannot carry safely."
		default:
			item.Fix = ""
		}
		add(item)
	}
}

// stale reports icebath's PATH entries in startup files for folders that do not exist.
func (s *ShellPath) stale(l look, add func(Item)) {
	for _, gone := range staleLines(l.home) {
		add(Item{Group: GroupShells, Title: "Stale PATH entry", Value: filepath.Clean(gone.rc), State: Warn, Repairs: true,
			Key: "stale:" + gone.rc + ":" + gone.dir, Detail: "An entry icebath added puts the missing folder " + gone.dir + " on PATH.",
			Fix:   "Set up the shell path to remove the entry.",
			Files: []string{gone.rc}})
	}
}

// termuxBin reports whether dir is the bin folder Termux puts on PATH for every shell.
func termuxBin(dir string) bool {
	prefix := proc.TermuxPrefix()
	return prefix != "" && sameFolder(dir, filepath.Join(prefix, "bin"))
}

// cleaned returns paths, each cleaned.
func cleaned(paths []string) []string {
	out := make([]string, len(paths))
	for i, path := range paths {
		out[i] = filepath.Clean(path)
	}
	return out
}

// staleLine is a PATH line icebath added to the startup file rc for the missing folder dir.
type staleLine struct {
	rc, line, dir string
}

// staleLines returns icebath's PATH lines in the startup files in home for folders that do not exist.
func staleLines(home string) []staleLine {
	var out []staleLine
	for _, rc := range install.ShellFiles(home) {
		for _, line := range install.ShellLines(rc) {
			if dir := install.LineFolder(line, home); dir != "" && !fsx.IsDir(dir) {
				out = append(out, staleLine{rc: rc, line: line, dir: dir})
			}
		}
	}
	return out
}

// aliases checks every profile launcher in this settings folder, all launchers for a profile with several, whether shells find the
// launcher folder, and the launchers deleted profiles left behind.
func (s *ShellPath) aliases(l look, add func(Item)) {
	aliases, err := profile.AllAliasesIn(s.config.Dir())
	if err != nil {
		add(Item{Group: GroupLaunchers, Title: "Profile launchers", Value: "Unreadable", State: Warn, Key: "aliases",
			Detail: strs.Full(err.Error())})
		return
	}
	if len(aliases) == 0 {
		return
	}
	dir, err := profile.AliasDir()
	if err != nil {
		add(Item{Group: GroupLaunchers, Title: "Profile launchers", Value: "Unreadable", State: Warn, Key: "aliases",
			Detail: strs.Full(err.Error())})
		return
	}
	found := folderFound(l, dir)
	for _, name := range slices.Sorted(maps.Keys(aliases)) {
		for _, alias := range aliases[name] {
			path, _ := profile.AliasPath(alias)
			item := Item{Group: GroupLaunchers, Title: alias, Value: "Profile " + name, State: Good, Key: "alias:" + alias, Profile: name,
				Detail: filepath.Clean(path) + " starts this settings folder's icebath server on the profile " + name + "."}
			switch {
			case !s.config.Exists(name):
				item.State, item.Repairs, item.Files = Warn, true, []string{path}
				item.Detail = filepath.Clean(path) + " starts the deleted profile " + name + "."
				item.Fix = "Set up the shell path to remove " + filepath.Clean(path) + "."
			case !found:
				item.State = Warn
				item.Detail = "Your shells' PATH lacks the folder " + filepath.Clean(dir) + ", so the launcher runs only by its full path."
				if files := pathFiles(l, dir); len(files) > 0 {
					item.Repairs, item.Files = true, files
					item.Fix = "Set up the shell path to add " + filepath.Clean(dir) + " to your shells' PATH."
				} else {
					item.Fix = "Add " + filepath.Clean(dir) + " to your shells' PATH by hand."
				}
			}
			add(item)
		}
	}
}

// folderFound reports whether new shells in every shell family in use, or the Windows user PATH, find dir.
func folderFound(l look, dir string) bool {
	if runtime.GOOS == "windows" {
		return onUserPath(dir)
	}
	for _, shell := range install.Shells {
		if shell.Used(l.home, l.login) && !shell.Finds(dir, l.home, l.base).Finds() {
			return false
		}
	}
	return true
}

// programs sums up the active profile's programs the agent's commands find, Python sets aside.
func (s *ShellPath) programs(add func(Item)) {
	if s.packages == nil {
		return
	}
	listed, err := s.packages.List(s.config)
	if err != nil {
		return
	}
	var names []string
	for _, p := range listed {
		if p.Version != "" && !p.Python {
			names = append(names, p.Name)
		}
	}
	if len(names) == 0 {
		return
	}
	add(Item{Group: GroupPrograms, Title: "icebath programs", Value: strs.Count(len(names), "program"), State: Note, Key: "programs",
		Profile: s.config.Profile(), Detail: "The agent's commands find " + strs.And(names) + " after the programs on your own PATH, " +
			"so your shells keep running what you installed. /programs lists them."})
}

// computer notes what WSL, a container, Termux and a source checkout change about how shells find icebath.
func (s *ShellPath) computer(l look, add func(Item)) {
	if proc.WSL() {
		item := Item{Group: GroupComputer, Title: "WSL", Value: "Running in WSL", State: Note, Key: "wsl",
			Detail: "Windows keeps its own icebath install, which irm https://icebath.app | iex sets up in PowerShell."}
		if windows := install.Commands("icebath.exe", l.base); len(windows) > 0 {
			item.Detail = "The Windows icebath is on PATH as " + windows[0] + ", and the name icebath starts the WSL icebath."
		}
		add(item)
	}
	if install.Contained() {
		add(Item{Group: GroupComputer, Title: "Container", Value: "Running in a container", State: Note, Key: "container",
			Detail: "Programs started with docker exec skip the shell startup files, so they find icebath only in a folder on the " +
				"image's PATH, such as /usr/local/bin."})
	}
	if prefix := proc.TermuxPrefix(); prefix != "" {
		add(Item{Group: GroupComputer, Title: "Termux", Value: "Running in Termux", State: Note, Key: "termux",
			Detail: "Termux puts " + filepath.Join(prefix, "bin") + " on PATH for every shell, so icebath goes there and the startup " +
				"files stay unchanged."})
	}
	if l.in.Method == install.Checkout {
		add(Item{Group: GroupComputer, Title: "Source checkout", Value: l.in.Checkout, State: Note, Key: "checkout",
			Detail: "This server's program was built from this source checkout."})
	}
}

// running returns how a shell already open on this computer finds icebath after its PATH changed.
func running(l look) string {
	if runtime.GOOS == "windows" {
		return "Start a new shell, or run this in an open PowerShell: $env:Path = [Environment]::GetEnvironmentVariable('Path', " +
			"'User') + ';' + [Environment]::GetEnvironmentVariable('Path', 'Machine')"
	}
	switch install.ShellOf(l.login) {
	case install.Zsh:
		return "Start a new shell, or run exec zsh in an open shell."
	case install.Bash:
		return "Start a new shell, or run exec bash -l in an open shell."
	case install.Fish:
		return "Start a new shell, or run exec fish in an open shell."
	case install.Nu:
		return "Start a new shell, or run exec nu in an open shell."
	case install.Csh:
		return "Start a new shell, or run exec " + filepath.Base(l.login) + " in an open shell."
	case install.Pwsh:
		return "Start a new shell, or run exec pwsh -Login in an open shell."
	}
	return "Start a new shell, or run . ~/.profile in an open shell."
}
