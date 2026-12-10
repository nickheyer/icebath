package install

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// Completion describes where to install a shell completion script and the optional RC line to load it.
type Completion struct {
	Shell Shell
	// Shell argument passed to the completion command (bash, zsh, fish, or powershell).
	Script string
	Path   string
	// RC files to update and the loader line; empty when the shell auto-loads the script.
	RC   []string
	Line string
}

// Completions returns user-level completion script paths and RC loader lines for supported shells. On Windows, PowerShell RC only
// includes existing profiles so execution policies are not disrupted.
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
