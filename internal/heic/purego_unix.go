//go:build linux && !(nodynamic || arm || 386 || mips || mipsle || loong64)

package heic

import (
	"debug/elf"
	"fmt"
	"runtime"

	"github.com/ebitengine/purego"
)

const (
	libname = "libheif.so"
)

func loadLibrary() (uintptr, error) {
	if runtime.GOOS == "linux" && !isDynamicBinary() {
		return 0, fmt.Errorf("not a dynamic binary")
	}

	handle, err := purego.Dlopen(libname, purego.RTLD_NOW|purego.RTLD_GLOBAL)
	if err != nil {
		return 0, fmt.Errorf("cannot load library: %w", err)
	}

	return handle, nil
}

// isDynamicBinary reports whether the running executable is dynamically linked. libheif is opened on first use rather than at start, so
// it reads /proc/self/exe, which is the running executable's file even after the path it started from was replaced or removed.
func isDynamicBinary() bool {
	fl, err := elf.Open("/proc/self/exe")
	if err != nil {
		return false
	}

	defer fl.Close()

	_, err = fl.DynamicSymbols()
	if err == nil {
		return true
	}

	return false
}
