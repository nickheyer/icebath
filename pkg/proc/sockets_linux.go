//go:build linux

package proc

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"net/netip"
	"os"
	"strconv"
	"strings"
)

// tcpEstablished is the TCP_ESTABLISHED state code in /proc/net/tcp and /proc/net/tcp6.
const tcpEstablished = "01"

// SocketOwners returns the other processes under this user account holding the established TCP client
// socket from local address client to remote address server. known is false if no matching
// established socket is listed in /proc/net/tcp or /proc/net/tcp6.
func SocketOwners(client, server netip.AddrPort) (pids []int, known bool) {
	if !client.IsValid() || !server.IsValid() || client.Port() == 0 || server.Port() == 0 {
		return nil, false
	}
	c, s := client.Addr().Unmap(), server.Addr().Unmap()
	inode := ""
	if c.Is4() && s.Is4() {
		inode = socketInode("/proc/net/tcp", formatProcAddr4(c, client.Port()), formatProcAddr4(s, server.Port()))
	}
	if inode == "" {
		inode = socketInode("/proc/net/tcp6", formatProcAddr6(c, client.Port()), formatProcAddr6(s, server.Port()))
	}
	if inode == "" {
		return nil, false
	}
	want := "socket:[" + inode + "]"
	for _, pid := range processes() {
		if pid == os.Getpid() {
			continue
		}
		dir := "/proc/" + strconv.Itoa(pid) + "/fd"
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if link, err := os.Readlink(dir + "/" + entry.Name()); err == nil && link == want {
				pids = append(pids, pid)
				break
			}
		}
	}
	return pids, true
}

// formatProcAddr4 encodes an IPv4 address and port in /proc/net/tcp's native-endian hex format.
func formatProcAddr4(addr netip.Addr, port uint16) string {
	b := addr.As4()
	return fmt.Sprintf("%08X:%04X", binary.NativeEndian.Uint32(b[:]), port)
}

// formatProcAddr6 encodes an IPv6 (or IPv4-mapped IPv6) address and port in /proc/net/tcp6's native-endian hex format.
func formatProcAddr6(addr netip.Addr, port uint16) string {
	b := addr.As16()
	return fmt.Sprintf("%08X%08X%08X%08X:%04X",
		binary.NativeEndian.Uint32(b[0:4]),
		binary.NativeEndian.Uint32(b[4:8]),
		binary.NativeEndian.Uint32(b[8:12]),
		binary.NativeEndian.Uint32(b[12:16]),
		port)
}

// socketInode returns the socket inode for an established TCP connection matching exact local and remote endpoints, or "".
func socketInode(table, local, remote string) string {
	f, err := os.Open(table)
	if err != nil {
		return ""
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) >= 10 && fields[1] == local && fields[2] == remote && fields[3] == tcpEstablished && fields[9] != "0" {
			return fields[9]
		}
	}
	return ""
}
