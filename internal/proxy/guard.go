package proxy

import (
	"net"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// Refusal codes sent in the error body of a request the proxy turns away.
const (
	hostRefused   = "host_not_allowed"
	originRefused = "origin_not_allowed"
	keyRequired   = "proxy_key_required"
)

// loopbackNames are the host names every proxy accepts for itself.
var loopbackNames = []string{"localhost", "127.0.0.1", "::1"}

// guard decides which requests reach the proxy. The proxy attaches the operator's sign-in to whatever reaches it, so a web page in the
// operator's browser must not be able to drive it. A proxy bound to a loopback or specific address accepts only its own host names,
// which turns away a page that rebinds a name of its own to this address, and refuses any Origin but its own. Browsers leave Origin off
// GET requests but always send Sec-Fetch-Site, which a page cannot forge, so that is judged too. Programs that are not browsers send
// neither and pass. A proxy bound to every address was opened to the network on purpose, so any host name may reach it; it then has no
// origin of its own to match, and a rebinding page is same-origin with its host name, so every request a page makes is refused there.
type guard struct {
	wildcard bool
	local    bool
	allowed  []string
}

// guarding returns the guard for a proxy listening on address, a host and port.
func guarding(address string) guard {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		host = address
	}
	bound := canonical(strings.Trim(host, "[]"))
	return guard{wildcard: wildcard(bound), local: httpx.Loopback(bound), allowed: append(append([]string{}, loopbackNames...), bound)}
}

// refusal returns the code that refuses a request with the given Host header, Origin and Sec-Fetch-Site headers, or "" to let it
// through. hasOrigin and hasSite report whether the request carried each header at all.
func (g guard) refusal(host, origin string, hasOrigin bool, site string, hasSite bool) string {
	target, ok := authority(host)
	if !ok || !g.wildcard && !slices.Contains(g.allowed, target.host) {
		return hostRefused
	}
	if hasOrigin {
		scheme, rest, found := strings.Cut(strings.TrimSpace(origin), "://")
		from, parsed := authority(rest)
		if g.wildcard || !found || !strings.EqualFold(scheme, "http") || !parsed || from != target {
			return originRefused
		}
	}
	if hasSite {
		site = strings.ToLower(strings.TrimSpace(site))
		// A request no foreign page made says none (typed address) or same-origin (the proxy's own page). On a wildcard bind a rebinding
		// page is same-origin with its host name, so only none passes there.
		if site != "none" && (g.wildcard || site != "same-origin") {
			return originRefused
		}
	}
	return ""
}

// place is a host name and port read from a Host header or an Origin.
type place struct {
	host string
	port int
}

// authority reads the host name and port of a Host header or Origin authority, failing closed on anything malformed. A missing port
// reads as 80, since an Origin leaves out the default port that a Host header may spell out.
func authority(text string) (place, bool) {
	if text == "" || strings.ContainsAny(text, "@/\\?# \t") {
		return place{}, false
	}
	parsed, err := url.Parse("//" + text)
	if err != nil {
		return place{}, false
	}
	port := 80
	if given := parsed.Port(); given != "" {
		number, err := strconv.Atoi(given)
		if err != nil || number < 0 || number > 65535 {
			return place{}, false
		}
		if number != 0 {
			port = number
		}
	}
	host := parsed.Hostname()
	if host == "" {
		return place{}, false
	}
	return place{host: canonical(host), port: port}, true
}

// canonical returns the comparable form of a host name: lowercase, without the trailing dot of an absolute name, and an IP address in
// its shortest form. A rebound name stays foreign either way.
func canonical(host string) string {
	host = strings.TrimRight(strings.ToLower(host), ".")
	if addr, err := netip.ParseAddr(host); err == nil {
		return addr.Unmap().String()
	}
	return host
}

// wildcard reports whether bound, a canonical host, listens on every address.
func wildcard(bound string) bool {
	if bound == "" {
		return true
	}
	addr, err := netip.ParseAddr(bound)
	return err == nil && addr.IsUnspecified()
}
