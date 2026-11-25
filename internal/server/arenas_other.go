//go:build !(linux && !android && !386 && !arm && (cgo || amd64 || arm64 || loong64 || ppc64le || riscv64) && !faketime)

package server

// Caps nothing: no allocator of glibc can be reached from this build, as on macOS, Windows, Android and builds that load no C code
func capArenas(int, *Limits) {}
