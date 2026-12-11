//go:build windows

package server

import (
	"syscall"

	"golang.org/x/sys/windows"
)

// soExclusiveAddrUse is SO_EXCLUSIVEADDRUSE, the bitwise complement of SO_REUSEADDR, which x/sys does not name.
const soExclusiveAddrUse = ^windows.SO_REUSEADDR

// exclusive sets SO_EXCLUSIVEADDRUSE on a socket before it binds, so no other socket, of any account, can bind the same address and
// port while this one is open.
func exclusive(_, _ string, raw syscall.RawConn) error {
	var failed error
	if err := raw.Control(func(fd uintptr) {
		failed = windows.SetsockoptInt(windows.Handle(fd), windows.SOL_SOCKET, soExclusiveAddrUse, 1)
	}); err != nil {
		return err
	}
	return failed
}
