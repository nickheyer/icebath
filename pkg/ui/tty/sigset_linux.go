//go:build linux && !mips && !mipsle && !mips64 && !mips64le

package tty

// sigsetSize is the kernel sigset_t size in bytes (64 signals).
const sigsetSize = 8
