package httpx

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"
)

// Whether every connection of the process tries the IPv4 addresses of a host first, as network.force_ipv4 says, changed while it runs
var ipv4 atomic.Bool

// Makes http.DefaultTransport dial and ping its HTTP/2 connections as every connection of icebath does, once: what a library builds its
// own client from, cloning it
var defaulted sync.Once

// Has every connection the process opens from now on try the IPv4 addresses of a host first, or its addresses in the order the system
// gives them, clients made before included: for networks whose IPv6 route only times out. The first call has http.DefaultTransport dial
// as Dial does and ping its quiet HTTP/2 connections as Lively says, so it is made before anything else of the process dials
func PreferIPv4(on bool) {
	defaulted.Do(func() {
		if transport, ok := http.DefaultTransport.(*http.Transport); ok {
			transport.DialContext = Dialing(&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second})
			transport.HTTP2 = Lively()
		}
	})
	ipv4.Store(on)
}

// Whether connections try the IPv4 addresses of a host first
func IPv4() bool {
	return ipv4.Load()
}

// The dial of every connection of icebath, made of the dialer and its settings: while IPv4 is preferred, a tcp or udp connection to a host
// name takes its IPv4 addresses alone, each tried in the order the resolver gives them, and the host's addresses of every family when it
// has no IPv4 one. An address, a unix socket and every other network dial as they are. The preference is read at each dial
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

// What a connection that sets no wait of its own dials with: 30 seconds to connect, kept alive every 30 seconds
func Dial(ctx context.Context, network, address string) (net.Conn, error) {
	return Dialing(&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second})(ctx, network, address)
}

// A TLS connection dialed as every connection of icebath is, its handshake made with the config before it is handed back. The host of the
// address is the name the certificate is checked against where the config names none, as tls.Dialer has it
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
