//go:build !(linux && !android && !386 && !arm && (cgo || amd64 || arm64 || loong64 || ppc64le || riscv64) && !faketime)

package server

// capArenas is a no-op on builds without glibc (macOS, Windows, Android, or pure-Go builds).
func capArenas(int, *Limits) {}
