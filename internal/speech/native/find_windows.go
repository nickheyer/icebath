//go:build windows

package native

import (
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// First name or name.dll beside the executable, in the system directory, then in the PATH directories
func find(name string) string {
	var dirs []string
	if exe, err := os.Executable(); err == nil {
		dirs = append(dirs, filepath.Dir(exe))
	}
	if system, err := windows.GetSystemDirectory(); err == nil {
		dirs = append(dirs, system)
	}
	dirs = append(dirs, envDirs("PATH")...)
	files := []string{name}
	if !strings.EqualFold(filepath.Ext(name), ".dll") {
		files = append(files, name+".dll")
	}
	for _, dir := range dirs {
		for _, file := range files {
			if path := filepath.Join(dir, file); fsx.IsFile(path) {
				return path
			}
		}
	}
	return ""
}
