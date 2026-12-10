//go:build !windows

package tools

import (
	"io/fs"
	"os"
	"syscall"
)

func pidNamespace() (uint64, bool) {
	info, err := os.Stat("/proc/self/ns/pid")
	if err != nil {
		return 0, false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	return uint64(st.Ino), ok
}

// detached starts a new session so a shared Chromium instance outlives the launching process.
func detached() *syscall.SysProcAttr { return &syscall.SysProcAttr{Setsid: true} }

// ownedClosed reports whether info is owned by this user and denies group or other write access.
func ownedClosed(info fs.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Getuid() && st.Mode&0o022 == 0
}

// ask sends SIGTERM to p.
func ask(p *os.Process) error { return p.Signal(syscall.SIGTERM) }

// debugDetached starts a new session so the user's debug browser outlives icebath.
func debugDetached() *syscall.SysProcAttr { return &syscall.SysProcAttr{Setsid: true} }

// reuseAddr enables SO_REUSEADDR on a probe socket before binding.
func reuseAddr(_, _ string, c syscall.RawConn) error {
	var serr error
	if err := c.Control(func(fd uintptr) { serr = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_REUSEADDR, 1) }); err != nil {
		return err
	}
	return serr
}
