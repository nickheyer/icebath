package install

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// standalone is whether this process runs the icebath program, read once from its build metadata by the rule Read applies to another
// binary.
var standalone = sync.OnceValue(func() bool {
	info, ok := debug.ReadBuildInfo()
	return ok && info.Path == mainPackage && info.Main.Path == mainModule
})

// Standalone reports whether this process runs the icebath program itself. A program with an embedded icebath server is another program
// (Embeds), and so is a test binary of icebath's own packages, which Embeds counts as icebath: shells have no icebath program for such a
// server, and nothing links them to it.
func Standalone() bool {
	return standalone()
}

// Found describes how a shell family finds a folder on PATH.
type Found struct {
	Shell Shell
	// The folder is on the PATH the shell inherits.
	Inherited bool
	// Startup files that add the folder to PATH, those that do not, and those that hold a line icebath added for it.
	Setting, Lacking, Marked []string
}

// Finds reports whether a new login or interactive shell in this family has the folder on PATH.
func (f Found) Finds() bool {
	return f.Inherited || len(f.Setting) > 0 && len(f.Lacking) == 0
}

// Finds checks whether dir is on the base PATH or added to PATH by the startup files the shell family reads.
func (s Shell) Finds(dir, home string, base []string) Found {
	out := Found{Shell: s, Inherited: slices.ContainsFunc(base, func(entry string) bool { return entry != "" && folded(entry) == folded(dir) })}
	targets := s.Targets(home)
	for _, rc := range targets {
		switch {
		case SetsPath(rc, dir, home):
			out.Setting = append(out.Setting, rc)
			if MarkedPath(rc, dir, home) {
				out.Marked = append(out.Marked, rc)
			}
		case s == Bash && len(targets) > 1 && rc != targets[0] && reads(rc, ".bashrc") && SetsPath(targets[0], dir, home):
			out.Setting = append(out.Setting, rc)
		default:
			out.Lacking = append(out.Lacking, rc)
		}
	}
	return out
}

// reads reports whether rc sources a file with name in its file name, like .bash_profile sourcing .bashrc.
func reads(rc, name string) bool {
	read, err := readLines(rc)
	if err != nil {
		return false
	}
	for _, line := range read.text {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "#") || !strings.Contains(trimmed, name) {
			continue
		}
		for _, word := range strings.FieldsFunc(trimmed, func(r rune) bool { return r == ' ' || r == '\t' || r == ';' || r == '&' || r == '|' }) {
			if word == "." || word == "source" {
				return true
			}
		}
	}
	return false
}

// forms returns the ways a startup file may write dir: the path itself and the $HOME, ${HOME} and ~ forms relative to home.
func forms(dir, home string) []string {
	out := []string{filepath.ToSlash(dir)}
	if home != "" {
		if rel, err := filepath.Rel(home, dir); err == nil && filepath.IsLocal(rel) && rel != "." {
			rel = filepath.ToSlash(rel)
			out = append(out, "$HOME/"+rel, "${HOME}/"+rel, "~/"+rel)
		}
	}
	return out
}

// setsLine reports whether a line that is not a comment adds one of the forms in named to PATH.
func setsLine(line string, named []string) bool {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" || strings.HasPrefix(trimmed, "#") || !slices.ContainsFunc(pathWords, func(word string) bool {
		return strings.Contains(trimmed, word)
	}) {
		return false
	}
	return slices.ContainsFunc(named, func(form string) bool { return names(trimmed, form) })
}

// MarkedPath reports whether a line icebath added to rc puts dir on PATH.
func MarkedPath(rc, dir, home string) bool {
	named := forms(dir, home)
	return slices.ContainsFunc(ShellLines(rc), func(line string) bool { return setsLine(line, named) })
}

// The shapes PathLine gives its PATH lines, compiled on first use.
var lineFolders = sync.OnceValue(func() []*regexp.Regexp {
	return []*regexp.Regexp{
		regexp.MustCompile(`^case ":\$PATH:" in \*":(.+):"\*\) ;; \*\) export PATH="(.+):\$PATH" ;; esac$`),
		regexp.MustCompile(`^contains -- "(.+)" \$PATH; or set -gx PATH "(.+)" \$PATH$`),
		regexp.MustCompile(`^\$env\.PATH = \(\$env\.PATH \| split row \(char esep\) \| prepend '(.+)' \| uniq\)$`),
		regexp.MustCompile(`^setenv PATH "(.+):\$\{PATH\}"$`),
		regexp.MustCompile(`^if \(\(\$env:PATH -split \[IO\.Path\]::PathSeparator\) -notcontains '(.+)'\) \{ \$env:PATH = '(.+)' \+`),
	}
})

