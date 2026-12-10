//go:build linux && (mips || mipsle || mips64 || mips64le)

package tty

// sigsetSize is the kernel sigset_t size in bytes (128 signals on MIPS).
const sigsetSize = 16
