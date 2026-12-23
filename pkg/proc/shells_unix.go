//go:build !windows

package proc

import (
	"bufio"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// loginless names the programs /etc/shells lists that give no interactive shell.
var loginless = []string{"nologin", "false", "true", "rbash", "rzsh", "rksh", "rssh", "scponly"}

// knownShells are the shells looked for on PATH when this computer has no list of its login shells, as a minimal container has none.
var knownShells = []string{"bash", "zsh", "fish", "dash", "ksh", "mksh", "tcsh", "csh", "nu", "elvish", "xonsh", "sh"}

// Shells returns the interactive shells of this computer, sorted by name, each once: those its list of login shells (/etc/shells,
// or the one of the Termux prefix) names, or the known shells found on PATH when it has no such list.
func Shells() []string {
	list := "/etc/shells"
	if prefix := TermuxPrefix(); prefix != "" {
		list = filepath.Join(prefix, "etc", "shells")
	}
	if shells, ok := shellsIn(list); ok {
		return shells
	}
	var found []string
	for _, name := range knownShells {
		if path, err := exec.LookPath(name); err == nil {
			found = append(found, path)
		}
	}
	return sortedShells(found)
}

// shellsIn returns the interactive shells the list of login shells at path names, and false when there is no such file.
func shellsIn(path string) ([]string, bool) {
	f, err := os.Open(path)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	var listed []string
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		name := filepath.Base(line)
		if line == "" || strings.HasPrefix(line, "#") || !fsx.IsFile(line) || slices.Contains(loginless, name) ||
			strings.HasSuffix(name, "-shell") {
			continue
		}
		listed = append(listed, line)
	}
	return sortedShells(listed), true
}

// sortedShells sorts paths by shell name and keeps each shell once: a folder linked under two names, such as /bin and /usr/bin, lists a
// shell once, and two shells of different names both stay.
func sortedShells(paths []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, path := range paths {
		if at := filepath.Join(fsx.Resolved(filepath.Dir(path)), filepath.Base(path)); !seen[at] {
			seen[at] = true
			out = append(out, path)
		}
	}
	slices.SortStableFunc(out, func(a, b string) int { return strings.Compare(filepath.Base(a), filepath.Base(b)) })
	return out
}
