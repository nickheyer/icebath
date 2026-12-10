package install

import (
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// Shell identifies a shell family sharing RC files and PATH syntax.
type Shell string

const (
	// Bash shell.
	Bash Shell = "bash"
	// Zsh shell (respecting ZDOTDIR).
	Zsh Shell = "zsh"
	// POSIX shells (sh, dash, ash, ksh).
	Sh   Shell = "sh"
	Fish Shell = "fish"
	Nu   Shell = "nu"
	// C shells (csh, tcsh).
	Csh Shell = "csh"
	// PowerShell on Unix (Windows uses the registry user PATH instead).
	Pwsh Shell = "pwsh"
)

// Shells lists supported shell families in display order.
var Shells = []Shell{Bash, Zsh, Sh, Fish, Nu, Csh, Pwsh}

// ShellOf maps an executable name or path (such as /bin/bash or -zsh) to its Shell family, or empty if unknown.
func ShellOf(program string) Shell {
	name := strings.ToLower(strings.TrimPrefix(filepath.Base(strings.TrimSpace(program)), "-"))
	switch strings.TrimSuffix(name, ".exe") {
	case "bash":
		return Bash
	case "zsh":
		return Zsh
	case "sh", "dash", "ash", "ksh", "ksh93", "mksh", "pdksh", "oksh", "yash", "posh", "busybox":
		return Sh
	case "fish":
		return Fish
	case "nu", "nushell":
		return Nu
	case "csh", "tcsh":
		return Csh
	case "pwsh", "powershell":
		return Pwsh
	}
	return ""
}

// LoginShell returns the current user's login shell from $SHELL or /etc/passwd, or empty on Windows.
func LoginShell() string {
	if runtime.GOOS == "windows" {
		return ""
	}
	if shell := strings.TrimSpace(os.Getenv("SHELL")); shell != "" {
		return shell
	}
	data, err := os.ReadFile("/etc/passwd")
	if err != nil {
		return ""
	}
	uid := strconv.Itoa(os.Getuid())
	for _, line := range strings.Split(string(data), "\n") {
		if fields := strings.Split(line, ":"); len(fields) >= 7 && fields[2] == uid {
			return strings.TrimSpace(fields[6])
		}
	}
	return ""
}

// Title returns the display name of the shell family.
func (s Shell) Title() string {
	switch s {
	case Nu:
		return "nushell"
	case Pwsh:
		return "PowerShell"
	}
	return string(s)
}

// Startup describes a shell RC file and when it is loaded.
type Startup struct {
	Path string
	// True if read by login or interactive shells.
	Login, Interactive bool
	// True if the shell stops checking subsequent First files once one exists.
	First bool
}

// configFolder returns the configuration directory for program under XDG_CONFIG_HOME, native OS config dirs, or ~/.config.
func configFolder(home, program string, native bool) string {
	if xdg := strings.TrimSpace(os.Getenv("XDG_CONFIG_HOME")); filepath.IsAbs(xdg) {
		return filepath.Join(xdg, program)
	}
	if native {
		switch runtime.GOOS {
		case "darwin":
			return filepath.Join(home, "Library", "Application Support", program)
		case "windows":
			if appdata := strings.TrimSpace(os.Getenv("APPDATA")); filepath.IsAbs(appdata) {
				return filepath.Join(appdata, program)
			}
		}
	}
	return filepath.Join(home, ".config", program)
}

// zdotdir returns ZDOTDIR if absolute, otherwise home.
func zdotdir(home string) string {
	if zdot := strings.TrimSpace(os.Getenv("ZDOTDIR")); filepath.IsAbs(zdot) {
		return zdot
	}
	return home
}

// Files returns the startup files for s in load order.
func (s Shell) Files(home string) []Startup {
	switch s {
	case Bash:
		return []Startup{{Path: filepath.Join(home, ".bash_profile"), Login: true, First: true},
			{Path: filepath.Join(home, ".bash_login"), Login: true, First: true}, {Path: filepath.Join(home, ".profile"), Login: true, First: true},
			{Path: filepath.Join(home, ".bashrc"), Interactive: true}}
	case Zsh:
		dir := zdotdir(home)
		return []Startup{{Path: filepath.Join(dir, ".zshenv"), Login: true, Interactive: true}, {Path: filepath.Join(dir, ".zprofile"), Login: true},
			{Path: filepath.Join(dir, ".zshrc"), Login: true, Interactive: true}, {Path: filepath.Join(dir, ".zlogin"), Login: true}}
	case Sh:
		return []Startup{{Path: filepath.Join(home, ".profile"), Login: true}}
	case Fish:
		return []Startup{{Path: filepath.Join(configFolder(home, "fish", false), "config.fish"), Login: true, Interactive: true}}
	case Nu:
		dir := configFolder(home, "nushell", true)
		return []Startup{{Path: filepath.Join(dir, "env.nu"), Login: true, Interactive: true},
			{Path: filepath.Join(dir, "config.nu"), Login: true, Interactive: true}}
	case Csh:
		return []Startup{{Path: filepath.Join(home, ".tcshrc"), Login: true, Interactive: true, First: true},
			{Path: filepath.Join(home, ".cshrc"), Login: true, Interactive: true, First: true}, {Path: filepath.Join(home, ".login"), Login: true}}
	case Pwsh:
		var out []Startup
		for _, dir := range powershellFolders(home) {
			out = append(out, Startup{Path: filepath.Join(dir, "profile.ps1"), Login: true, Interactive: true},
				Startup{Path: filepath.Join(dir, "Microsoft.PowerShell_profile.ps1"), Login: true, Interactive: true})
		}
		return out
	}
	return nil
}

// powershellFolders returns PowerShell profile directories on Unix or Windows.
func powershellFolders(home string) []string {
	if runtime.GOOS != "windows" {
		return []string{configFolder(home, "powershell", false)}
	}
	documents := documentsFolder(home)
	return []string{filepath.Join(documents, "PowerShell"), filepath.Join(documents, "WindowsPowerShell")}
}

// Targets returns the RC files where s should add PATH configuration lines.
func (s Shell) Targets(home string) []string {
	switch s {
	case Bash:
		login := filepath.Join(home, ".profile")
		for _, name := range []string{".bash_profile", ".bash_login", ".profile"} {
			if fsx.Lexists(filepath.Join(home, name)) {
				login = filepath.Join(home, name)
				break
			}
		}
		return []string{filepath.Join(home, ".bashrc"), login}
	case Zsh:
		dir := zdotdir(home)
		return []string{filepath.Join(dir, ".zshrc"), filepath.Join(dir, ".zprofile")}
	case Sh:
		return []string{filepath.Join(home, ".profile")}
	case Fish:
		return []string{filepath.Join(configFolder(home, "fish", false), "config.fish")}
	case Nu:
		dir := configFolder(home, "nushell", true)
		if env := filepath.Join(dir, "env.nu"); fsx.Lexists(env) {
			return []string{env}
		}
		return []string{filepath.Join(dir, "config.nu")}
	case Csh:
		if tcshrc := filepath.Join(home, ".tcshrc"); fsx.Lexists(tcshrc) {
			return []string{tcshrc}
		}
		return []string{filepath.Join(home, ".cshrc")}
	case Pwsh:
		if runtime.GOOS == "windows" {
			return nil
		}
		return []string{filepath.Join(powershellFolders(home)[0], "profile.ps1")}
	}
	return nil
}

// Used reports whether s is the login shell or has existing RC files or config directories (POSIX sh is always treated as used).
func (s Shell) Used(home, login string) bool {
	if s == Sh || ShellOf(login) == s {
		return true
	}
	for _, file := range s.Files(home) {
		if s == Bash && filepath.Base(file.Path) == ".profile" {
			continue
		}
		if fsx.Lexists(file.Path) {
			return true
		}
	}
	switch s {
	case Nu:
		return fsx.IsDir(configFolder(home, "nushell", true))
	case Pwsh:
		return runtime.GOOS != "windows" && fsx.IsDir(powershellFolders(home)[0])
	}
	return false
}

// plainFolder matches directory paths safe to embed in shell PATH lines without extra escaping.
var plainFolder = regexp.MustCompile(`^[A-Za-z0-9 _./+,@%~=-]+$`)

// written formats dir relative to home using $HOME or ${HOME} when supported by s.
func written(s Shell, dir, home string) string {
	if s == Nu || s == Pwsh || home == "" {
		return dir
	}
	rel, err := filepath.Rel(home, dir)
	if err != nil || !filepath.IsLocal(rel) {
		return dir
	}
	prefix := "$HOME"
	if s == Csh {
		prefix = "${HOME}"
	}
	if rel == "." {
		return prefix
	}
	return prefix + "/" + filepath.ToSlash(rel)
}

// PathLine returns an idempotent shell line prepending dir to PATH, or empty if dir contains unsafe characters.
func PathLine(s Shell, dir, home string) string {
	if !plainFolder.MatchString(dir) || !filepath.IsAbs(dir) {
		return ""
	}
	at := written(s, dir, home)
	switch s {
	case Bash, Zsh, Sh:
		return `case ":$PATH:" in *":` + at + `:"*) ;; *) export PATH="` + at + `:$PATH" ;; esac`
	case Fish:
		return `contains -- "` + at + `" $PATH; or set -gx PATH "` + at + `" $PATH`
	case Nu:
		return `$env.PATH = ($env.PATH | split row (char esep) | prepend '` + at + `' | uniq)`
	case Csh:
		return `setenv PATH "` + at + `:${PATH}"`
	case Pwsh:
		return `if (($env:PATH -split [IO.Path]::PathSeparator) -notcontains '` + at + `') { $env:PATH = '` + at +
			`' + [IO.Path]::PathSeparator + $env:PATH }`
	}
	return ""
}

// Substrings indicating a PATH assignment across supported shells.
var pathWords = []string{"PATH", "fish_add_path", "fish_user_paths", "set path"}

// Delimiter characters allowed immediately after a directory path in an RC line.
const folderEnd = ":\"' );\t}"

// SetsPath reports whether any non-comment line in rc adds dir to PATH.
func SetsPath(rc, dir, home string) bool {
	read, err := readLines(rc)
	if err != nil {
		return false
	}
	named := forms(dir, home)
	return slices.ContainsFunc(read.text, func(line string) bool { return setsLine(line, named) })
}

// names reports whether line contains form as a complete path token.
func names(line, form string) bool {
	for rest := line; ; {
		at := strings.Index(rest, form)
		if at < 0 {
			return false
		}
		after := strings.TrimPrefix(rest[at+len(form):], "/")
		if after == "" || strings.ContainsRune(folderEnd, rune(after[0])) {
			return true
		}
		rest = rest[at+len(form):]
	}
}
