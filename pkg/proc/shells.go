package proc

import (
	"bufio"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// loginless names the programs /etc/shells lists that give no interactive shell.
var loginless = []string{"nologin", "false", "true", "rbash", "rzsh", "rksh", "rssh", "scponly"}

// Shells returns the interactive shells /etc/shells lists on this computer, sorted by name, each once. It is empty on a computer
// without that file.
func Shells() []string {
	f, err := os.Open("/etc/shells")
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []string
	seen := map[string]bool{}
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		name := filepath.Base(line)
		if line == "" || strings.HasPrefix(line, "#") || !fsx.IsFile(line) || slices.Contains(loginless, name) ||
			strings.HasSuffix(name, "-shell") {
			continue
		}
		// A folder linked under two names, such as /bin and /usr/bin, lists a shell once, and two shells of different names both stay.
		if at := filepath.Join(fsx.Resolved(filepath.Dir(line)), name); !seen[at] {
			seen[at] = true
			out = append(out, line)
		}
	}
	slices.SortStableFunc(out, func(a, b string) int { return strings.Compare(filepath.Base(a), filepath.Base(b)) })
	return out
}
