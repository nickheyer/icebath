package httpx

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"net/netip"
	"sync/atomic"
	"time"
)

// ipv4 controls whether outbound connections try IPv4 addresses first (per network.force_ipv4).
var ipv4 atomic.Bool

// PreferIPv4 makes every connection dialed through Dialing try IPv4 addresses before IPv6, which helps where IPv6 routes time out. Every
// transport icebath makes dials through Dialing (Transport, Dial, DialTLS), so it never changes http.DefaultTransport, which belongs to
// the program icebath runs in.
func PreferIPv4(on bool) {
	ipv4.Store(on)
}

// fresh returns a transport with the settings of Go's default transport, made anew rather than cloned from http.DefaultTransport, which
// the program icebath runs in may have changed or replaced, and dialing through Dialing.
func fresh() *http.Transport {
	return &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           Dialing(&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}),
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		HTTP2:                 Lively(),
	}
}

// IPv4 reports whether connections try IPv4 addresses first.
func IPv4() bool {
	return ipv4.Load()
}

// Dialing wraps dialer to try resolved IPv4 addresses first when PreferIPv4 is enabled, falling back to the dialer's default resolution
// when no IPv4 addresses exist or for IP literals, unix sockets, and non-TCP/UDP networks.
func Dialing(dialer *net.Dialer) func(ctx context.Context, network, address string) (net.Conn, error) {
	if dialer == nil {
		dialer = &net.Dialer{}
	}
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		if !ipv4.Load() || network != "tcp" && network != "udp" {
			return dialer.DialContext(ctx, network, address)
		}
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return dialer.DialContext(ctx, network, address)
		}
		if _, err := netip.ParseAddr(host); err == nil {
			return dialer.DialContext(ctx, network, address)
		}
		resolver := dialer.Resolver
		if resolver == nil {
			resolver = net.DefaultResolver
		}
		found, err := resolver.LookupNetIP(ctx, "ip4", host)
		if err != nil || len(found) == 0 {
			return dialer.DialContext(ctx, network, address)
		}
		var first error
		for _, ip := range found {
			conn, err := dialer.DialContext(ctx, network+"4", net.JoinHostPort(ip.Unmap().String(), port))
			if err == nil {
				return conn, nil
			}
			if first == nil {
				first = err
			}
			if ctx.Err() != nil {
				break
			}
		}
		return nil, first
	}
}

// Dial connects using a default 30-second timeout and 30-second keepalive.
func Dial(ctx context.Context, network, address string) (net.Conn, error) {
	return Dialing(&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second})(ctx, network, address)
}

// DialTLS dials a connection via Dialing and completes the TLS handshake using config, defaulting ServerName to the target host when
// unset.
func DialTLS(ctx context.Context, dialer *net.Dialer, network, address string, config *tls.Config) (net.Conn, error) {
	raw, err := Dialing(dialer)(ctx, network, address)
	if err != nil {
		return nil, err
	}
	if config == nil {
		config = &tls.Config{}
	}
	if config.ServerName == "" {
		config = config.Clone()
		if host, _, err := net.SplitHostPort(address); err == nil {
			config.ServerName = host
		} else {
			config.ServerName = address
		}
	}
	conn := tls.Client(raw, config)
	if err := conn.HandshakeContext(ctx); err != nil {
		raw.Close()
		return nil, err
	}
	return conn, nil
}
