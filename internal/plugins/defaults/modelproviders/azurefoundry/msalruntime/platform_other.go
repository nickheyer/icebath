//go:build !(((darwin || linux) && (amd64 || arm64)) || (windows && (amd64 || arm64 || 386)))

package msalruntime

import (
	"errors"
	"runtime"
)

// loadSupported reports whether this build supports loading the native library.
const loadSupported = false

var errNoLoader = errors.New("The msalruntime library cannot be loaded on " + runtime.GOOS + "/" + runtime.GOARCH + ".")

func openLibrary(string) (uintptr, error) { return 0, errNoLoader }

func lookupSymbol(uintptr, string) (uintptr, error) { return 0, errNoLoader }

// call is a no-op stub because Load rejects unsupported platforms before any C call.
func call(uintptr, ...uintptr) uintptr { return 0 }

func newCompletionCallback(func(result, data uintptr)) uintptr { return 0 }

func newLogCallback(func(message uintptr, level int32, data uintptr)) uintptr { return 0 }
