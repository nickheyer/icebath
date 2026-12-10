//go:build windows

package packages

import (
	"os"
	"path/filepath"
)

// libraryFiles maps backend dependency names to DLL glob patterns.
var libraryFiles = map[string][]string{
	"cuda":      {"nvcuda.dll"},
	"vulkan":    {"vulkan-1.dll"},
	"rocm":      {"amdhip64*.dll"},
	"levelzero": {"ze_loader.dll"},
	"opencl":    {"OpenCL.dll"},
}

// Library reports whether the named DLL exists in System32 or HIP_PATH.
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
