//go:build unix && !linux && !darwin

package server

import "net"

// peerUID cannot read peer credentials here, so no peer is verified and no ticket is minted.
func peerUID(*net.UnixConn) (int, bool) {
	return 0, false
}

// peerPID cannot read peer credentials here, so no peer process is known.
func peerPID(*net.UnixConn) (int, bool) {
	return 0, false
}
