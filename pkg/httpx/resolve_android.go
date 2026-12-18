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

// publicServers lists fallback DNS servers used when Termux has no resolv.conf.
var publicServers = []string{"8.8.8.8", "8.8.4.4"}

// nameServers reads Termux's resolv.conf once because Android has no /etc/resolv.conf for non-cgo builds.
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

// resolving makes ConfigureResolver change net.DefaultResolver once.
var resolving sync.Once

// ConfigureResolver points net.DefaultResolver at Termux's DNS servers instead of localhost, where a Go resolver without cgo asks on
// Android. The program's entry calls it before anything connects.
func ConfigureResolver() {
	resolving.Do(configureResolver)
}

// configureResolver sends every lookup of net.DefaultResolver to the first Termux DNS server, or to the second for a lookup addressed to
// the IPv6 loopback.
func configureResolver() {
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
