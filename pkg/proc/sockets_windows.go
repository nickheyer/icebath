//go:build windows

package proc

import (
	"encoding/binary"
	"net/netip"
	"os"
	"slices"
	"unsafe"

	"golang.org/x/sys/windows"
)

var getExtendedTCPTable = windows.NewLazySystemDLL("iphlpapi.dll").NewProc("GetExtendedTcpTable")

const (
	// TCP_TABLE_OWNER_PID_CONNECTIONS returns connected TCP rows with their owning PID.
	tcpTableOwnerPIDConnections = 4
	// MIB_TCP_STATE_ESTAB is the Windows TCP established state code.
	mibTCPStateEstab = 5
)

// SocketOwners returns the other processes owning the established TCP client socket from local
// address client to remote address server. known is false when the TCP tables cannot be read or
// do not contain a matching established socket.
func SocketOwners(client, server netip.AddrPort) (pids []int, known bool) {
	if !client.IsValid() || !server.IsValid() || client.Port() == 0 || server.Port() == 0 || getExtendedTCPTable.Find() != nil {
		return nil, false
	}
	wantClient := netip.AddrPortFrom(client.Addr().Unmap(), client.Port())
	wantServer := netip.AddrPortFrom(server.Addr().Unmap(), server.Port())
	found := false

	// Check IPv4 (MIB_TCPROW_OWNER_PID, 24 bytes) and IPv6 (MIB_TCP6ROW_OWNER_PID, 56 bytes).
	for _, af := range []uint32{windows.AF_INET, windows.AF_INET6} {
		size := uint32(0)
		getExtendedTCPTable.Call(0, uintptr(unsafe.Pointer(&size)), 0, uintptr(af), tcpTableOwnerPIDConnections, 0)
		for range 4 {
			if size == 0 {
				break
			}
			table := make([]byte, size)
			status, _, _ := getExtendedTCPTable.Call(uintptr(unsafe.Pointer(&table[0])), uintptr(unsafe.Pointer(&size)), 0, uintptr(af),
				tcpTableOwnerPIDConnections, 0)
			if windows.Errno(status) == windows.ERROR_INSUFFICIENT_BUFFER {
				continue
			}
			if status != 0 || len(table) < 4 {
				break
			}
			count := int(binary.LittleEndian.Uint32(table))
			if af == windows.AF_INET {
				const rowSize = 24
				for i := 0; i < count && 4+(i+1)*rowSize <= len(table); i++ {
					row := table[4+i*rowSize:]
					if binary.LittleEndian.Uint32(row[0:4]) != mibTCPStateEstab {
						continue
					}
					localAddr := netip.AddrFrom4([4]byte(row[4:8]))
					localPort := binary.BigEndian.Uint16(row[8:10])
					remoteAddr := netip.AddrFrom4([4]byte(row[12:16]))
					remotePort := binary.BigEndian.Uint16(row[16:18])
					if localAddr != wantClient.Addr() || localPort != wantClient.Port() ||
						remoteAddr != wantServer.Addr() || remotePort != wantServer.Port() {
						continue
					}
					found = true
					owner := int(binary.LittleEndian.Uint32(row[20:24]))
					if owner > 0 && owner != os.Getpid() && !slices.Contains(pids, owner) {
						pids = append(pids, owner)
					}
				}
			} else {
				const rowSize = 56
				for i := 0; i < count && 4+(i+1)*rowSize <= len(table); i++ {
					row := table[4+i*rowSize:]
					if binary.LittleEndian.Uint32(row[48:52]) != mibTCPStateEstab {
						continue
					}
					localAddr := netip.AddrFrom16([16]byte(row[0:16])).Unmap()
					localPort := binary.BigEndian.Uint16(row[20:22])
					remoteAddr := netip.AddrFrom16([16]byte(row[24:40])).Unmap()
					remotePort := binary.BigEndian.Uint16(row[44:46])
					if localAddr != wantClient.Addr() || localPort != wantClient.Port() ||
						remoteAddr != wantServer.Addr() || remotePort != wantServer.Port() {
						continue
					}
					found = true
					owner := int(binary.LittleEndian.Uint32(row[52:56]))
					if owner > 0 && owner != os.Getpid() && !slices.Contains(pids, owner) {
						pids = append(pids, owner)
					}
				}
			}
			break
		}
	}
	return pids, found
}
