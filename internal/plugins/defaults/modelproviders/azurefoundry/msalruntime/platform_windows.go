//go:build windows && (amd64 || arm64 || 386)

package msalruntime

import (
	"fmt"
	"path/filepath"

	"github.com/ebitengine/purego"
	"golang.org/x/sys/windows"
)

// loadSupported reports whether this build supports loading the native library.
const loadSupported = true

// openLibrary loads the DLL and searches its directory for dependent libraries.
func openLibrary(path string) (uintptr, error) {
	full, err := filepath.Abs(path)
	if err != nil {
		full = path
	}
	h, err := windows.LoadLibraryEx(full, 0, windows.LOAD_LIBRARY_SEARCH_DEFAULT_DIRS|windows.LOAD_LIBRARY_SEARCH_DLL_LOAD_DIR)
	if err != nil {
		return 0, fmt.Errorf("Failed to load library %s or its dependencies: %v", full, err)
	}
	return uintptr(h), nil
}

func lookupSymbol(lib uintptr, name string) (uintptr, error) {
	addr, err := windows.GetProcAddress(windows.Handle(lib), name)
	if err != nil || addr == 0 {
		return 0, fmt.Errorf("The msalruntime library is missing function %s.", name)
	}
	return addr, nil
}

// call invokes a cdecl C function with pointer-sized arguments and returns its result register.
//
//go:uintptrescapes
func call(fn uintptr, args ...uintptr) uintptr {
	r1, _, _ := purego.SyscallN(fn, args...)
	return r1
}

// newCompletionCallback creates a cdecl callback wrapper for completion routines.
func newCompletionCallback(fn func(result, data uintptr)) uintptr {
	return purego.NewCallback(func(_ purego.CDecl, result, data uintptr) uintptr {
		fn(result, data)
		return 0
	})
}

// newLogCallback creates a cdecl callback wrapper for the runtime log callback.
func newLogCallback(fn func(message uintptr, level int32, data uintptr)) uintptr {
	return purego.NewCallback(func(_ purego.CDecl, message uintptr, level int32, data uintptr) uintptr {
		fn(message, level, data)
		return 0
	})
}
