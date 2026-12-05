package uninstall

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/install"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/uninstall"
	uninstallconfig "github.com/nickheyer/icebath/v2/internal/uninstall/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// look is the pause between checks of whether the processes asked to end have exited.
const look = 200 * time.Millisecond

// head is how many bytes of a file are read to find the text that marks it as an icebath file.
const head = 16384

type left struct {
	terminal *terminal.Terminal
	mu       sync.Mutex
	// presence is this process's entry in the icebath process registry, through which an uninstall asks the other processes to end. It is
	// nil until main.go sets it, and then the other processes are ended without being asked.
	presence *install.Presence
}

// Others ends the other terminals and servers an uninstall removes, asking them through this process's registry entry.
type Others struct {
	left *left
}

func Register(host *uninstall.Uninstall, tm *terminal.Terminal) Others {
	l := &left{terminal: tm}
	host.Register(l)
	return Others{left: l}
}

// Presence sets this process's entry in the icebath process registry, through which an uninstall asks the other terminals and servers to
// finish their work and exit.
func (o Others) Presence(p *install.Presence) {
	o.left.mu.Lock()
	defer o.left.mu.Unlock()
	o.left.presence = p
}

// Leftovers returns what installing and running this icebath created: the other terminals and servers the uninstall ends, the program and
// its install folder, the commands on PATH, the shell startup lines, the Windows environment entries, the Apps and Features entry, the
// shell completions, the macOS Library entries and the process registry folder.
func (l *left) Leftovers(ctx context.Context, cfg *config.Config) []uninstall.Leftover {
	in := install.Current()
	out := l.processes(ctx, cfg)
	out = append(out, program(cfg, in)...)
	out = append(out, launchers(in)...)
	out = append(out, shellLines(in)...)
	out = append(out, environment(cfg, in)...)
	out = append(out, completions(in)...)
	out = append(out, library()...)
	out = append(out, records(ctx, cfg)...)
	return out
}

// records returns the folder where this user's icebath processes register themselves and their requests. It is removed with the program
// unless an icebath from another installation still runs and the uninstall does not end it. This process and the window that asked remove
// their own entries when they close, so the folder is removed once more after they have closed.
func records(ctx context.Context, cfg *config.Config) []uninstall.Leftover {
	dir := filepath.Join(install.Cache(), "processes")
	if !fsx.Lexists(dir) {
		return nil
	}
	scope := uninstall.ScopeOf(ctx)
	asker := uninstall.AskerOf(ctx)
	own := install.ID()
	all := install.Processes()
	ofFolder := install.OfSettings(all, cfg.Dir())
	for _, p := range all {
		ended := scope.Takes(uninstall.Data, "") && slices.ContainsFunc(ofFolder, func(q install.Process) bool { return q.PID == p.PID })
		if p.Install != own && p.PID != os.Getpid() && !spared(p, asker) && !ended {
			return []uninstall.Leftover{{Title: "Process registry folder", Where: dir, Part: uninstall.Program,
				Kept: "Another icebath installation is still running and uses it."}}
		}
	}
	return []uninstall.Leftover{{Title: "Process registry folder", Where: dir, Part: uninstall.Program, Paths: []string{dir}, Again: true}}
}

// Told returns how to install icebath again and how to refresh the shell, after an uninstall removed a program icebath installed itself.
func (*left) Told(scope uninstall.Scope) []string {
	if !scope.Takes(uninstall.Program, "") || !install.Current().Owned() {
		return nil
	}
	fresh := "Open a new terminal or run exec $SHELL to refresh your shell's PATH."
	if runtime.GOOS == "windows" {
		fresh = "Open a new terminal to load the updated PATH."
	}
	return []string{"To install icebath again, run " + install.Installer() + ".", fresh}
}

// spared reports whether the process is the window that asked, which the uninstall spares.
func spared(p install.Process, asker uninstall.Asker) bool {
	return asker.Pid > 0 && p.PID == asker.Pid && (asker.Start == 0 || p.Start == asker.Start)
}

// ending ends a group of icebath processes together, the first time any of their items is stopped, so every process gets the same
// request and the same wait.
type ending struct {
	once sync.Once
	// stuck holds the process ids still running after the group was ended.
	stuck map[int]bool
}

