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

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/internal/network"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// knock is the per-probe TCP connection timeout.
const knock = 2 * time.Second

// most caps how many targets are probed per doctor run.
const most = 6

// site is the fallback hostname probed when no provider URLs are configured.
const site = "icebath.app"

type checks struct {
	network   *network.Network
	providers *provider.Registry
}

// Register adds the IPv6 connectivity check to doctor.
func Register(host *doctor.Doctor, n *network.Network, providers *provider.Registry) {
	host.Register(checks{network: n, providers: providers})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{{Name: "network.ipv6", Title: "IPv6 route", Area: doctor.AreaNetwork, Order: 10, Reach: doctor.Online,
		Limit: time.Minute, Run: c.ipv6}}
}

// target is a destination host:port or proxy endpoint to probe.
type target struct {
	host, port, shown string
	// True when probing the profile's HTTP/SOCKS proxy.
	proxy bool
}

// ipv6 detects broken IPv6 routes where IPv6 connections time out while IPv4 succeeds.
func (c checks) ipv6(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	if c.network.IPv4() {
		return []doctor.Finding{{Status: doctor.Good, Text: "Prefer IPv4 is enabled; connections try IPv4 first"}}, nil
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
			// Skip IPv6-only hosts since falling back to IPv4 is impossible.
		case knockAt(ctx, v4[0], t.port) == nil:
			dead = append(dead, t.shown)
		default:
			// Neither IPv4 nor IPv6 succeeded: likely a proxy-only network or unreachable host.
			unreached = append(unreached, t.shown)
			proxied = proxied || t.proxy
		}
	}
	var out []doctor.Finding
	if len(dead) > 0 {
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Connections over IPv6 time out while IPv4 answers",
			Detail: strings.Join(dead, ", "), Key: "dead", Fix: "Enable Prefer IPv4 under Network in /settings, or fix the network's IPv6 " +
				"route so connections do not stall waiting for IPv6 timeouts.",
			Repair: func(context.Context) (string, error) { return c.network.PreferIPv4() }})
	}
	if len(unreached) > 0 {
		fix := "Prefer IPv4 will not resolve this. If internet access requires a proxy, set HTTPS_PROXY in the profile's .env."
		if proxied {
			fix = "Prefer IPv4 will not resolve this. Verify that the proxy configured in HTTPS_PROXY is running and reachable."
		}
		out = append(out, doctor.Finding{Status: doctor.Note, Text: "Some hosts used by icebath are unreachable over both IPv6 and IPv4",
			Detail: strings.Join(unreached, ", "), Key: "unreached", Fix: fix})
	}
	switch {
	case len(out) > 0:
		return out, nil
	case asked == 0:
		return []doctor.Finding{{Status: doctor.Good, Text: "Configured hosts have no AAAA records, so connections use IPv4 directly"}}, nil
	}
	return []doctor.Finding{{Status: doctor.Good, Text: "Hosts respond over IPv6 or this machine has no IPv6 route configured"}}, nil
}

// targets collects unique external host:port or proxy targets from configured providers and site.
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
			t = target{host: via.Hostname(), port: via.Port(), shown: "proxy " + via.Host, proxy: true}
			if t.port == "" {
				switch strings.ToLower(via.Scheme) {
				case "http":
					t.port = "80"
				case "https":
					t.port = "443"
				case "socks4", "socks4a", "socks5", "socks5h":
					t.port = "1080"
				default:
					continue
				}
			}
		}
		if t.host == "" || t.port == "" || slices.ContainsFunc(out, func(o target) bool { return o.host == t.host && o.port == t.port }) {
			continue
		}
		out = append(out, t)
		if len(out) == most {
			break
		}
	}
	return out
}

// addresses resolves IPv4 or IPv6 addresses for host.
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

// knockAt tests a TCP connection to ip:port with the knock timeout.
func knockAt(ctx context.Context, ip netip.Addr, port string) error {
	conn, err := httpx.Dialing(&net.Dialer{Timeout: knock})(ctx, "tcp", net.JoinHostPort(ip.String(), port))
	if err != nil {
		return err
	}
	return conn.Close()
}

// timedOut reports whether err indicates a connection timeout.
func timedOut(err error) bool {
	var netErr net.Error
	return errors.Is(err, os.ErrDeadlineExceeded) || errors.Is(err, syscall.ETIMEDOUT) || errors.As(err, &netErr) && netErr.Timeout()
}

// unrouted reports whether err indicates an immediate lack of IPv6 routing rather than a timeout.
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
