package doctor

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/internal/network"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// Longest a connection to one address of a host is waited for, alpha's
const knock = 2 * time.Second

// At most this many hosts are asked in one run
const most = 6

// Host every profile reaches, asked when its providers name none
const site = "icebath.app"

type checks struct {
	network   *network.Network
	providers *provider.Registry
}

// Registers the check of the route this computer has to the hosts icebath uses over IPv6
func Register(host *doctor.Doctor, n *network.Network, providers *provider.Registry) {
	host.Register(checks{network: n, providers: providers})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{{Name: "network.ipv6", Title: "IPv6 route", Area: doctor.AreaNetwork, Order: 10, Reach: doctor.Online,
		Limit: time.Minute, Run: c.ipv6}}
}

// One place a connection to a host goes to first: the host, or the proxy of the profile that stands before it
type target struct {
	host, port, shown string
	// The place is the proxy of the profile
	proxy bool
}

// Whether the hosts the profile uses, its providers' and icebath's own, answer over IPv6 where they give an IPv6 address, or the route
// this computer has for IPv6 only times out while IPv4 answers: every connection then waits for IPv6 to give up before it takes IPv4,
// which Prefer IPv4 spares. A route that is missing whole is no fault, as connections take IPv4 at once. Alpha's probe, with IPv4 asked
// beside it
func (c checks) ipv6(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	if c.network.IPv4() {
		return []doctor.Finding{{Status: doctor.Good, Text: "Connections try IPv4 first, as Prefer IPv4 says"}}, nil
	}
	var dead, unreached []string
	asked, proxied := 0, false
	for _, t := range c.targets(cfg) {
		v6 := addresses(ctx, t.host, "ip6")
		if len(v6) == 0 {
			continue
		}
		asked++
		err := knockAt(ctx, v6[0], t.port)
		if err == nil || unrouted(err) || !timedOut(err) {
			continue
		}
		v4 := addresses(ctx, t.host, "ip4")
		switch {
		case len(v4) == 0:
			// A host of IPv6 alone has nothing to prefer
		case knockAt(ctx, v4[0], t.port) == nil:
			dead = append(dead, t.shown)
		default:
			// Neither family answers from here: a network that reaches the world through a proxy only, or a host that is down
			unreached = append(unreached, t.shown)
			proxied = proxied || t.proxy
		}
	}
	var out []doctor.Finding
	if len(dead) > 0 {
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Connections over IPv6 time out while IPv4 answers",
			Detail: strings.Join(dead, ", "), Key: "dead", Fix: "Turn on Prefer IPv4 in Network of /settings, or have the IPv6 route of this network fixed. Until then every " +
				"connection waits for IPv6 to give up before it tries IPv4.",
			Repair: func(context.Context) (string, error) { return c.network.PreferIPv4() }})
	}
	if len(unreached) > 0 {
		fix := "Prefer IPv4 does not help with this. If this computer reaches the internet only through a proxy, name it in HTTPS_PROXY " +
			"in the .env of the profile, and icebath's connections go through it."
		if proxied {
			fix = "Prefer IPv4 does not help with this. Check that the proxy HTTPS_PROXY names is up and is the one this network uses."
		}
		out = append(out, doctor.Finding{Status: doctor.Note, Text: "Neither IPv6 nor IPv4 reaches some hosts icebath uses from this computer",
			Detail: strings.Join(unreached, ", "), Key: "unreached", Fix: fix})
	}
	switch {
	case len(out) > 0:
		return out, nil
	case asked == 0:
		return []doctor.Finding{{Status: doctor.Good, Text: "The hosts icebath uses give no IPv6 address, so connections take IPv4"}}, nil
	}
	return []doctor.Finding{{Status: doctor.Good, Text: "The hosts icebath uses answer over IPv6, or this computer has no IPv6 route"}}, nil
}

// Where the connections to the hosts the profile uses go first: each provider's address, or the proxy of the profile before it, this
// computer's own left out; icebath's own site where none is left
func (c checks) targets(cfg *config.Config) []target {
	var hosts []string
	for _, instance := range c.providers.Instances(cfg) {
		if parsed, err := url.Parse(instance.Spec.BaseURL); err == nil && parsed.Hostname() != "" && !httpx.Loopback(parsed.Hostname()) {
			hosts = append(hosts, parsed.Scheme+"://"+parsed.Host)
		}
	}
	hosts = append(hosts, "https://"+site)
	proxy := httpx.Proxy(cfg.Getenv)
	var out []target
	for _, address := range hosts {
		parsed, err := url.Parse(address)
		if err != nil {
			continue
		}
		t := target{host: parsed.Hostname(), port: parsed.Port(), shown: parsed.Hostname()}
		switch {
		case t.port != "":
		case parsed.Scheme == "http":
			t.port = "80"
		default:
			t.port = "443"
		}
		if via, err := proxy(&http.Request{Method: http.MethodGet, URL: parsed}); err == nil && via != nil {
			t = target{host: via.Hostname(), port: via.Port(), shown: "the proxy " + via.Host, proxy: true}
			if t.port == "" {
				t.port = map[string]string{"http": "80", "https": "443", "socks5": "1080", "socks5h": "1080"}[strings.ToLower(via.Scheme)]
			}
		}
		if t.host == "" || slices.ContainsFunc(out, func(o target) bool { return o.host == t.host && o.port == t.port }) {
			continue
		}
		out = append(out, t)
		if len(out) == most {
			break
		}
	}
	return out
}

// The addresses of the host of the family, ip4 or ip6, the address itself for an address of that family
func addresses(ctx context.Context, host, family string) []netip.Addr {
	if ip, err := netip.ParseAddr(host); err == nil {
		if ip.Unmap().Is4() == (family == "ip4") {
			return []netip.Addr{ip.Unmap()}
		}
		return nil
	}
	found, err := net.DefaultResolver.LookupNetIP(ctx, family, host)
	if err != nil {
		return nil
	}
	return found
}

// A connection to the address and port, opened and closed again within the knock
func knockAt(ctx context.Context, ip netip.Addr, port string) error {
	conn, err := httpx.Dialing(&net.Dialer{Timeout: knock})(ctx, "tcp", net.JoinHostPort(ip.String(), port))
	if err != nil {
		return err
	}
	return conn.Close()
}

// Whether the connection waited its whole time and gave up
func timedOut(err error) bool {
	var netErr net.Error
	return errors.Is(err, os.ErrDeadlineExceeded) || errors.Is(err, syscall.ETIMEDOUT) || errors.As(err, &netErr) && netErr.Timeout()
}

// Whether the system has no IPv6 route at all, so it refused at once: unreachable network or host, or no address to send from
func unrouted(err error) bool {
	var errno syscall.Errno
	if !errors.As(err, &errno) {
		return false
	}
	none := []syscall.Errno{syscall.ENETUNREACH, syscall.EHOSTUNREACH, syscall.EADDRNOTAVAIL}
	if runtime.GOOS == "windows" {
		none = []syscall.Errno{10051, 10065, 10049}
	}
	return slices.Contains(none, errno)
}
