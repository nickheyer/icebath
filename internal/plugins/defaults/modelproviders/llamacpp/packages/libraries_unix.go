//go:build !windows

package packages

import (
	"bufio"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// libraryFiles maps backend dependency names to shared library glob patterns, built on first use.
var libraryFiles = sync.OnceValue(func() map[string][]string {
	return map[string][]string{
		"cuda":      {"libcuda.so.1", "libcuda.so"},
		"vulkan":    {"libvulkan.so.1", "libvulkan.so"},
		"rocm":      {"libamdhip64.so*"},
		"levelzero": {"libze_loader.so.1", "libze_loader.so"},
		"opencl":    {"libOpenCL.so.1", "libOpenCL.so"},
	}
})

// Library reports whether the named system library exists in standard search paths.
func Library(name string) bool {
	files := libraryFiles()[name]
	for _, dir := range libraryDirs() {
		for _, file := range files {
			if matches, _ := filepath.Glob(filepath.Join(dir, file)); len(matches) > 0 {
				return true
			}
		}
	}
	return false
}

// libraryDirs returns deduplicated directories searched for shared libraries (LD_LIBRARY_PATH, ld.so.conf, standard, WSL, ROCm, and Termux paths).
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
		if err := lines.Err(); err != nil {
			log.Debug().Err(err).Str("file", conf).Msg("Stopped reading a library search path file early; its later entries are not searched")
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