// LineFolder returns the folder a PATH line written by PathLine adds, with $HOME and ${HOME} expanded, or "" for any other line.
func LineFolder(line, home string) string {
	for _, shape := range lineFolders() {
		m := shape.FindStringSubmatch(strings.TrimSpace(line))
		if m == nil {
			continue
		}
		dir := m[1]
		for _, prefix := range []string{"${HOME}", "$HOME"} {
			if rest, ok := strings.CutPrefix(dir, prefix); ok && home != "" && (rest == "" || strings.HasPrefix(rest, "/")) {
				dir = home + rest
			}
		}
		return filepath.FromSlash(dir)
	}
	return ""
}

// Commands returns every executable named name in the folders of path, in the order a shell looks them up (with PATHEXT on Windows).
func Commands(name string, path []string) []string {
	endings := []string{""}
	if runtime.GOOS == "windows" {
		endings = nil
		for _, ending := range strings.Split(strings.ToLower(cmp.Or(os.Getenv("PATHEXT"), ".com;.exe;.bat;.cmd")), ";") {
			if ending = strings.TrimSpace(ending); ending != "" {
				endings = append(endings, ending)
			}
		}
	}
	var out []string
	seen := map[string]bool{}
	for _, dir := range path {
		if dir == "" || !filepath.IsAbs(dir) || seen[folded(dir)] {
			continue
		}
		seen[folded(dir)] = true
		for _, ending := range endings {
			candidate := filepath.Join(dir, name+ending)
			if fsx.Executable(candidate) {
				out = append(out, candidate)
				break
			}
		}
	}
	return out
}

// Leads returns the program cmd runs: it follows links, and the exec line of a short wrapper script.
func Leads(cmd string) string {
	resolved := fsx.Resolved(cmd)
	info, err := os.Stat(resolved)
	if err != nil || !info.Mode().IsRegular() || info.Size() > 16384 {
		return resolved
	}
	data, err := os.ReadFile(resolved)
	if err != nil || !strings.HasPrefix(string(data), "#!") {
		return resolved
	}
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0] == "exec" {
			if target, err := strconv.Unquote(fields[1]); err == nil {
				return fsx.Resolved(target)
			}
			return fsx.Resolved(strings.Trim(fields[1], `'"`))
		}
	}
	return resolved
}

// icebath reports whether the binary at path is an icebath program, by its build metadata.
func icebath(path string) bool {
	_, err := Read(path)
	return err == nil
}

// Publish links icebath in bin to program on Unix, replacing the link in one step, and leaves any other program there unchanged. It
// reports whether the link changed.
func Publish(program, bin string) (bool, error) {
	if runtime.GOOS == "windows" {
		return false, errors.New("Windows finds icebath through the user PATH, so icebath links nothing there.")
	}
	link := filepath.Join(bin, ProgramName(runtime.GOOS))
	if info, err := os.Lstat(link); err == nil {
		switch {
		case info.IsDir():
			return false, fmt.Errorf("%s is a folder, so icebath cannot link itself there.", link)
		case info.Mode()&os.ModeSymlink != 0:
			target := fsx.Resolved(link)
			if folded(target) == folded(program) {
				return false, nil
			}
			if fsx.Exists(target) && !icebath(target) {
				return false, fmt.Errorf("%s leads to %s, which is not an icebath program, so icebath leaves the link unchanged.", link,
					target)
			}
		case !icebath(link):
			leads := Leads(link)
			if leads == fsx.Resolved(link) || fsx.Exists(leads) && !icebath(leads) {
				return false, fmt.Errorf("%s is not an icebath program, so icebath leaves it unchanged.", link)
			}
		}
	}
	if err := os.MkdirAll(bin, 0o755); err != nil {
		return false, fmt.Errorf("Could not create the folder %s: %v.", bin, err)
	}
	fresh := filepath.Join(bin, ".icebath.link."+strconv.Itoa(os.Getpid()))
	os.Remove(fresh)
	if err := os.Symlink(program, fresh); err != nil {
		return false, fmt.Errorf("Could not link icebath into %s: %v.", bin, err)
	}
	if err := os.Rename(fresh, link); err != nil {
		os.Remove(fresh)
		return false, fmt.Errorf("Could not link icebath into %s: %v.", bin, err)
	}
	return true, nil
}
