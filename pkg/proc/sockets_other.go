//go:build !linux && !darwin && !windows

package proc

import "net/netip"

// SocketOwners returns false on platforms where TCP socket ownership is not inspected.
func SocketOwners(netip.AddrPort, netip.AddrPort) ([]int, bool) {
	return nil, false
}
