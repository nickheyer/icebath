package uninstall

import (
	"context"
	"fmt"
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
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Pause between looks at whether the processes asked to end are gone
const look = 200 * time.Millisecond

// Characters of a file read when looking for what says it is icebath's
const head = 16384

type left struct {
	terminal *terminal.Terminal
	mu       sync.Mutex
	// This process in the record of the icebath processes, through which an uninstall asks the others to end; nil until main.go hands it
	// over, the others then ended without being asked
	presence *install.Presence
}

// The ending of the other terminals and servers an uninstall takes, which asks them through the presence of this process
type Others struct {
	left *left
}

func Register(host *uninstall.Uninstall, tm *terminal.Terminal) Others {
	l := &left{terminal: tm}
	host.Register(l)
	return Others{left: l}
}

// Hands over this process's place in the record of the icebath processes, through which an uninstall asks the other terminals and servers
// to finish what is under way and end
func (o Others) Presence(p *install.Presence) {
	o.left.mu.Lock()
	defer o.left.mu.Unlock()
	o.left.presence = p
}

// What installing and running this icebath put on the computer: the other terminals and servers the uninstall ends, the program and the
// folder an installer made for it, the commands on the PATH that run it, the lines of shell startup files and the Windows environment that
// put it there, the Apps and Features entry, its shell completions and what macOS keeps for it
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

// The folder the icebath processes of this user record themselves and their asks in, which goes with the program unless an icebath of
// another install that the uninstall does not end still runs; this process and the window that asked take theirs out as they close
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
			return []uninstall.Leftover{{Title: "Records of the icebath processes", Where: dir, Part: uninstall.Program,
				Kept: "An icebath of another installation on this computer still runs and keeps its record there."}}
		}
	}
	return []uninstall.Leftover{{Title: "Records of the icebath processes", Where: dir, Part: uninstall.Program, Paths: []string{dir}}}
}

// How to install icebath again, and to have a terminal forget it, once an uninstall took a program icebath removes itself
func (*left) Told(scope uninstall.Scope) []string {
	if !scope.Takes(uninstall.Program, "") || !install.Current().Owned() {
		return nil
	}
	fresh := "Open a new terminal, or run exec $SHELL in this one, so the shell no longer looks for icebath."
	if runtime.GOOS == "windows" {
		fresh = "Open a new terminal, which reads the user PATH and variables without icebath."
	}
	return []string{"To install icebath again, run " + install.Installer() + ".", fresh}
}

// Whether the process is the window that asked, which the uninstall spares
func spared(p install.Process, asker uninstall.Asker) bool {
	return asker.Pid > 0 && p.PID == asker.Pid && (asker.Start == 0 || p.Start == asker.Start)
}

// The other icebath processes of this user the uninstall ends, as one leftover: those of this program when the program goes, and those of
// this settings folder when every profile's data goes, this process and the window that asked spared. None outside an uninstall
func (l *left) processes(ctx context.Context, cfg *config.Config) []uninstall.Leftover {
	scope := uninstall.ScopeOf(ctx)
	asker := uninstall.AskerOf(ctx)
	all := install.Processes()
	ofProgram := install.OfInstall(all, install.ID())
	ofFolder := install.OfSettings(all, cfg.Dir())
	var going []install.Process
	var part uninstall.Part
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
			going, part = append(going, p), part|of
		}
	}
	if len(going) == 0 {
		return nil
	}
	return []uninstall.Leftover{{Title: "Other terminals and servers of icebath", Where: described(going), Part: part, Runs: true,
		Remove: func(ctx context.Context) error { return l.end(ctx, cfg, going) }}}
}

// The processes as a person reads them: how many terminals and servers, and their process numbers
func described(processes []install.Process) string {
	servers, terminals := 0, 0
	pids := make([]string, len(processes))
	for i, p := range processes {
		if p.Purpose == install.Server {
			servers++
		} else {
			terminals++
		}
		pids[i] = strconv.Itoa(p.PID)
	}
	var kinds []string
	if terminals > 0 {
		kinds = append(kinds, strs.Count(terminals, "terminal"))
	}
	if servers > 0 {
		kinds = append(kinds, strs.Count(servers, "server"))
	}
	return strs.And(kinds) + ", " + strs.Count(len(pids), "process") + " " + strings.Join(pids, ", ")
}

// Asks the processes, by their pid and every other process spared, to finish what is under way and end within the closing wait, tells them
// the uninstall went ahead, waits as long again for them to be gone, and ends with their trees those still there, as it ends them all when
// this process is in no record to ask from
func (l *left) end(ctx context.Context, cfg *config.Config, processes []install.Process) error {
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
	var stuck []string
	for _, p := range processes {
		if !p.Live() {
			continue
		}
		l.terminal.Terminate(cfg, p.PID, p.Start, true)
		if p.Live() {
			stuck = append(stuck, strconv.Itoa(p.PID))
		}
	}
	if len(stuck) > 0 {
		return fmt.Errorf("%s %s did not end.", strs.Count(len(stuck), "process"), strings.Join(stuck, ", "))
	}
	return nil
}

