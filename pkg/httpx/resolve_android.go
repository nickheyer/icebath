//go:build android && !cgo

package httpx

import (
	"bufio"
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// Name servers asked when Termux names none, those Termux's own resolv-conf package names
var publicServers = []string{"8.8.8.8", "8.8.4.4"}

// Name servers of Termux's resolv.conf, read once: Android keeps no /etc/resolv.conf, which a build without cgo reads, and Termux names
// them in its own folder, as the Go of Termux is changed to read
var nameServers = sync.OnceValue(func() []string {
	prefix := os.Getenv("PREFIX")
	if !filepath.IsAbs(prefix) {
		prefix = "/data/data/com.termux/files/usr"
	}
	f, err := os.Open(filepath.Join(prefix, "etc", "resolv.conf"))
	if err != nil {
		return publicServers
	}
	defer f.Close()
	var out []string
	lines := bufio.NewScanner(f)
	for lines.Scan() {
		if fields := strings.Fields(lines.Text()); len(fields) >= 2 && fields[0] == "nameserver" && net.ParseIP(fields[1]) != nil {
			out = append(out, fields[1])
		}
	}
	if len(out) == 0 {
		return publicServers
	}
	return out
})

// The resolver of the process asks Termux's name servers: Go, finding no resolv.conf, asks the two of loopback, which this turns into the
// first and the second of Termux's
func init() {
	net.DefaultResolver.PreferGo = true
	net.DefaultResolver.Dial = func(ctx context.Context, network, address string) (net.Conn, error) {
		servers := nameServers()
		server := servers[0]
		if host, _, err := net.SplitHostPort(address); err == nil && host == "::1" && len(servers) > 1 {
			server = servers[1]
		}
		return Dialing(&net.Dialer{})(ctx, network, net.JoinHostPort(server, "53"))
	}
}
