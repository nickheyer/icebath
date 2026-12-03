package shellpath

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/install"
	"github.com/nickheyer/icebath/v2/internal/profile"
	shellpathconfig "github.com/nickheyer/icebath/v2/internal/shellpath/config"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// How a row of the report stands
type State string

const (
	// Set up and working
	Good State = "good"
	// Works, or works in part, and something needs a look
	Warn State = "warn"
	// Does not work
	Bad State = "bad"
	// A fact worth knowing
	Note State = "note"
)

// Parts of the report, in the order it lists them
const (
	GroupIcebath     = "icebath"
	GroupShells      = "Shells"
	GroupProfiles    = "Commands of profiles"
	GroupCompletions = "Completions"
	GroupPrograms    = "Programs"
	GroupComputer    = "This computer"
)

// One thing the report says
type Item struct {
	Group, Title string
	// What it is of, such as a file or a folder, as a person reads it
	Value string
	State State
	// More about it and what to do about it, whole sentences; Fix empty when nothing is to be done
	Detail, Fix string
	// Setting up puts it right
	Repairs bool
	// Name of the row, the same from one look to the next, which a finding of the doctor is keyed by
	Key string
	// Files lists every file the row's setup writes. UserPath means the Windows user PATH.
	Files []string
}

// UserPath is the Windows user PATH's registry value. Setup writes it like a file.
const UserPath = `HKEY_CURRENT_USER\Environment\Path`

// Files returns every file the setup writes for the repairable rows, each once.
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

// How the shells of this computer find icebath and the commands of the profiles
type Report struct {
	Items []Item
	// What the person does for the shell they are in, empty when it finds this icebath already
	Running string
	// What the first start after an install does now, empty when nothing
	Settling string
}

// Whether any row is wrong in a way setting up puts right
func (r Report) Repairable() bool {
	return slices.ContainsFunc(r.Items, func(it Item) bool { return it.Repairs && (it.State == Warn || it.State == Bad) })
}

// What a report looks at, read once
type look struct {
	in    install.Install
	home  string
	login string
	// PATH the shells of the person start with, as this process has it
	base []string
	// Folder of the command of this install, and its command there
	bin, launcher string
	// The icebaths the PATH finds, in order
	commands []string
	// A package manager holds the program and gives it the command the PATH finds first
	stewarded bool
}

// Folder of the commands of the install: the one its installer recorded, /usr/local/bin for an install for everyone and for root in a
// container, else ~/.local/bin, where the shell commands of the profiles are too
func binOf(in install.Install) string {
	if len(in.Stamp.Launchers) > 0 {
		return filepath.Dir(in.Stamp.Launchers[0])
	}
	if in.System() || install.Contained() && os.Getuid() == 0 {
		return install.Bin(true)
	}
	return install.Bin(false)
}

func (s *ShellPath) look() look {
	in := install.Current()
	home, _ := os.UserHomeDir()
	l := look{in: in, home: home, login: install.LoginShell(), base: filepath.SplitList(os.Getenv("PATH")), bin: binOf(in)}
	if runtime.GOOS != "windows" {
		l.launcher = filepath.Join(l.bin, install.ProgramName(runtime.GOOS))
	}
	l.commands = install.Commands("icebath", l.base)
	l.stewarded = in.Steward != "" && len(l.commands) > 0 && runs(l.commands[0], in.Program)
	return l
}

