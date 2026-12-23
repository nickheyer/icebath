package remote

import (
	"net"
	"net/url"
	"strings"

	serverconfig "github.com/lotekrelay/icebath/v2/internal/server/config"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// Withheld says why a caller that reaches one profile only is shown neither the server password nor the connection link.
const Withheld = "The server password reaches every profile and this connection reaches one profile only, so it is not shown here. " +
	"Send /server from a client with access to every profile."

// Linked is the link a client on another computer connects to a server with, or why there is none.
type Linked struct {
	// URL with the password as user info, empty when Problem is set
	URL string
	// Address other computers reach the server at, without credentials, empty when there is none
	Address string
	// Password the server's listener accepts, empty when the server is without a password
	Password string
	// Why no link can be built, in a sentence that says what to do
	Problem string
}

// Link builds the link a client on another computer connects to a server with. public is server.public_url, listen the address the
// server listens on (empty when it listens on none), configured the server.address setting, and password the password the server's
// listener accepts. The public address wins when it is set, since it is what other computers reach through whatever forwards to the
// server. Without one, a server that listens on every interface is reached at an address of this computer other computers reach, IPv4
// first, and one that listens on a loopback address is reached by no other computer.
func Link(public, listen, configured, password string) Linked {
	if listen == "" {
		return Linked{Problem: "This server listens on no network address, so other computers cannot reach it."}
	}
	var u *url.URL
	if public = strings.TrimSpace(public); public != "" {
		if !strings.Contains(public, "://") {
			public = "http://" + public
		}
		parsed, err := url.Parse(public)
		if err != nil || parsed.Hostname() == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
			return Linked{Problem: serverconfig.PublicURL + " is not an address other computers can connect to. Set it to the address " +
				"that reaches this server, such as https://icebath.example.com."}
		}
		parsed.User, parsed.RawQuery, parsed.Fragment = nil, "", ""
		parsed.Path, parsed.RawPath = strings.TrimRight(parsed.Path, "/"), strings.TrimRight(parsed.RawPath, "/")
		u = parsed
	} else {
		host, port, err := net.SplitHostPort(listen)
		if err != nil {
			host, port = listen, serverconfig.Port
		}
		switch {
		case httpx.Loopback(host):
			return Linked{Problem: loopback(listen, configured)}
		case unspecified(host):
			if host = reachable(); host == "" {
				return Linked{Problem: "This computer has no network address another computer can reach. Set " + serverconfig.PublicURL +
					" to the address that reaches this server."}
			}
		}
		u = &url.URL{Scheme: "http", Host: net.JoinHostPort(host, port)}
	}
	linked := Linked{Address: u.String(), Password: password}
	if password == "" {
		linked.Problem = "This server has no password, so no client on another computer can sign in to it. A standalone icebath server " +
			"makes a password when it starts, " + serverconfig.Token + " sets a password for the next start, and " +
			serverconfig.TokenVariable + " in the server's environment gives it one in place of the saved one."
		return linked
	}
	u.User = url.UserPassword(user, password)
	linked.URL = u.String()
	return linked
}

// loopback says why a server that listens on listen, a loopback address, is reached by no other computer, and what to change: the
// server.address setting when the server listens where that setting says, or else server.public_url, the address that forwards to it.
func loopback(listen, configured string) string {
	said := "This server listens only on " + listen + ", so other computers cannot reach it."
	if port, ok := same(listen, configured); ok {
		return said + " Set " + serverconfig.Address + " to 0.0.0.0:" + port + " and restart the server, or set " + serverconfig.PublicURL +
			"."
	}
	return said + " The program that runs it chose that address. Set " + serverconfig.PublicURL + " when another address forwards to it."
}

// same reports whether the server listens on listen because the configured address says so: the same kind of host, and the same port
// or a configured port 0, which leaves the port to the system. It returns the configured port.
func same(listen, configured string) (string, bool) {
	host, port, err := net.SplitHostPort(listen)
	was, wasPort, wasErr := net.SplitHostPort(strings.TrimSpace(configured))
	if err != nil || wasErr != nil || port != wasPort && wasPort != "0" {
		return "", false
	}
	return wasPort, strings.EqualFold(host, was) || httpx.Loopback(host) && httpx.Loopback(was) || unspecified(host) && unspecified(was)
}

// unspecified reports whether host names every interface.
func unspecified(host string) bool {
	if host == "" {
		return true
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return ip != nil && ip.IsUnspecified()
}

// reachable returns an address of this computer another computer can reach: a global unicast address that is neither loopback nor
// link-local, IPv4 first.
func reachable() string {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return ""
	}
	six := ""
	for _, addr := range addrs {
		prefix, ok := addr.(*net.IPNet)
		if !ok || prefix.IP.IsLoopback() || prefix.IP.IsLinkLocalUnicast() || !prefix.IP.IsGlobalUnicast() {
			continue
		}
		if prefix.IP.To4() != nil {
			return prefix.IP.String()
		}
		if six == "" {
			six = prefix.IP.String()
		}
	}
	return six
}
