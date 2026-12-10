//go:build (((darwin || freebsd || netbsd) && (amd64 || arm64)) || (linux && (cgo || !android) && (amd64 || arm64 || loong64 || ppc64le || riscv64 || (cgo && s390x))) || (windows && (amd64 || arm64))) && !faketime

package native

import "github.com/ebitengine/purego"

// NewCallback allocates a C function pointer for fn, returning an error if the process exceeds the platform limit.
func NewCallback(fn any) (cb uintptr, err error) {
	defer func() {
		if r := recover(); r != nil {
			cb, err = 0, &callbackError{reason: r}
		}
	}()
	return purego.NewCallback(fn), nil
}