// processes returns one item for each of this user's other icebath processes that the uninstall ends: this program's processes when the
// program is removed, and this settings folder's processes when every profile's data is removed. This process and the window that
// asked are spared. It returns nothing outside an uninstall.
func (l *left) processes(ctx context.Context, cfg *config.Config) []uninstall.Leftover {
	scope := uninstall.ScopeOf(ctx)
	asker := uninstall.AskerOf(ctx)
	all := install.Processes()
	ofProgram := install.OfInstall(all, install.ID())
	ofFolder := install.OfSettings(all, cfg.Dir())
	var going []install.Process
	parts := map[int]uninstall.Part{}
	for _, p := range all {
		if p.PID == os.Getpid() || spared(p, asker) {
			continue
		}
		var of uninstall.Part
		if slices.ContainsFunc(ofProgram, func(q install.Process) bool { return q.PID == p.PID }) {
			of |= uninstall.Program
		}
		if slices.ContainsFunc(ofFolder, func(q install.Process) bool { return q.PID == p.PID }) {
			of |= uninstall.Data
		}
		if of != 0 && scope.Takes(of, "") {
			going, parts[p.PID] = append(going, p), of
		}
	}
	group := &ending{}
	var out []uninstall.Leftover
	for _, p := range going {
		title := "icebath terminal"
		if p.Purpose == install.Server {
			title = "icebath server"
		}
		out = append(out, uninstall.Leftover{Title: title, Where: strconv.Itoa(p.PID), Part: parts[p.PID], Runs: true,
			Remove: func(ctx context.Context) error {
				group.once.Do(func() { group.stuck = l.end(ctx, cfg, going) })
				if group.stuck[p.PID] {
					return errors.New("It was still running after the Shutdown timeout.")
				}
				return nil
			}})
	}
	return out
}

// end asks the processes to finish their work and exit within the Shutdown timeout, sparing every other process, then tells them the
// uninstall went ahead and waits as long again for them to exit. It ends the processes still running with their child processes, and
// ends all of them that way when this process has no registry entry to ask from. It returns the processes that were still running.
func (l *left) end(ctx context.Context, cfg *config.Config, processes []install.Process) map[int]bool {
	wait := cfg.GetDuration(uninstallconfig.StopWait)
	wants := map[int]install.Want{}
	for _, p := range processes {
		wants[p.PID] = install.End
	}
	l.mu.Lock()
	presence := l.presence
	l.mu.Unlock()
	if presence != nil {
		asked, err := presence.Asking(install.Ask{Reason: install.Uninstalling, Want: install.Spare, Wants: wants, Until: time.Now().Add(wait),
			Coming: "icebath is being uninstalled from this computer."})
		if err == nil {
			defer asked.Close()
			asked.Wait(ctx)
			asked.Go("icebath was uninstalled from this computer, so this window closed.")
			for deadline := time.Now().Add(wait); time.Now().Before(deadline) && len(asked.Gone()) < len(asked.Processes()); {
				time.Sleep(look)
			}
		}
	}
	stuck := map[int]bool{}
	for _, p := range processes {
		if !p.Live() {
			continue
		}
		l.terminal.Terminate(cfg, p.PID, p.Start, true)
		if p.Live() {
			stuck[p.PID] = true
		}
	}
	return stuck
}

// program returns the program and the folder an installer created for it, or why the program stays: a package manager, a container
// image or a source checkout owns it. When the install folder contains the settings folder, only the program and its stamp are removed.
func program(cfg *config.Config, in install.Install) []uninstall.Leftover {
	if in.Program == "" {
		return []uninstall.Leftover{{Title: "icebath program", Part: uninstall.Program, Kept: "The program's location could not be determined."}}
	}
	if !in.Owned() {
		return []uninstall.Leftover{{Title: "icebath program", Where: in.Program, Part: uninstall.Program, Kept: in.Removal()}}
	}
	home, _ := os.UserHomeDir()
	if in.Tree == "" || filepath.Dir(in.Tree) == in.Tree || in.Tree == home || fsx.Within(cfg.Dir(), in.Tree) {
		paths := []string{in.Program}
		if in.Tree != "" {
			paths = append(paths, filepath.Join(in.Tree, install.StampName))
		}
		return []uninstall.Leftover{{Title: "icebath program", Where: in.Program, Part: uninstall.Program, Paths: paths}}
	}
	return []uninstall.Leftover{{Title: "icebath install folder", Where: in.Tree, Part: uninstall.Program, Paths: []string{in.Tree}}}
}

// commandNames returns the possible file names of an icebath command in a PATH folder.
func commandNames() []string {
	if runtime.GOOS == "windows" {
		return []string{"icebath.exe", "icebath.cmd", "icebath.bat", "icebath.ps1", "icebath"}
	}
	return []string{"icebath"}
}

