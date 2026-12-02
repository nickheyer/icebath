//go:build windows

package packages

import (
	"os"
	"path/filepath"
)

// Files of each system library a backend loads, a name ending in * standing for any version of it
var libraryFiles = map[string][]string{
	"cuda":      {"nvcuda.dll"},
	"vulkan":    {"vulkan-1.dll"},
	"rocm":      {"amdhip64*.dll"},
	"levelzero": {"ze_loader.dll"},
	"opencl":    {"OpenCL.dll"},
}

// Whether Windows has the library the backends name so: in System32, where drivers put them, or for ROCm in the HIP SDK HIP_PATH names
func Library(name string) bool {
	root := os.Getenv("SystemRoot")
	if root == "" {
		root = `C:\Windows`
	}
	dirs := []string{filepath.Join(root, "System32")}
	if hip := os.Getenv("HIP_PATH"); hip != "" {
		dirs = append(dirs, filepath.Join(hip, "bin"))
	}
	for _, dir := range dirs {
		for _, file := range libraryFiles[name] {
			if matches, _ := filepath.Glob(filepath.Join(dir, file)); len(matches) > 0 {
				return true
			}
		}
	}
	return false
}