// The program and the folder an installer made for it, or why it stays: a package manager, an image or a source checkout keeps it, and
// a folder that holds the settings folder keeps all but the program and its stamp
func program(cfg *config.Config, in install.Install) []uninstall.Leftover {
	if in.Program == "" {
		return []uninstall.Leftover{{Title: "The icebath program", Part: uninstall.Program,
			Kept: "This computer does not say where the program of icebath is, so remove it yourself."}}
	}
	if !in.Owned() {
		return []uninstall.Leftover{{Title: "The icebath program", Where: in.Program, Part: uninstall.Program, Kept: in.Removal()}}
	}
	home, _ := os.UserHomeDir()
	if in.Tree == "" || filepath.Dir(in.Tree) == in.Tree || in.Tree == home || fsx.Within(cfg.Dir(), in.Tree) {
		paths := []string{in.Program}
		if in.Tree != "" {
			paths = append(paths, filepath.Join(in.Tree, install.StampName))
		}
		return []uninstall.Leftover{{Title: "The icebath program", Where: in.Program, Part: uninstall.Program, Paths: paths}}
	}
	return []uninstall.Leftover{{Title: "Folder icebath was installed in", Where: in.Tree, Part: uninstall.Program, Paths: []string{in.Tree}}}
}

// Names a command that runs icebath goes by in a folder of the PATH
func commandNames() []string {
	if runtime.GOOS == "windows" {
		return []string{"icebath.exe", "icebath.cmd", "icebath.bat", "icebath.ps1", "icebath"}
	}
	return []string{"icebath"}
}

// Whether the file runs this icebath: a link that leads to its program, or a small script that names its program or the folder it was
// installed in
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

// Whether an installer of icebath put the commands of this install on the computer: one icebath owns, or a source checkout whose program
// setup-icebath published, which stays while what made it a command goes
func published(in install.Install) bool {
	return in.Program != "" && (in.Owned() || in.Method == install.Checkout)
}

// Commands that run this icebath: those the installer recorded, and every link or script by the name of icebath in a folder of the PATH
// that leads to this program, the program itself left to its own leftover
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
			out = append(out, uninstall.Leftover{Title: "Command that runs icebath", Where: path, Part: uninstall.Program, Paths: []string{path}})
		}
	}
	return out
}

// Lines icebath added to shell startup files, each under its marker: in the files the installer recorded and in every startup file of
// the home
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
		// The file the install script made in /etc/profile.d for an install for everyone goes whole once only its lines are in it
		if rc == install.ProfileScript && install.OnlyMarked(rc) {
			out = append(out, uninstall.Leftover{Title: "Startup script that puts icebath on PATH", Where: rc, Part: uninstall.Program,
				Paths: []string{rc}})
			continue
		}
		out = append(out, uninstall.Leftover{Title: strs.Capital(strs.Count(len(marked), "line")) + " icebath added", Where: rc,
			Part: uninstall.Program, Remove: func(context.Context) error {
				_, err := install.StripShellLines(rc)
				return err
			}})
	}
	return out
}

// Whether every file of the folder is one an uninstall of the program removes, so taking the folder off PATH takes nothing else off it:
// the program with what an update set beside it, the stamp, commands that run the program and the shell commands of the profiles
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

// What the installer set in the Windows environment of the user: PATH entries it recorded, that lead into the folder it made, or that
// hold nothing but what the uninstall removes (as PATH setup adds for a program no installer placed), user variables it set,
// ICEBATH_HOME where it names the settings folder, which goes with every profile's data, and the Apps and Features entry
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
			out = append(out, uninstall.Leftover{Title: "Folder on the user PATH", Where: entry, Part: uninstall.Program,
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
			out = append(out, uninstall.Leftover{Title: "Entry in Apps and Features", Where: in.Stamp.Apps, Part: uninstall.Program,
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

// The user variable of the name, which goes with the part
func variable(name string, part uninstall.Part) uninstall.Leftover {
	return uninstall.Leftover{Title: "User variable", Where: name, Part: part, Remove: func(context.Context) error {
		_, err := install.RemoveUserVar(name)
		return err
	}}
}

// Words a completion script of icebath carries, of bash, zsh, fish and PowerShell as the command line writes them
var completionMarks = []string{"__start_icebath", "#compdef icebath", "complete -c icebath", "Register-ArgumentCompleter -CommandName 'icebath'",
	"Register-ArgumentCompleter -Native -CommandName 'icebath'"}

// Shell completions of icebath: those the installer recorded, and those in the places of the user's shells and, for a program icebath
// installed itself, of the computer's, that are completion scripts of icebath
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
			out = append(out, uninstall.Leftover{Title: "Shell completion of icebath", Where: path, Part: uninstall.Program, Paths: []string{path}})
		}
	}
	return out
}

// Whether the file is a completion script of icebath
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

// What macOS keeps for icebath in the user's Library apart from the folders icebath names itself, its settings folder and its cache
// folder: logs, web storage, saved window state and caches named for it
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
			out = append(out, uninstall.Leftover{Title: "What macOS keeps for icebath", Where: path, Part: uninstall.Program,
				Paths: []string{path}})
		}
	}
	return out
}
