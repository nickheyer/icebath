//go:build !windows

package packages

import (
	"bufio"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/pkg/proc"
)

// Files of each system library a backend loads, the first part of a name ending in * standing for any version
var libraryFiles = map[string][]string{
	"cuda":      {"libcuda.so.1", "libcuda.so"},
	"vulkan":    {"libvulkan.so.1", "libvulkan.so"},
	"rocm":      {"libamdhip64.so*"},
	"levelzero": {"libze_loader.so.1", "libze_loader.so"},
	"opencl":    {"libOpenCL.so.1", "libOpenCL.so"},
}

// Whether the system has the library the backends name so, in a folder its loader searches
func Library(name string) bool {
	for _, dir := range libraryDirs() {
		for _, file := range libraryFiles[name] {
			if matches, _ := filepath.Glob(filepath.Join(dir, file)); len(matches) > 0 {
				return true
			}
		}
	}
	return false
}

// Folders the system's loader searches: those LD_LIBRARY_PATH names, those of ld.so.conf and the files it includes, the usual ones of
// each architecture, WSL's folder of the Windows driver, ROCm's own, and on Android and Termux the system's and Termux's
func libraryDirs() []string {
	dirs := filepath.SplitList(os.Getenv("LD_LIBRARY_PATH"))
	confs, _ := filepath.Glob("/etc/ld.so.conf.d/*.conf")
	for _, conf := range append([]string{"/etc/ld.so.conf"}, confs...) {
		f, err := os.Open(conf)
		if err != nil {
			continue
		}
		lines := bufio.NewScanner(f)
		for lines.Scan() {
			if line := strings.TrimSpace(lines.Text()); strings.HasPrefix(line, "/") {
				dirs = append(dirs, line)
			}
		}
		f.Close()
	}
	dirs = append(dirs, "/lib", "/lib64", "/usr/lib", "/usr/lib64", "/usr/local/lib", "/lib/x86_64-linux-gnu", "/usr/lib/x86_64-linux-gnu",
		"/lib/aarch64-linux-gnu", "/usr/lib/aarch64-linux-gnu", "/usr/lib/wsl/lib", "/system/lib64", "/vendor/lib64")
	if rocm, _ := filepath.Glob("/opt/rocm*/lib"); len(rocm) > 0 {
		dirs = append(dirs, rocm...)
	}
	if prefix := proc.TermuxPrefix(); prefix != "" {
		dirs = append(dirs, filepath.Join(prefix, "lib"))
	}
	slices.Sort(dirs)
	return slices.Compact(dirs)
}
