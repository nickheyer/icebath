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

// look is the polling interval when waiting for target processes to exit.
const look = 200 * time.Millisecond

// head is the max byte prefix read when inspecting launcher or completion scripts.
const head = 16384

type left struct {
	terminal *terminal.Terminal
	mu       sync.Mutex
	// presence is this process's registry entry used to ask other processes to exit; when nil, processes are terminated directly.
	presence *install.Presence
}

// Others handles stopping other icebath terminals and servers during an uninstall.
type Others struct {
	left *left
}

func Register(host *uninstall.Uninstall, tm *terminal.Terminal) Others {
	l := &left{terminal: tm}
	host.Register(l)
	return Others{left: l}
}

// Presence sets this process's registry entry used to coordinate shutdown with other icebath processes.
func (o Others) Presence(p *install.Presence) {
	o.left.mu.Lock()
	defer o.left.mu.Unlock()
	o.left.presence = p
}

// Leftovers returns all installation artifacts to inspect or remove during an uninstall.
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

// records returns the process registry directory leftover, retained if an active process from another installation still uses it.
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

// Told returns post-uninstall instructions for reinstalling and refreshing PATH.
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

// spared reports whether p is the caller window that initiated the uninstall.
func spared(p install.Process, asker uninstall.Asker) bool {
	return asker.Pid > 0 && p.PID == asker.Pid && (asker.Start == 0 || p.Start == asker.Start)
}

// ending coordinates stopping a batch of icebath processes once across all matching Leftover items.
type ending struct {
	once sync.Once
	// stuck tracks PIDs still running after the shutdown attempt.
	stuck map[int]bool
}

// processes returns Leftover items for other running icebath processes matching the uninstall scope.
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
					return errors.New("Still running after the shutdown timeout.")
				}
				return nil
			}})
	}
	return out
}

// end asks target processes to finish active work and exit within StopWait, then terminates any remaining processes.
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

// program returns the binary and install directory leftover, or explains why an external manager retains it.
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

// commandNames returns candidate launcher filenames in a PATH directory.
func commandNames() []string {
	if runtime.GOOS == "windows" {
		return []string{"icebath.exe", "icebath.cmd", "icebath.bat", "icebath.ps1", "icebath"}
	}
	return []string{"icebath"}
}

// runs reports whether path is a symlink or small wrapper script targeting this icebath installation.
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

// published reports whether launchers may point to this installation (self-managed or source checkout).
func published(in install.Install) bool {
	return in.Program != "" && (in.Owned() || in.Method == install.Checkout)
}

// launchers returns PATH command symlinks or scripts pointing to this icebath installation.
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

// shellLines returns icebath-managed lines in shell RC files.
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
		// Remove /etc/profile.d/icebath.sh completely if it only contains icebath-managed lines.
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

// holdsOnlyIcebath reports whether every file in dir will be removed by uninstall, making it safe to strip dir from PATH. The shell
// commands counted as icebath's are all those that open a profile in cfg's data folder, which are the ones uninstall removes.
func holdsOnlyIcebath(dir string, cfg *config.Config, in install.Install) bool {
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) == 0 {
		return false
	}
	aliases := map[string]bool{}
	if cfg != nil {
		if names, err := profile.AllAliasesIn(cfg.Dir()); err == nil {
			for _, of := range names {
				for _, alias := range of {
					aliases[strings.ToLower(alias)], aliases[strings.ToLower(alias)+".bat"] = true, true
				}
			}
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

// environment returns Windows registry PATH entries, environment variables, and Uninstall entries created for icebath.
func environment(cfg *config.Config, in install.Install) []uninstall.Leftover {
	if runtime.GOOS != "windows" {
		return nil
	}
	var out []uninstall.Leftover
	if published(in) {
		for _, entry := range install.UserPath() {
			if !slices.ContainsFunc(in.Stamp.UserPath, func(recorded string) bool { return strings.EqualFold(recorded, entry) }) &&
				(in.Tree == "" || !fsx.Within(entry, in.Tree)) && !holdsOnlyIcebath(entry, cfg, in) {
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

// variable returns a Leftover item for removing a Windows user environment variable.
func variable(name string, part uninstall.Part) uninstall.Leftover {
	return uninstall.Leftover{Title: "Environment variable", Where: name, Part: part, Remove: func(context.Context) error {
		_, err := install.RemoveUserVar(name)
		return err
	}}
}

// completionMarks identifies icebath shell completion scripts across bash, zsh, fish, and PowerShell.
var completionMarks = []string{"__start_icebath", "#compdef icebath", "complete -c icebath", "Register-ArgumentCompleter -CommandName 'icebath'",
	"Register-ArgumentCompleter -Native -CommandName 'icebath'"}

// completions returns shell completion script files created for icebath.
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

// completion reports whether path contains an icebath shell completion script.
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

// library returns macOS ~/Library entries created for icebath (excluding the settings and cache directories).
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
