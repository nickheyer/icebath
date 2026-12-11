//go:build darwin

package server

import (
	"net"

	"golang.org/x/sys/unix"
)

// peerUID returns the account of the process at the other end of conn from LOCAL_PEERCRED.
func peerUID(conn *net.UnixConn) (int, bool) {
	raw, err := conn.SyscallConn()
	if err != nil {
		return 0, false
	}
	var cred *unix.Xucred
	var failed error
	if err := raw.Control(func(fd uintptr) { cred, failed = unix.GetsockoptXucred(int(fd), unix.SOL_LOCAL, unix.LOCAL_PEERCRED) }); err != nil ||
		failed != nil {
		return 0, false
	}
	return int(cred.Uid), true
}

// peerPID returns the process at the other end of conn from LOCAL_PEERPID, which the kernel recorded when that process connected.
func peerPID(conn *net.UnixConn) (int, bool) {
	raw, err := conn.SyscallConn()
	if err != nil {
		return 0, false
	}
	var pid int
	var failed error
	if err := raw.Control(func(fd uintptr) { pid, failed = unix.GetsockoptInt(int(fd), unix.SOL_LOCAL, unix.LOCAL_PEERPID) }); err != nil ||
		failed != nil || pid <= 0 {
		return 0, false
	}
	return pid, true
}