// runs reports whether the file runs this icebath: a link to its program, or a small script that mentions its program or its install
// folder.
func runs(path string, in install.Install) bool {
	if fsx.Resolved(path) == in.Program {
		return true
	}
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() || info.Size() > head {
		return false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	text := string(data)
	if runtime.GOOS == "windows" {
		text = strings.ToLower(text)
	}
	for _, named := range []string{in.Program, in.Tree} {
		if named == "" {
			continue
		}
		if runtime.GOOS == "windows" {
			named = strings.ToLower(named)
		}
		if strings.Contains(text, named) {
			return true
		}
	}
	return false
}

// published reports whether an icebath installer put this install's commands on the computer: an install icebath owns, or a source
// checkout that setup-icebath published. The checkout stays, while the commands that point at it are removed.
func published(in install.Install) bool {
	return in.Program != "" && (in.Owned() || in.Method == install.Checkout)
}

// launchers returns the commands that run this icebath: those the installer recorded, and every link or script named icebath in a PATH
// folder that runs this program. The program itself is a separate item.
func launchers(in install.Install) []uninstall.Leftover {
	if !published(in) {
		return nil
	}
	candidates := slices.Clone(in.Stamp.Launchers)
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		if dir == "" || !filepath.IsAbs(dir) {
			continue
		}
		for _, name := range commandNames() {
			candidates = append(candidates, filepath.Join(dir, name))
		}
	}
	var out []uninstall.Leftover
	seen := map[string]bool{}
	for _, path := range candidates {
		path = filepath.Clean(path)
		if seen[path] || !fsx.Lexists(path) || path == in.Program || in.Tree != "" && fsx.Within(path, in.Tree) {
			continue
		}
		seen[path] = true
		if slices.Contains(in.Stamp.Launchers, path) || runs(path, in) {
			out = append(out, uninstall.Leftover{Title: "icebath command", Where: path, Part: uninstall.Program, Paths: []string{path}})
		}
	}
	return out
}

// shellLines returns the lines icebath added to shell startup files, each under its marker, in the files the installer recorded and in
// every startup file in the home folder.
func shellLines(in install.Install) []uninstall.Leftover {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	files := install.ShellFiles(home)
	for _, rc := range in.Stamp.RCFiles {
		if !slices.Contains(files, rc) {
			files = append(files, rc)
		}
	}
	var out []uninstall.Leftover
	for _, rc := range files {
		marked := install.ShellLines(rc)
		if len(marked) == 0 {
			continue
		}
		// The install script creates this file in /etc/profile.d for an install for every user, so it is removed when only icebath's lines
		// are in it.
		if rc == install.ProfileScript && install.OnlyMarked(rc) {
			out = append(out, uninstall.Leftover{Title: "Shell startup script", Where: rc, Part: uninstall.Program, Paths: []string{rc}})
			continue
		}
		out = append(out, uninstall.Leftover{Title: "Shell startup lines", Where: rc, Part: uninstall.Program,
			Remove: func(context.Context) error {
				_, err := install.StripShellLines(rc)
				return err
			}})
	}
	return out
}

// holdsOnlyIcebath reports whether a program uninstall removes every file in the folder, so taking the folder off PATH
// takes nothing else off it: the program and the copies an update put beside it, the stamp, commands that run the program, and the
// profile shell commands.
func holdsOnlyIcebath(dir string, in install.Install) bool {
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) == 0 {
		return false
	}
	aliases := map[string]bool{}
	if names, err := profile.Aliases(); err == nil {
		for _, alias := range names {
			aliases[strings.ToLower(alias)], aliases[strings.ToLower(alias)+".bat"] = true, true
		}
	}
	aside := install.Aside(in.Program)
	for _, entry := range entries {
		path := filepath.Join(dir, entry.Name())
		name := strings.ToLower(entry.Name())
		switch {
		case fsx.Resolved(path) == in.Program, name == strings.ToLower(install.StampName), path == install.Staged(in.Program),
			slices.Contains(aside, path), aliases[name], runs(path, in):
		default:
			return false
		}
	}
	return true
}

