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

// State represents the status of a report item.
type State string

const (
	// Good indicates the item is configured and working.
	Good State = "good"
	// Warn indicates partial configuration or a non-fatal issue.
	Warn State = "warn"
	// Bad indicates a missing or broken configuration.
	Bad State = "bad"
	// Note indicates informational status.
	Note State = "note"
)

// Report section group names in display order.
const (
	GroupIcebath     = "icebath"
	GroupShells      = "Shells"
	GroupProfiles    = "Profile commands"
	GroupCompletions = "Completions"
	GroupPrograms    = "Programs"
	GroupComputer    = "This computer"
)

// Item represents one entry in a shell PATH report.
type Item struct {
	Group, Title string
	// Value is the inspected path, file, or status value.
	Value string
	State State
	// Detail and Fix provide full-sentence explanation and remediation text (Fix is empty if none needed).
	Detail, Fix string
	// Repairs is true when SetUp can repair this item.
	Repairs bool
	// Key is the stable identifier used by doctor checks.
	Key string
	// Files lists paths modified when repairing this item (UserPath represents the Windows user PATH).
	Files []string
}

// UserPath identifies the Windows user PATH registry value for SetUp file filtering.
const UserPath = `HKEY_CURRENT_USER\Environment\Path`

// Files returns deduplicated file paths across all repairable report items.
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

// Report describes how shells on this machine resolve icebath, profile commands, and completions.
type Report struct {
	Items []Item
	// Running provides instructions for reloading the current shell if needed, or empty if already resolved.
	Running string
	// Settling describes active background first-start post-install work, or empty when idle.
	Settling string
}

// Repairable reports whether any item has a repairable Warn or Bad state.
func (r Report) Repairable() bool {
	return slices.ContainsFunc(r.Items, func(it Item) bool { return it.Repairs && (it.State == Warn || it.State == Bad) })
}

// look caches environment inspection results for a single Report or SetUp pass.
type look struct {
	in    install.Install
	home  string
	login string
	// base contains the current process PATH entries.
	base []string
	// bin is the launcher directory and launcher is the icebath command path.
	bin, launcher string
	// commands lists all icebath binaries found on PATH in resolution order.
	commands []string
	// stewarded is true when a package manager owns the first icebath binary on PATH.
	stewarded bool
}

// binOf returns the install launcher directory (recorded launcher dir, system bin for root/system installs, or user local bin).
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

// Folders returns existing directories that icebath adds to user PATH (binary dir, profile alias dir, and rc-configured dirs).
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

// runs reports whether cmd resolves to the same binary as program.
func runs(cmd, program string) bool {
	return program != "" && fsx.Resolved(install.Leads(cmd)) == fsx.Resolved(program)
}

// folder returns the PATH directory expected to expose the running icebath binary.
func (l look) folder() string {
	switch {
	case l.stewarded:
		return filepath.Dir(l.commands[0])
	case runtime.GOOS == "windows":
		return filepath.Dir(l.in.Program)
	}
	return l.bin
}

