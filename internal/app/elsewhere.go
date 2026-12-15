package app

import (
	"net"
	"net/url"
	"strings"

	"github.com/nickheyer/icebath/v2/pkg/harness"
	"github.com/nickheyer/icebath/v2/pkg/proc"
)

// elsewhere reports whether reach connects to a server on a remote machine rather than a local filesystem:
// excludes in-process servers, local settings-folder servers, Unix sockets, localhost, and local interface IPs.
func elsewhere(reach harness.Reach) bool {
	if reach.Server == "" || reach.Local {
		return false
	}
	address := strings.TrimSpace(reach.Server)
	// Extracting the host from URLs keeps bare host:port addresses intact (url.Parse treats bare host:port as a scheme).
	if parsed, err := url.Parse(address); err == nil && parsed.Scheme != "" {
		switch {
		case parsed.Scheme == "unix":
			return false
		case parsed.Host != "":
			address = parsed.Host
		}
	}
	host := address
	if named, _, err := net.SplitHostPort(address); err == nil {
		host = named
	}
	host = strings.Trim(host, "[]")
	if strings.EqualFold(host, "localhost") {
		return false
	}
	ip := net.ParseIP(host)
	return ip == nil || !ip.IsLoopback() && !ip.IsUnspecified() && !proc.HasInterfaceAddress(host)
}
