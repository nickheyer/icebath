package install

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// Where the completion script of icebath goes for a family of shells, and the line of a startup file that loads it where the shell does
// not load scripts of that place by itself
type Completion struct {
	Shell Shell
	// Shell as the completion command names it: bash, zsh, fish or powershell
	Script string
	Path   string
	// Startup files the line goes into, and the line, none for a shell that loads the file by itself, as bash-completion and fish do
	RC   []string
	Line string
}

// Completions of icebath for the families of shells the person uses, as the person's own files: bash through the folder bash-completion
// reads, zsh through ~/.zfunc and a line of .zshrc that loads it once the completion system runs, fish through its completions folder,
// PowerShell through a script beside its profiles and a line of each profile there is (on Windows, of those already there, since an
// execution policy may keep a profile from running)
func Completions(home string) []Completion {
	if home == "" {
		return nil
	}
	data := strings.TrimSpace(os.Getenv("XDG_DATA_HOME"))
	if !filepath.IsAbs(data) {
		data = filepath.Join(home, ".local", "share")
	}
	bash := strings.TrimSpace(os.Getenv("BASH_COMPLETION_USER_DIR"))
	if !filepath.IsAbs(bash) {
		bash = filepath.Join(data, "bash-completion")
	}
	var out []Completion
	if runtime.GOOS != "windows" {
		zsh := filepath.Join(home, ".zfunc", "_icebath")
		out = append(out,
			Completion{Shell: Bash, Script: "bash", Path: filepath.Join(bash, "completions", "icebath")},
			Completion{Shell: Zsh, Script: "zsh", Path: zsh, RC: []string{filepath.Join(zdotdir(home), ".zshrc")},
				Line: `(( $+functions[compdef] )) && source "` + written(Zsh, zsh, home) + `"`},
			Completion{Shell: Fish, Script: "fish", Path: filepath.Join(configFolder(home, "fish", false), "completions", "icebath.fish")})
	}
	folders := powershellFolders(home)
	script := filepath.Join(folders[0], "icebath-completion.ps1")
	quoted := "'" + strings.ReplaceAll(script, "'", "''") + "'"
	powershell := Completion{Shell: Pwsh, Script: "powershell", Path: script,
		Line: "if (Test-Path -LiteralPath " + quoted + ") { . " + quoted + " }"}
	for _, dir := range folders {
		profile := filepath.Join(dir, "profile.ps1")
		if runtime.GOOS != "windows" || fsx.Lexists(profile) {
			powershell.RC = append(powershell.RC, profile)
		}
	}
	return append(out, powershell)
}
