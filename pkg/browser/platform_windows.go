package browser

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// pathBrowsers lists GUI browsers checked on PATH as fallbacks.
var pathBrowsers = []string{"firefox", "chrome", "msedge", "brave", "opera", "seamonkey"}

// platformLaunchers tries the Windows URL handler first, then Edge install paths, then browsers on PATH.
func platformLaunchers() []Launcher {
	out := []Launcher{{}}
	seen := map[string]bool{}
	add := func(path string) {
		if key := strings.ToLower(filepath.Clean(path)); !seen[key] {
			seen[key] = true
			out = append(out, Launcher{Args: []string{path, "%s"}})
		}
	}
	for _, dir := range []string{os.Getenv("ProgramFiles(x86)"), os.Getenv("ProgramFiles")} {
		if dir == "" {
			continue
		}
		edge := filepath.Join(dir, "Microsoft", "Edge", "Application", "msedge.exe")
		if fsx.IsFile(edge) {
			add(edge)
		}
	}
	for _, name := range pathBrowsers {
		if path, err := exec.LookPath(name); err == nil {
			add(path)
		}
	}
	return out
}

// systemOpen delegates target to the default Windows shell URL handler.
func systemOpen(target string) error {
	file, err := windows.UTF16PtrFromString(target)
	if err != nil {
		return err
	}
	return windows.ShellExecute(0, nil, file, nil, nil, windows.SW_SHOWNORMAL)
}
