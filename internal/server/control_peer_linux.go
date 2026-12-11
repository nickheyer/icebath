//go:build linux

package server

import (
	"net"

	"golang.org/x/sys/unix"
)

// peerUID returns the account of the process at the other end of conn from SO_PEERCRED.
func peerUID(conn *net.UnixConn) (int, bool) {
	raw, err := conn.SyscallConn()
	if err != nil {
		return 0, false
	}
	var cred *unix.Ucred
	var failed error
	if err := raw.Control(func(fd uintptr) { cred, failed = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED) }); err != nil ||
		failed != nil {
		return 0, false
	}
	return int(cred.Uid), true
}

// peerPID returns the process at the other end of conn from SO_PEERCRED, which the kernel recorded when that process connected.
func peerPID(conn *net.UnixConn) (int, bool) {
	raw, err := conn.SyscallConn()
	if err != nil {
		return 0, false
	}
	var cred *unix.Ucred
	var failed error
	if err := raw.Control(func(fd uintptr) { cred, failed = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED) }); err != nil ||
		failed != nil || cred.Pid <= 0 {
		return 0, false
	}
	return int(cred.Pid), true
}
