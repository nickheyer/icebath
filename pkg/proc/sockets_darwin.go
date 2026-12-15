//go:build darwin

package proc

import (
	"context"
	"net/netip"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"
)

// SocketOwners returns the other processes holding the established TCP client socket from local
// address client to remote address server, using lsof. known is false when lsof is unavailable,
// fails, or does not list a matching established socket.
func SocketOwners(client, server netip.AddrPort) (pids []int, known bool) {
	if !client.IsValid() || !server.IsValid() || client.Port() == 0 || server.Port() == 0 {
		return nil, false
	}
	wantClient := netip.AddrPortFrom(client.Addr().Unmap(), client.Port())
	wantServer := netip.AddrPortFrom(server.Addr().Unmap(), server.Port())
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/usr/sbin/lsof", "-nP", "-a", "-iTCP:"+strconv.Itoa(int(wantClient.Port())), "-sTCP:ESTABLISHED", "-Fpn")
	cmd.Env = []string{"PATH=/usr/sbin:/usr/bin:/bin", "LC_ALL=C"}
	out, err := cmd.Output()
	if err != nil && len(out) == 0 {
		return nil, false
	}
	// lsof emits p<pid> per process followed by n<local>-><remote> for each matching socket.
	pid := 0
	found := false
	for _, line := range strings.Split(string(out), "\n") {
		switch {
		case strings.HasPrefix(line, "p"):
			pid, _ = strconv.Atoi(line[1:])
		case strings.HasPrefix(line, "n"):
			lhs, rhs, ok := strings.Cut(line[1:], "->")
			if !ok {
				continue
			}
			gotLocal, errLocal := netip.ParseAddrPort(lhs)
			gotRemote, errRemote := netip.ParseAddrPort(rhs)
			if errLocal != nil || errRemote != nil {
				continue
			}
			if gotLocal.Addr().Unmap() != wantClient.Addr() || gotLocal.Port() != wantClient.Port() ||
				gotRemote.Addr().Unmap() != wantServer.Addr() || gotRemote.Port() != wantServer.Port() {
				continue
			}
			found = true
			if pid > 0 && pid != os.Getpid() && !slices.Contains(pids, pid) {
				pids = append(pids, pid)
			}
		}
	}
	return pids, found
}