// environment returns what the installer set in the user's Windows environment: user PATH entries it recorded, entries inside its install
// folder, and entries for a folder that contains only what the uninstall removes, which PATH setup adds for a program no installer
// placed. It also returns the user variables the installer set, ICEBATH_HOME when it points at the settings folder, which is removed with
// every profile's data, and the Apps and Features entry.
func environment(cfg *config.Config, in install.Install) []uninstall.Leftover {
	if runtime.GOOS != "windows" {
		return nil
	}
	var out []uninstall.Leftover
	if published(in) {
		for _, entry := range install.UserPath() {
			if !slices.ContainsFunc(in.Stamp.UserPath, func(recorded string) bool { return strings.EqualFold(recorded, entry) }) &&
				(in.Tree == "" || !fsx.Within(entry, in.Tree)) && !holdsOnlyIcebath(entry, in) {
				continue
			}
			out = append(out, uninstall.Leftover{Title: "PATH entry", Where: entry, Part: uninstall.Program,
				Remove: func(context.Context) error {
					_, err := install.RemoveUserPath([]string{entry})
					return err
				}})
		}
		for _, name := range in.Stamp.UserVars {
			if _, ok := install.UserVar(name); ok {
				out = append(out, variable(name, uninstall.Program))
			}
		}
		if in.Stamp.Apps != "" && install.Apps(in.Stamp.Apps) {
			out = append(out, uninstall.Leftover{Title: "Apps and Features entry", Where: in.Stamp.Apps, Part: uninstall.Program,
				Remove: func(context.Context) error {
					_, err := install.RemoveApps(in.Stamp.Apps)
					return err
				}})
		}
	}
	if value, ok := install.UserVar(config.HomeVariable); ok && !slices.Contains(in.Stamp.UserVars, config.HomeVariable) &&
		fsx.Resolved(os.ExpandEnv(value)) == fsx.Resolved(cfg.Dir()) {
		out = append(out, variable(config.HomeVariable, uninstall.Data))
	}
	return out
}

// variable returns the named user variable as an item with the given part.
func variable(name string, part uninstall.Part) uninstall.Leftover {
	return uninstall.Leftover{Title: "Environment variable", Where: name, Part: part, Remove: func(context.Context) error {
		_, err := install.RemoveUserVar(name)
		return err
	}}
}

// completionMarks are the texts that mark an icebath completion script for bash, zsh, fish and PowerShell.
var completionMarks = []string{"__start_icebath", "#compdef icebath", "complete -c icebath", "Register-ArgumentCompleter -CommandName 'icebath'",
	"Register-ArgumentCompleter -Native -CommandName 'icebath'"}

// completions returns icebath's shell completion scripts: those the installer recorded, and the icebath completion scripts in the user's
// shell completion folders and, for a program icebath installed itself, in the system completion folders.
func completions(in install.Install) []uninstall.Leftover {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	data := os.Getenv("XDG_DATA_HOME")
	if !filepath.IsAbs(data) {
		data = filepath.Join(home, ".local", "share")
	}
	candidates := slices.Clone(in.Stamp.Completions)
	for _, c := range install.Completions(home) {
		candidates = append(candidates, c.Path)
	}
	candidates = append(candidates, filepath.Join(data, "bash-completion", "completions", "icebath"),
		filepath.Join(home, ".bash_completion.d", "icebath"), filepath.Join(home, ".zfunc", "_icebath"),
		filepath.Join(home, ".oh-my-zsh", "completions", "_icebath"), filepath.Join(home, ".config", "fish", "completions", "icebath.fish"),
		filepath.Join(data, "fish", "vendor_completions.d", "icebath.fish"))
	if in.Owned() {
		candidates = append(candidates, "/etc/bash_completion.d/icebath", "/usr/local/etc/bash_completion.d/icebath",
			"/opt/homebrew/etc/bash_completion.d/icebath", "/usr/local/share/zsh/site-functions/_icebath",
			"/opt/homebrew/share/zsh/site-functions/_icebath", "/usr/share/fish/vendor_completions.d/icebath.fish")
	}
	var out []uninstall.Leftover
	seen := map[string]bool{}
	for _, path := range candidates {
		if seen[path] || !fsx.IsFile(path) {
			continue
		}
		seen[path] = true
		if slices.Contains(in.Stamp.Completions, path) || completion(path) {
			out = append(out, uninstall.Leftover{Title: "Shell completion", Where: path, Part: uninstall.Program, Paths: []string{path}})
		}
	}
	return out
}

// completion reports whether the file is an icebath completion script.
func completion(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	buf := make([]byte, head)
	n, _ := f.Read(buf)
	text := string(buf[:n])
	return slices.ContainsFunc(completionMarks, func(mark string) bool { return strings.Contains(text, mark) })
}

// library returns the entries macOS created for icebath in the user's Library: logs, web storage, saved window state, preferences and
// caches named for icebath. The settings folder and icebath's own cache folder are separate items.
func library() []uninstall.Leftover {
	if runtime.GOOS != "darwin" {
		return nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	var out []uninstall.Leftover
	for _, parent := range []string{"Caches", "Logs", "WebKit", "HTTPStorages", "Saved Application State", "Preferences"} {
		dir := filepath.Join(home, "Library", parent)
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			name := entry.Name()
			if !strings.Contains(strings.ToLower(name), "icebath") || parent == "Caches" && name == "icebath" {
				continue
			}
			path := filepath.Join(dir, name)
			out = append(out, uninstall.Leftover{Title: "macOS Library entry", Where: path, Part: uninstall.Program, Paths: []string{path}})
		}
	}
	return out
}