// Folders icebath puts on the person's PATH that are there: the folder of the command of this install, that of the profiles' commands,
// and those the lines icebath added to startup files name
func (s *ShellPath) Folders() []string {
	l := s.look()
	out := []string{l.folder()}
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

// Whether a command runs the program
func runs(cmd, program string) bool {
	return program != "" && fsx.Resolved(install.Leads(cmd)) == fsx.Resolved(program)
}

// Folder the PATH must hold for a shell to run the program: that of the command a package manager gives it, else the folder of its
// command, or on Windows the program's own
func (l look) folder() string {
	switch {
	case l.stewarded:
		return filepath.Dir(l.commands[0])
	case runtime.GOOS == "windows":
		return filepath.Dir(l.in.Program)
	}
	return l.bin
}

// How the shells of this computer find icebath, the commands of the profiles and the completions, read without changing anything
func (s *ShellPath) Report(ctx context.Context) Report {
	l := s.look()
	r := Report{Settling: s.Settling()}
	add := func(it Item) { r.Items = append(r.Items, it) }
	in := l.in
	if in.Program == "" {
		add(Item{Group: GroupIcebath, Title: "Program", State: Bad, Key: "program",
			Detail: "This computer does not say where the program of icebath is, so nothing can put it on PATH."})
		return r
	}
	add(Item{Group: GroupIcebath, Title: "Program", Value: in.Program, State: Note, Key: "program", Detail: in.Said() + "."})
	s.command(l, add)
	if runtime.GOOS == "windows" {
		s.userPath(l, add)
	} else {
		s.shells(l, add)
	}
	s.aliases(l, add)
	s.completions(l, add)
	s.programs(l, add)
	s.computer(l, add)
	if len(l.commands) == 0 || !runs(l.commands[0], in.Program) {
		r.Running = running(l)
	}
	return r
}

// What the PATH of this process finds as icebath, the other icebaths it holds, and the command of the install in its folder
func (s *ShellPath) command(l look, add func(Item)) {
	in := l.in
	// The command and the lines or the user PATH that put its folder on PATH
	var files []string
	if l.launcher != "" && !l.stewarded && !runs(l.launcher, in.Program) {
		files = append(files, l.launcher)
	}
	files = append(files, pathFiles(l, l.folder())...)
	switch {
	case len(l.commands) == 0:
		item := Item{Group: GroupIcebath, Title: "On PATH", Value: "Not found", State: Bad, Key: "missing",
			Detail: "No folder of the PATH holds an icebath, so a shell does not run it by its name."}
		if len(files) > 0 {
			item.Repairs, item.Files = true, files
			item.Fix = "Set up puts the command of icebath in " + l.folder() + " and that folder on the PATH of your shells."
		}
		add(item)
	case runs(l.commands[0], in.Program):
		add(Item{Group: GroupIcebath, Title: "On PATH", Value: l.commands[0], State: Good, Key: "found",
			Detail: "The icebath a shell finds first runs this program."})
	default:
		other := install.Leads(l.commands[0])
		item := Item{Group: GroupIcebath, Title: "On PATH", Value: l.commands[0] + " → " + other, State: Warn, Key: "other",
			Detail: "The icebath a shell finds first runs another program than this one."}
		if len(files) > 0 && (!slices.ContainsFunc(l.commands, func(cmd string) bool { return runs(cmd, in.Program) }) || runtime.GOOS != "windows") {
			item.Repairs, item.Files = true, files
			item.Fix = "Set up puts " + l.folder() + " ahead of it on the PATH of your shells; remove " + other + " if you no longer want it."
		} else {
			item.Fix = "Remove " + other + ", or put " + l.folder() + " ahead of " + filepath.Dir(l.commands[0]) + " on PATH."
		}
		add(item)
	}
	for _, cmd := range l.commands[min(1, len(l.commands)):] {
		if runs(cmd, in.Program) {
			continue
		}
		add(Item{Group: GroupIcebath, Title: "Another icebath", Value: cmd + " → " + install.Leads(cmd), State: Note, Key: "shadow:" + cmd,
			Detail: "This icebath is on PATH too, after the first one, so a shell runs it only by its whole path."})
	}
	if l.launcher == "" || l.stewarded {
		return
	}
	info, err := os.Lstat(l.launcher)
	switch {
	case err != nil:
		add(Item{Group: GroupIcebath, Title: "Command", Value: l.launcher, State: Bad, Repairs: true, Key: "command",
			Detail: "There is no command icebath in " + l.bin + ".", Fix: "Set up makes it, leading to " + in.Program + ".",
			Files: []string{l.launcher}})
	case runs(l.launcher, in.Program):
		add(Item{Group: GroupIcebath, Title: "Command", Value: l.launcher, State: Good, Key: "command", Detail: "It runs this program."})
	case info.Mode()&os.ModeSymlink != 0 && !fsx.Exists(l.launcher):
		target, _ := os.Readlink(l.launcher)
		add(Item{Group: GroupIcebath, Title: "Command", Value: l.launcher, State: Bad, Repairs: true, Key: "command",
			Detail: "It leads to " + target + ", which is gone.", Fix: "Set up makes it lead to " + in.Program + ".",
			Files: []string{l.launcher}})
	default:
		other := install.Leads(l.launcher)
		add(Item{Group: GroupIcebath, Title: "Command", Value: l.launcher + " → " + other, State: Warn, Repairs: true, Key: "command",
			Detail: "It runs another program than this one.", Fix: "Set up makes it lead to " + in.Program + " when " + other + " is an icebath.",
			Files: []string{l.launcher}})
	}
}

// Whether the user PATH of the registry holds the folder, as written or expanded
func onUserPath(dir string) bool {
	return slices.ContainsFunc(install.UserPath(), func(entry string) bool { return sameFolder(entry, dir) })
}

// Whether two names of folders name one, case aside where the system ignores it and a separator at the end aside
func sameFolder(a, b string) bool {
	a, b = strings.TrimRight(filepath.Clean(a), `\/`), strings.TrimRight(filepath.Clean(b), `\/`)
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

// The user PATH of Windows, which every shell of the user starts with: whether it holds the folder of the program
func (s *ShellPath) userPath(l look, add func(Item)) {
	dir := l.folder()
	if l.stewarded {
		add(Item{Group: GroupShells, Title: "User PATH", Value: l.commands[0], State: Good, Key: "userpath",
			Detail: "Terminals find icebath through the command " + l.in.Steward + " gives it."})
		return
	}
	if onUserPath(dir) {
		add(Item{Group: GroupShells, Title: "User PATH", Value: dir, State: Good, Key: "userpath",
			Detail: "Every terminal opened from now on finds icebath: cmd, PowerShell and the shells of Git."})
		return
	}
	add(Item{Group: GroupShells, Title: "User PATH", Value: dir, State: Bad, Repairs: true, Key: "userpath",
		Detail: "The user PATH does not hold the folder of the program, so a new terminal does not find icebath.",
		Fix:    "Set up puts it first on the user PATH and tells Windows, so terminals opened next find it.", Files: []string{UserPath}})
}

// pathFiles returns the files putOnPath writes to put the folder on PATH, UserPath on Windows.
func pathFiles(l look, dir string) []string {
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

// everyone reports whether root puts the folder on PATH for every sign-in, through the /etc/profile.d script.
func everyone(dir string) bool {
	return os.Getuid() == 0 && sameFolder(dir, install.Bin(true))
}

// Each family of shells the person uses: whether a new shell of it finds the folder of the command, and the lines icebath added whose
// folder is gone
func (s *ShellPath) shells(l look, add func(Item)) {
	dir := l.folder()
	// Root puts the shared commands folder on PATH through one script, in place of each shell's startup files
	if files := pathFiles(l, dir); everyone(dir) && len(files) > 0 {
		add(Item{Group: GroupShells, Title: "Every sign-in", Value: install.ProfileScript, State: Bad, Repairs: true, Key: "profile.d",
			Detail: "No sign-in puts " + dir + " on PATH.", Fix: "Set up adds the line that puts it on PATH to " + install.ProfileScript + ".",
			Files: files})
	}
	for _, shell := range install.Shells {
		if !shell.Used(l.home, l.login) {
			continue
		}
		found := shell.Finds(dir, l.home, l.base)
		key := "shell:" + string(shell)
		lined := install.PathLine(shell, dir, l.home) != ""
		writes := lined && !everyone(dir) && !termuxBin(dir)
		item := Item{Group: GroupShells, Title: shell.Title(), Value: strings.Join(tildes(found.Lacking), ", "), Key: key, Repairs: writes}
		switch {
		case found.Finds() && len(found.Setting) > 0:
			how := "a line you wrote"
			if len(found.Marked) > 0 {
				how = "a line icebath added"
			}
			add(Item{Group: GroupShells, Title: shell.Title(), Value: strings.Join(tildes(found.Setting), ", "), State: Good, Key: key,
				Detail: "A new " + shell.Title() + " finds " + fsx.Tilde(dir) + " through " + how + "."})
			continue
		case found.Finds():
			add(Item{Group: GroupShells, Title: shell.Title(), Value: "The PATH it starts with", State: Good, Key: key,
				Detail: "A new " + shell.Title() + " finds " + fsx.Tilde(dir) + " on the PATH it starts with."})
			continue
		case len(found.Setting) > 0:
			item.State = Warn
			item.Detail = "Some shells of " + shell.Title() + " find " + fsx.Tilde(dir) + ", and those that read " +
				strs.And(tildes(found.Lacking)) + " do not."
			item.Fix = "Set up adds the line that puts it on PATH there."
		default:
			item.State = Bad
			item.Detail = "A new " + shell.Title() + " does not find " + fsx.Tilde(dir) + "."
			item.Fix = "Set up adds the line that puts it on PATH to " + strs.And(tildes(found.Lacking)) + "."
		}
		switch {
		case writes:
			item.Files = found.Lacking
		case !lined:
			item.Fix = "Put " + fsx.Tilde(dir) + " on its PATH yourself, as a startup file can't hold its name."
		default:
			item.Fix = ""
		}
		add(item)
	}
	for _, gone := range staleLines(l.home) {
		add(Item{Group: GroupShells, Title: "Line of a folder that is gone", Value: fsx.Tilde(gone.rc), State: Warn, Repairs: true,
			Key: "stale:" + gone.rc + ":" + gone.dir, Detail: "A line icebath added puts " + gone.dir + " on PATH, and that folder is gone.",
			Fix:   "Set up takes the line out, or makes the folder again when it is the folder of this icebath's command.",
			Files: []string{gone.rc}})
	}
}

// termuxBin reports whether the folder is Termux's bin folder, which every Termux shell has on PATH.
func termuxBin(dir string) bool {
	prefix := proc.TermuxPrefix()
	return prefix != "" && sameFolder(dir, filepath.Join(prefix, "bin"))
}

// Paths as a person reads them, the home written ~
func tildes(paths []string) []string {
	out := make([]string, len(paths))
	for i, path := range paths {
		out[i] = fsx.Tilde(path)
	}
	return out
}

// A line icebath added that puts a folder that is gone on PATH
type stale struct {
	rc, line, dir string
}

// Lines icebath added to the startup files of the home whose folder is gone
func staleLines(home string) []stale {
	var out []stale
	for _, rc := range install.ShellFiles(home) {
		for _, line := range install.ShellLines(rc) {
			if dir := install.LineFolder(line, home); dir != "" && !fsx.IsDir(dir) {
				out = append(out, stale{rc: rc, line: line, dir: dir})
			}
		}
	}
	return out
}

// Shell commands of the profiles: whether a shell finds their folder, and those of profiles that are gone
func (s *ShellPath) aliases(l look, add func(Item)) {
	aliases, err := profile.Aliases()
	if err != nil {
		add(Item{Group: GroupProfiles, Title: "Commands of profiles", Value: "Can't be read", State: Warn, Key: "aliases",
			Detail: strs.Sentence(err.Error())})
		return
	}
	if len(aliases) == 0 {
		return
	}
	dir, err := profile.AliasDir()
	if err != nil {
		return
	}
	found := folderFound(l, dir)
	for _, name := range slices.Sorted(maps.Keys(aliases)) {
		alias := aliases[name]
		path, _ := profile.AliasPath(alias)
		item := Item{Group: GroupProfiles, Title: alias, Value: "Opens the profile " + name, State: Good, Key: "alias:" + alias,
			Detail: path}
		switch {
		case !s.config.Exists(name):
			item.State, item.Repairs, item.Files = Warn, true, []string{path}
			item.Detail = "It opens the profile " + name + ", which is gone."
			item.Fix = "Set up removes " + fsx.Tilde(path) + "."
		case !found:
			item.State = Warn
			item.Detail = "Its folder " + fsx.Tilde(dir) + " is not on the PATH of your shells, so it runs only by its whole path."
			if files := pathFiles(l, dir); len(files) > 0 {
				item.Repairs, item.Files = true, files
				item.Fix = "Set up puts " + fsx.Tilde(dir) + " on PATH."
			}
		}
		add(item)
	}
}

// Whether the shells of the person find the folder: the user PATH on Windows; elsewhere the login shell, or every family used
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

// The completions of the shells the person uses: whether each is written
func (s *ShellPath) completions(l look, add func(Item)) {
	if !s.config.GetBool(shellpathconfig.Completions) {
		add(Item{Group: GroupCompletions, Title: "Completions", Value: "Off", State: Note, Key: "completions",
			Detail: "Completions are turned off in /settings under Shell commands."})
		return
	}
	for _, c := range install.Completions(l.home) {
		if !completes(c, l.home, l.login) {
			continue
		}
		key := "completion:" + string(c.Shell)
		loaded := len(c.RC) == 0 || slices.ContainsFunc(c.RC, func(rc string) bool { return slices.Contains(install.ShellLines(rc), c.Line) })
		if fsx.IsFile(c.Path) && loaded {
			add(Item{Group: GroupCompletions, Title: c.Shell.Title(), Value: fsx.Tilde(c.Path), State: Good, Key: key,
				Detail: "Pressing tab completes the commands, flags and arguments of icebath."})
			continue
		}
		files := []string{c.Path}
		for _, rc := range c.RC {
			if !slices.Contains(install.ShellLines(rc), c.Line) {
				files = append(files, rc)
			}
		}
		add(Item{Group: GroupCompletions, Title: c.Shell.Title(), Value: fsx.Tilde(c.Path), State: Note, Repairs: true, Key: key,
			Detail: "The completions of icebath are not written for " + c.Shell.Title() + ".", Fix: "Set up writes them.", Files: files})
	}
}

// The programs the package manager installed, which the agent's commands find and the person's shells do not
func (s *ShellPath) programs(l look, add func(Item)) {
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
	add(Item{Group: GroupPrograms, Title: "Programs of icebath", Value: strs.Count(len(names), "program"), State: Note, Key: "programs",
		Detail: "The commands the agent runs find " + strs.And(names) + " after your own programs of those names; your shells do not, " +
			"so what you installed yourself stays what you run. /programs lists them."})
}

// What of this computer changes how a shell finds icebath: WSL, a container, Termux, a checkout
func (s *ShellPath) computer(l look, add func(Item)) {
	if terminal.InWSL() {
		item := Item{Group: GroupComputer, Title: "WSL", Value: "This icebath runs in WSL", State: Note, Key: "wsl",
			Detail: "Windows has its own install of icebath: in PowerShell, irm https://icebath.app | iex."}
		if windows := install.Commands("icebath.exe", l.base); len(windows) > 0 {
			item.Detail = "The icebath of Windows is on PATH here as icebath.exe, at " + windows[0] + "; typing icebath runs this one."
		}
		add(item)
	}
	if install.Contained() {
		add(Item{Group: GroupComputer, Title: "Container", Value: "This icebath runs in a container", State: Note, Key: "container",
			Detail: "A command started with docker exec reads no startup file, so it finds icebath only in a folder of the PATH the image " +
				"sets, such as /usr/local/bin."})
	}
	if prefix := proc.TermuxPrefix(); prefix != "" {
		add(Item{Group: GroupComputer, Title: "Termux", Value: "This icebath runs in Termux", State: Note, Key: "termux",
			Detail: "Termux puts " + filepath.Join(prefix, "bin") + " on the PATH of every shell it starts, so the command icebath goes there and " +
				"no startup file needs a line."})
	}
	if l.in.Method == install.Checkout {
		add(Item{Group: GroupComputer, Title: "Source checkout", Value: l.in.Checkout, State: Note, Key: "checkout",
			Detail: "This program was built in a source checkout; ./setup-icebath.sh there builds it again and publishes it."})
	}
}

// What the person runs in the shell they are in so it finds icebath once it is set up: the startup file of their login shell read
// again, or on Windows the user PATH read again
func running(l look) string {
	if runtime.GOOS == "windows" {
		return "Open a new terminal, or in this PowerShell run: $env:Path = [Environment]::GetEnvironmentVariable('Path', 'User') + ';' + " +
			"[Environment]::GetEnvironmentVariable('Path', 'Machine')"
	}
	switch install.ShellOf(l.login) {
	case install.Zsh:
		return "Open a new terminal, or run exec zsh in this one."
	case install.Bash:
		return "Open a new terminal, or run exec bash -l in this one."
	case install.Fish:
		return "Open a new terminal, or run exec fish in this one."
	case install.Nu:
		return "Open a new terminal, or run exec nu in this one."
	case install.Csh:
		return "Open a new terminal, or run exec " + filepath.Base(l.login) + " in this one."
	case install.Pwsh:
		return "Open a new terminal, or run exec pwsh -Login in this one."
	}
	return "Open a new terminal, or run . ~/.profile in this one."
}
