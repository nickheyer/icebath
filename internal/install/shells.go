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

// A family of shells that read the same startup files and take the same lines
type Shell string

const (
	// bash, which reads .bashrc when it is interactive and the first of .bash_profile, .bash_login and .profile at sign-in
	Bash Shell = "bash"
	// zsh, which reads its files in ZDOTDIR when that names a folder, otherwise in the home
	Zsh Shell = "zsh"
	// The POSIX shells sh, dash, ash and ksh, which read .profile at sign-in, as display managers do
	Sh   Shell = "sh"
	Fish Shell = "fish"
	Nu   Shell = "nu"
	// csh and tcsh
	Csh Shell = "csh"
	// PowerShell on Linux and macOS. On Windows the user PATH of the registry stands for every shell
	Pwsh Shell = "pwsh"
)

// Every family, in the order a report lists them
var Shells = []Shell{Bash, Zsh, Sh, Fish, Nu, Csh, Pwsh}

// Family of a shell program by its name, such as bash of /bin/bash or -zsh of a login shell. Empty for a program that is no shell icebath
// knows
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

// Login shell of the user: SHELL, otherwise the one the system's record of accounts names for this user. Empty on Windows and when neither
// says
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

// Name of the family as a user reads it
func (s Shell) Title() string {
	switch s {
	case Nu:
		return "nushell"
	case Pwsh:
		return "PowerShell"
	}
	return string(s)
}

// A startup file of a shell and when the shell reads it
type Startup struct {
	Path string
	// Read by a login shell, such as the first one of a session or of a terminal of macOS, and by an interactive shell that is no login
	Login, Interactive bool
	// Read only when no earlier file of the shell marked First is there, as bash reads the first of its login files
	First bool
}

// configFolder returns the program's configuration folder: under XDG_CONFIG_HOME when it is an absolute path, otherwise under
// ~/.config, or on macOS and Windows the system's native folder when the program uses it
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

// Folder zsh reads its files in: ZDOTDIR when it names a folder, otherwise the home
func zdotdir(home string) string {
	if zdot := strings.TrimSpace(os.Getenv("ZDOTDIR")); filepath.IsAbs(zdot) {
		return zdot
	}
	return home
}

// Startup files of the family under the home, in the order the shell reads them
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

// Folders PowerShell keeps the profiles of the user in: its configuration folder on Linux and macOS, PowerShell and WindowsPowerShell
// of the user's documents on Windows
func powershellFolders(home string) []string {
	if runtime.GOOS != "windows" {
		return []string{configFolder(home, "powershell", false)}
	}
	documents := documentsFolder(home)
	return []string{filepath.Join(documents, "PowerShell"), filepath.Join(documents, "WindowsPowerShell")}
}

// Files of the family the marked lines go into: the interactive file and the login file a shell of the family reads, made when missing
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

// Whether the user uses the family: it is their login shell, or a startup file of it, or the folder of its configuration, is there.
// The POSIX shells always are, as login shells and display managers read .profile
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

// plainFolder matches the characters allowed in a marked line's folder, so the line does not need any quoting beyond its own quotes in
// any shell
var plainFolder = regexp.MustCompile(`^[A-Za-z0-9 _./+,@%~=-]+$`)

// Folder as a line of the family writes it: under the home through $HOME, ${HOME} for csh, for the shells that read it so. The whole
// path for nushell and PowerShell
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

// PathLine returns the line that puts the folder first on the PATH for a shell in the family, only once however often the file is read.
// It returns an empty line when the folder name contains a character that some shell can't accept unquoted, such as a quote, a dollar
// or a colon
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

// Words of a line that sets a PATH, in any family
var pathWords = []string{"PATH", "fish_add_path", "fish_user_paths", "set path"}

// Characters that may follow a folder named in a line, so .local/bin is not taken for .local/binaries
const folderEnd = ":\"' );\t}"

// Whether a line of the startup file that is no comment puts the folder on the PATH: one that sets a PATH and names the folder, as
// written, through $HOME, ${HOME} or ~, marked by icebath or written by the user or their system, such as Fedora's .bashrc
func SetsPath(rc, dir, home string) bool {
	read, err := readLines(rc)
	if err != nil {
		return false
	}
	named := forms(dir, home)
	return slices.ContainsFunc(read.text, func(line string) bool { return setsLine(line, named) })
}

// Whether the line names the folder: the form, a slash after it allowed, followed by the end of the line or a character no name holds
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
