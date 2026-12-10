//go:build (darwin || linux) && (amd64 || arm64)

package msalruntime

import "github.com/ebitengine/purego"

// loadSupported reports whether this build supports loading the native library.
const loadSupported = true

// openLibrary loads the shared library using RTLD_NOW with local symbol scope, matching pymsalruntime.
func openLibrary(path string) (uintptr, error) {
	return purego.Dlopen(path, purego.RTLD_NOW|purego.RTLD_LOCAL)
}

func lookupSymbol(lib uintptr, name string) (uintptr, error) { return purego.Dlsym(lib, name) }

// call invokes a C function with pointer-sized arguments and returns its first result register.
//
//go:uintptrescapes
func call(fn uintptr, args ...uintptr) uintptr {
	r1, _, _ := purego.SyscallN(fn, args...)
	return r1
}

// newCompletionCallback creates a C callback wrapper for completion routines.
func newCompletionCallback(fn func(result, data uintptr)) uintptr {
	return purego.NewCallback(func(result, data uintptr) uintptr {
		fn(result, data)
		return 0
	})
}

// newLogCallback creates a C callback wrapper for the runtime log callback.
func newLogCallback(fn func(message uintptr, level int32, data uintptr)) uintptr {
	return purego.NewCallback(func(message uintptr, level int32, data uintptr) uintptr {
		fn(message, level, data)
		return 0
	})
}
