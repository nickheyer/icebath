//go:build !windows

package server

import "syscall"

// exclusive leaves the socket as it is: these systems never let another account bind an address and port a listening socket holds.
func exclusive(_, _ string, _ syscall.RawConn) error {
	return nil
}