// Report inspects shell PATH, launchers, profile commands, and completions without modifying files.
func (s *ShellPath) Report(ctx context.Context) Report {
	l := s.look()
	r := Report{Settling: s.Settling()}
	add := func(it Item) { r.Items = append(r.Items, it) }
	in := l.in
	if in.Program == "" {
		add(Item{Group: GroupIcebath, Title: "Program", State: Bad, Key: "program",
			Detail: "Could not determine the icebath binary path to add to PATH."})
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

// command inspects PATH resolution for icebath, shadowed binaries, and the install launcher.
func (s *ShellPath) command(l look, add func(Item)) {
	in := l.in
	// Collect files modified when setting up the launcher and its PATH directory.
	var files []string
	if l.launcher != "" && !l.stewarded && !runs(l.launcher, in.Program) {
		files = append(files, l.launcher)
	}
	files = append(files, pathFiles(l, l.folder())...)
	switch {
	case len(l.commands) == 0:
		item := Item{Group: GroupIcebath, Title: "On PATH", Value: "Not found", State: Bad, Key: "missing",
			Detail: "icebath is not in any PATH directory, so shells cannot run it by name."}
		if len(files) > 0 {
			item.Repairs, item.Files = true, files
			item.Fix = "Setup places the icebath command in " + l.folder() + " and adds that directory to your shell PATH."
		}
		add(item)
	case runs(l.commands[0], in.Program):
		add(Item{Group: GroupIcebath, Title: "On PATH", Value: l.commands[0], State: Good, Key: "found",
			Detail: "The first icebath command on PATH runs this binary."})
	default:
		other := install.Leads(l.commands[0])
		item := Item{Group: GroupIcebath, Title: "On PATH", Value: l.commands[0] + " → " + other, State: Warn, Key: "other",
			Detail: "The first icebath command on PATH runs a different binary."}
		if len(files) > 0 && (!slices.ContainsFunc(l.commands, func(cmd string) bool { return runs(cmd, in.Program) }) || runtime.GOOS != "windows") {
			item.Repairs, item.Files = true, files
			item.Fix = "Setup puts " + l.folder() + " ahead of it on your shell PATH. Remove " + other + " if you no longer need it."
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
			Detail: "Also on PATH after the first match, so shells only run it by full path."})
	}
	if l.launcher == "" || l.stewarded {
		return
	}
	info, err := os.Lstat(l.launcher)
	switch {
	case err != nil:
		add(Item{Group: GroupIcebath, Title: "Command", Value: l.launcher, State: Bad, Repairs: true, Key: "command",
			Detail: "No icebath command exists in " + l.bin + ".", Fix: "Setup creates a link pointing to " + in.Program + ".",
			Files: []string{l.launcher}})
	case runs(l.launcher, in.Program):
		add(Item{Group: GroupIcebath, Title: "Command", Value: l.launcher, State: Good, Key: "command", Detail: "Runs this binary."})
	case info.Mode()&os.ModeSymlink != 0 && !fsx.Exists(l.launcher):
		target, _ := os.Readlink(l.launcher)
		add(Item{Group: GroupIcebath, Title: "Command", Value: l.launcher, State: Bad, Repairs: true, Key: "command",
			Detail: "Points to " + target + ", which does not exist.", Fix: "Setup updates it to point to " + in.Program + ".",
			Files: []string{l.launcher}})
	default:
		other := install.Leads(l.launcher)
		add(Item{Group: GroupIcebath, Title: "Command", Value: l.launcher + " → " + other, State: Warn, Repairs: true, Key: "command",
			Detail: "Runs a different binary.", Fix: "Setup updates it to point to " + in.Program + " if " + other + " is an icebath binary.",
			Files: []string{l.launcher}})
	}
}

// onUserPath reports whether the Windows user PATH registry entry includes dir.
func onUserPath(dir string) bool {
	return slices.ContainsFunc(install.UserPath(), func(entry string) bool { return sameFolder(entry, dir) })
}

// sameFolder reports whether a and b refer to the same directory path.
func sameFolder(a, b string) bool {
	a, b = strings.TrimRight(filepath.Clean(a), `\/`), strings.TrimRight(filepath.Clean(b), `\/`)
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

// userPath reports whether the Windows user PATH includes the binary directory.
func (s *ShellPath) userPath(l look, add func(Item)) {
	dir := l.folder()
	if l.stewarded {
		add(Item{Group: GroupShells, Title: "User PATH", Value: l.commands[0], State: Good, Key: "userpath",
			Detail: "Terminals find icebath via the command provided by " + l.in.Steward + "."})
		return
	}
	if onUserPath(dir) {
		add(Item{Group: GroupShells, Title: "User PATH", Value: dir, State: Good, Key: "userpath",
			Detail: "New terminals (cmd, PowerShell, and Git shells) can find icebath."})
		return
	}
	add(Item{Group: GroupShells, Title: "User PATH", Value: dir, State: Bad, Repairs: true, Key: "userpath",
		Detail: "User PATH does not include the binary directory, so new terminals cannot find icebath.",
		Fix:    "Setup prepends it to the user PATH and notifies Windows so new terminals find it.", Files: []string{UserPath}})
}

// pathFiles returns the configuration files (or UserPath on Windows) needed to put dir on PATH.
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

// everyone reports whether root configures the shared system bin directory via /etc/profile.d.
func everyone(dir string) bool {
	return os.Getuid() == 0 && sameFolder(dir, install.Bin(true))
}

// shells checks whether each active shell family finds the binary directory and reports stale PATH entries.
func (s *ShellPath) shells(l look, add func(Item)) {
	dir := l.folder()
	// Root configures the shared binary directory globally in /etc/profile.d instead of per-shell rc files.
	if files := pathFiles(l, dir); everyone(dir) && len(files) > 0 {
		add(Item{Group: GroupShells, Title: "Every sign-in", Value: install.ProfileScript, State: Bad, Repairs: true, Key: "profile.d",
			Detail: "No sign-in script adds " + dir + " to PATH.", Fix: "Setup adds the PATH entry to " + install.ProfileScript + ".",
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
		item := Item{Group: GroupShells, Title: shell.Title(), Value: strings.Join(cleaned(found.Lacking), ", "), Key: key, Repairs: writes}
		switch {
		case found.Finds() && len(found.Setting) > 0:
			how := "a custom entry"
			if len(found.Marked) > 0 {
				how = "an entry added by icebath"
			}
			add(Item{Group: GroupShells, Title: shell.Title(), Value: strings.Join(cleaned(found.Setting), ", "), State: Good, Key: key,
				Detail: "New " + shell.Title() + " shells find " + filepath.Clean(dir) + " via " + how + "."})
			continue
		case found.Finds():
			add(Item{Group: GroupShells, Title: shell.Title(), Value: "Startup PATH", State: Good, Key: key,
				Detail: "New " + shell.Title() + " shells find " + filepath.Clean(dir) + " on their initial PATH."})
			continue
		case len(found.Setting) > 0:
			item.State = Warn
			item.Detail = "Some " + shell.Title() + " shells find " + filepath.Clean(dir) + ", but not shells reading " +
				strs.And(cleaned(found.Lacking)) + "."
			item.Fix = "Setup adds the PATH entry there."
		default:
			item.State = Bad
			item.Detail = "New " + shell.Title() + " shells do not find " + filepath.Clean(dir) + "."
			item.Fix = "Setup adds the PATH entry to " + strs.And(cleaned(found.Lacking)) + "."
		}
		switch {
		case writes:
			item.Files = found.Lacking
		case !lined:
			item.Fix = "Add " + filepath.Clean(dir) + " to its PATH manually; startup files cannot reference this directory name."
		default:
			item.Fix = ""
		}
		add(item)
	}
	for _, gone := range staleLines(l.home) {
		add(Item{Group: GroupShells, Title: "Stale PATH entry", Value: filepath.Clean(gone.rc), State: Warn, Repairs: true,
			Key: "stale:" + gone.rc + ":" + gone.dir, Detail: "An icebath entry adds missing directory " + gone.dir + " to PATH.",
			Fix:   "Setup removes the stale entry or recreates the directory if it is for this install.",
			Files: []string{gone.rc}})
	}
}

// termuxBin reports whether dir is Termux's built-in bin directory.
func termuxBin(dir string) bool {
	prefix := proc.TermuxPrefix()
	return prefix != "" && sameFolder(dir, filepath.Join(prefix, "bin"))
}

// cleaned returns filepath.Clean applied to each path in paths.
func cleaned(paths []string) []string {
	out := make([]string, len(paths))
	for i, path := range paths {
		out[i] = filepath.Clean(path)
	}
	return out
}

// stale describes an icebath PATH line pointing to a missing directory.
type stale struct {
	rc, line, dir string
}

// staleLines finds icebath PATH entries in startup files targeting missing directories.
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

// aliases reports the shell commands that open a profile in this data folder, every one of a profile that has several, their PATH
// availability, and the commands left by deleted profiles.
func (s *ShellPath) aliases(l look, add func(Item)) {
	aliases, err := profile.AllAliasesIn(s.config.Dir())
	if err != nil {
		add(Item{Group: GroupProfiles, Title: "Profile commands", Value: "Unreadable", State: Warn, Key: "aliases",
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
		for _, alias := range aliases[name] {
			path, _ := profile.AliasPath(alias)
			item := Item{Group: GroupProfiles, Title: alias, Value: "Opens profile " + name, State: Good, Key: "alias:" + alias,
				Detail: path}
			switch {
			case !s.config.Exists(name):
				item.State, item.Repairs, item.Files = Warn, true, []string{path}
				item.Detail = "Targets deleted profile " + name + "."
				item.Fix = "Setup removes " + filepath.Clean(path) + "."
			case !found:
				item.State = Warn
				item.Detail = "Directory " + filepath.Clean(dir) + " is not on your shell PATH, so it only runs by full path."
				if files := pathFiles(l, dir); len(files) > 0 {
					item.Repairs, item.Files = true, files
					item.Fix = "Setup adds " + filepath.Clean(dir) + " to PATH."
				}
			}
			add(item)
		}
	}
}

// folderFound reports whether active shells (or Windows user PATH) include dir.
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

// completions checks whether tab completion scripts and sourcing lines are installed for active shells.
func (s *ShellPath) completions(l look, add func(Item)) {
	if !s.config.GetBool(shellpathconfig.Completions) {
		add(Item{Group: GroupCompletions, Title: "Completions", Value: "Off", State: Note, Key: "completions",
			Detail: "Completions are disabled in /settings under Shell commands."})
		return
	}
	for _, c := range install.Completions(l.home) {
		if !completes(c, l.home, l.login) {
			continue
		}
		key := "completion:" + string(c.Shell)
		loaded := len(c.RC) == 0 || slices.ContainsFunc(c.RC, func(rc string) bool { return slices.Contains(install.ShellLines(rc), c.Line) })
		if fsx.IsFile(c.Path) && loaded {
			add(Item{Group: GroupCompletions, Title: c.Shell.Title(), Value: filepath.Clean(c.Path), State: Good, Key: key,
				Detail: "Tab completes icebath commands, flags, and arguments."})
			continue
		}
		files := []string{c.Path}
		for _, rc := range c.RC {
			if !slices.Contains(install.ShellLines(rc), c.Line) {
				files = append(files, rc)
			}
		}
		add(Item{Group: GroupCompletions, Title: c.Shell.Title(), Value: filepath.Clean(c.Path), State: Note, Repairs: true, Key: key,
			Detail: "icebath completions are not installed for " + c.Shell.Title() + ".", Fix: "Setup writes the completion files.", Files: files})
	}
}

// programs summarizes managed non-Python programs exposed to agent commands.
func (s *ShellPath) programs(l look, add func(Item)) {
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
		Detail: "Agent commands search " + strs.And(names) + " after your existing PATH binaries, so your interactive shells keep " +
			"using your own installs. Run /programs to list them."})
}

// computer reports environment-specific PATH details for WSL, containers, Termux, and source checkouts.
func (s *ShellPath) computer(l look, add func(Item)) {
	if terminal.InWSL() {
		item := Item{Group: GroupComputer, Title: "WSL", Value: "Running in WSL", State: Note, Key: "wsl",
			Detail: "Windows has its own icebath install: in PowerShell, irm https://icebath.app | iex."}
		if windows := install.Commands("icebath.exe", l.base); len(windows) > 0 {
			item.Detail = "Windows icebath is on PATH as icebath.exe at " + windows[0] + ". Running icebath uses this WSL install."
		}
		add(item)
	}
	if install.Contained() {
		add(Item{Group: GroupComputer, Title: "Container", Value: "Running in a container", State: Note, Key: "container",
			Detail: "Commands started with docker exec skip shell startup files and only find icebath in the image PATH " +
				"(such as /usr/local/bin)."})
	}
	if prefix := proc.TermuxPrefix(); prefix != "" {
		add(Item{Group: GroupComputer, Title: "Termux", Value: "Running in Termux", State: Note, Key: "termux",
			Detail: "Termux adds " + filepath.Join(prefix, "bin") + " to PATH for all shells, so the icebath binary goes there " +
				"without modifying startup files."})
	}
	if l.in.Method == install.Checkout {
		add(Item{Group: GroupComputer, Title: "Source checkout", Value: l.in.Checkout, State: Note, Key: "checkout",
			Detail: "Built from a source checkout; run ./setup-icebath.sh there to rebuild and publish."})
	}
}

// running returns instructions for reloading the current shell's environment to pick up PATH changes.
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
