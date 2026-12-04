package install

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// How a new shell of a family finds a folder on its PATH
type Found struct {
	Shell Shell
	// The PATH the shell starts with holds the folder already
	Inherited bool
	// Files the family's lines go into that put the folder on PATH, those that do not, and of the first those whose line icebath marked
	Setting, Lacking, Marked []string
}

// Whether a new shell of the family, login or not, finds the folder
func (f Found) Finds() bool {
	return f.Inherited || len(f.Setting) > 0 && len(f.Lacking) == 0
}

// How a new shell of the family finds the folder: through the PATH it starts with, the base, otherwise through the lines of the files the
// family's lines go into, a login file of bash that reads .bashrc taking what .bashrc does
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

// Whether a startup file reads another of the home by its name, as a .bash_profile that runs . ~/.bashrc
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

// Forms a line of a startup file names the folder by: as written, and under the home through $HOME, ${HOME} and ~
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

// Whether a line that is no comment sets a PATH and names the folder in one of its forms
func setsLine(line string, named []string) bool {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" || strings.HasPrefix(trimmed, "#") || !slices.ContainsFunc(pathWords, func(word string) bool {
		return strings.Contains(trimmed, word)
	}) {
		return false
	}
	return slices.ContainsFunc(named, func(form string) bool { return names(trimmed, form) })
}

// Whether a line icebath marked in the startup file puts the folder on PATH
func MarkedPath(rc, dir, home string) bool {
	named := forms(dir, home)
	return slices.ContainsFunc(ShellLines(rc), func(line string) bool { return setsLine(line, named) })
}

// Folder of a line PathLine writes, $HOME and ${HOME} expanded with the home. Empty for a line of another kind
var lineFolders = []*regexp.Regexp{
	regexp.MustCompile(`^case ":\$PATH:" in \*":(.+):"\*\) ;; \*\) export PATH="(.+):\$PATH" ;; esac$`),
	regexp.MustCompile(`^contains -- "(.+)" \$PATH; or set -gx PATH "(.+)" \$PATH$`),
	regexp.MustCompile(`^\$env\.PATH = \(\$env\.PATH \| split row \(char esep\) \| prepend '(.+)' \| uniq\)$`),
	regexp.MustCompile(`^setenv PATH "(.+):\$\{PATH\}"$`),
	regexp.MustCompile(`^if \(\(\$env:PATH -split \[IO\.Path\]::PathSeparator\) -notcontains '(.+)'\) \{ \$env:PATH = '(.+)' \+`),
}

// Folder a marked PATH line icebath wrote puts on PATH, empty for a line of another kind
func LineFolder(line, home string) string {
	for _, shape := range lineFolders {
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

// Every program by the name of the command in the folders of the PATH, in the order a shell looks, the first being the one it runs; on
// Windows with the endings PATHEXT gives commands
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

// Program a command runs: where its links lead, or the program a small script of icebath runs with exec. The command itself otherwise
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

// Whether the file is a program of icebath, read from its build info without running it
func icebath(path string) bool {
	_, err := Read(path)
	return err == nil
}

// Makes the command icebath of the folder of commands lead to the program: a link made beside it and renamed over it, so a shell never
// finds none. A command there already that leads nowhere, to another program of icebath, or is a copy of one is replaced; another
// program's is never touched. Whether it changed anything. Linux and macOS only: on Windows the program's folder goes on the user PATH
func Publish(program, bin string) (bool, error) {
	if runtime.GOOS == "windows" {
		return false, errors.New("On Windows the program's folder is added to the user PATH, and no launcher command is created.")
	}
	launcher := filepath.Join(bin, ProgramName(runtime.GOOS))
	if info, err := os.Lstat(launcher); err == nil {
		switch {
		case info.IsDir():
			return false, fmt.Errorf("%s is a folder, so no command icebath can go there.", launcher)
		case info.Mode()&os.ModeSymlink != 0:
			target := fsx.Resolved(launcher)
			if folded(target) == folded(program) {
				return false, nil
			}
			if fsx.Exists(target) && !icebath(target) {
				return false, fmt.Errorf("%s is a launcher for %s, which is not icebath, so it was left alone.", launcher, target)
			}
		case !icebath(launcher):
			leads := Leads(launcher)
			if leads == fsx.Resolved(launcher) || fsx.Exists(leads) && !icebath(leads) {
				return false, fmt.Errorf("%s is a program other than icebath, so it was left alone.", launcher)
			}
		}
	}
	if err := os.MkdirAll(bin, 0o755); err != nil {
		return false, fmt.Errorf("The folder %s could not be made: %v.", bin, err)
	}
	fresh := filepath.Join(bin, ".icebath.link."+strconv.Itoa(os.Getpid()))
	os.Remove(fresh)
	if err := os.Symlink(program, fresh); err != nil {
		return false, fmt.Errorf("The command icebath could not be made in %s: %v.", bin, err)
	}
	if err := os.Rename(fresh, launcher); err != nil {
		os.Remove(fresh)
		return false, fmt.Errorf("The command icebath could not be made in %s: %v.", bin, err)
	}
	return true, nil
}
