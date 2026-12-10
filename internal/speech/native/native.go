// Package native loads shared libraries at runtime without cgo.
package native

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"unsafe"
)

// ErrUnsupported indicates dynamic library loading is unavailable on this platform.
var ErrUnsupported = errors.New("cannot load shared libraries on " + runtime.GOOS + "/" + runtime.GOARCH)

// ErrNotFound indicates the requested library could not be found.
var ErrNotFound = errors.New("library not found")

// ErrNoCallback indicates C-to-Go callbacks are unavailable on this platform.
var ErrNoCallback = errors.New("cannot create C callbacks on " + runtime.GOOS + "/" + runtime.GOARCH)

var errNotOpen = errors.New("library is not open")

// LoadError reports a failure to open a shared library.
type LoadError struct {
	Name string
	Err  error
}

func (e *LoadError) Error() string { return subject(text(e.Err, "cannot be opened"), e.Name) }

func (e *LoadError) Unwrap() error { return e.Err }

// SymbolError reports a missing symbol in a shared library.
type SymbolError struct {
	Library string
	Symbol  string
	Err     error
}

func (e *SymbolError) Error() string {
	message := text(e.Err, "not found")
	if e.Symbol != "" && !strings.Contains(message, e.Symbol) {
		message = "symbol " + e.Symbol + ": " + message
	}
	return subject(message, e.Library)
}

func (e *SymbolError) Unwrap() error { return e.Err }

// callbackError reports a failure to allocate a C callback.
type callbackError struct{ reason any }

func (e *callbackError) Error() string { return fmt.Sprintf("new C callback: %v", e.reason) }

// Library represents a loaded shared library that remains open for the process lifetime.
type Library struct {
	name   string
	handle uintptr
}

func (l *Library) label() string {
	if l == nil {
		return ""
	}
	return l.name
}

// Bind attaches a Go function pointer to an exported library symbol.
func (l *Library) Bind(fptr any, name string) error {
	addr, err := l.Symbol(name)
	if err != nil {
		return err
	}
	RegisterFunc(fptr, addr)
	return nil
}

// BindAll attaches all symbols in table atomically, failing if any is missing.
func (l *Library) BindAll(table map[string]any) error {
	addrs := map[string]uintptr{}
	for name := range table {
		addr, err := l.Symbol(name)
		if err != nil {
			return err
		}
		addrs[name] = addr
	}
	for name, fptr := range table {
		RegisterFunc(fptr, addrs[name])
	}
	return nil
}

func text(err error, fallback string) string {
	if err == nil || err.Error() == "" {
		return fallback
	}
	return err.Error()
}

func subject(message, name string) string {
	if name == "" || strings.Contains(message, name) {
		return message
	}
	return name + ": " + message
}

// CString returns a NUL-terminated copy of s.
func CString(s string) []byte {
	out := make([]byte, len(s)+1)
	copy(out, s)
	return out
}

// Chars appends a NUL-terminated copy of s to held and returns its pointer, or nil if empty.
func Chars(held *[][]byte, s string) *byte {
	if s == "" {
		return nil
	}
	buf := CString(s)
	*held = append(*held, buf)
	return &buf[0]
}

// GoString copies a NUL-terminated C string from address p, or returns empty for 0.
func GoString(p uintptr) string {
	if p == 0 {
		return ""
	}
	base := *(*unsafe.Pointer)(unsafe.Pointer(&p))
	n := 0
	for *(*byte)(unsafe.Add(base, n)) != 0 {
		n++
	}
	return string(unsafe.Slice((*byte)(base), n))
}

// Text copies a C string from a byte pointer, or returns empty for nil.
func Text(p *byte) string { return GoString(uintptr(unsafe.Pointer(p))) }

// PointerAt reads the pointer at index i from a C pointer array.
func PointerAt(array uintptr, i int) uintptr {
	base := *(*unsafe.Pointer)(unsafe.Pointer(&array))
	return *(*uintptr)(unsafe.Add(base, uintptr(i)*unsafe.Sizeof(uintptr(0))))
}

// At casts a C address to a typed Go pointer.
func At[T any](addr uintptr) *T { return (*T)(*(*unsafe.Pointer)(unsafe.Pointer(&addr))) }

// Floats copies n float32 samples from C memory.
func Floats(addr uintptr, n int32) []float32 {
	if addr == 0 || n <= 0 {
		return nil
	}
	return append([]float32(nil), unsafe.Slice(At[float32](addr), int(n))...)
}

// Find resolves a short library name to its soname or path, or returns empty if not found.
func Find(name string) string {
	if name == "" {
		return ""
	}
	return find(name)
}

// envDirs splits a path list environment variable into non-empty entries.
func envDirs(key string) []string {
	var dirs []string
	for _, dir := range filepath.SplitList(os.Getenv(key)) {
		if dir != "" {
			dirs = append(dirs, dir)
		}
	}
	return dirs
}
