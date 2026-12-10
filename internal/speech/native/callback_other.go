//go:build !((((darwin || freebsd || netbsd) && (amd64 || arm64)) || (linux && (cgo || !android) && (amd64 || arm64 || loong64 || ppc64le || riscv64 || (cgo && s390x))) || (windows && (amd64 || arm64))) && !faketime)

package native

// NewCallback returns ErrNoCallback on platforms without C-to-Go callback support.
func NewCallback(fn any) (uintptr, error) { return 0, ErrNoCallback }
