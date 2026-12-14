package web

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/net/idna"
	"golang.org/x/text/unicode/norm"

	"github.com/nickheyer/icebath/v2/internal/config"
	webconfig "github.com/nickheyer/icebath/v2/internal/web/config"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// metadataHosts lists cloud metadata hostnames blocked regardless of private-address settings.
var metadataHosts = []string{"metadata.google.internal", "metadata.goog"}

// metadataAddresses lists cloud metadata IPs (IPv4, IPv4-mapped IPv6, and IPv6) blocked regardless of private-address settings.
var metadataAddresses = func() []netip.Addr {
	var addresses []netip.Addr
	for _, ip := range []string{"169.254.169.254", "169.254.170.2", "169.254.169.253", "100.100.100.200"} {
		addresses = append(addresses, netip.MustParseAddr(ip), netip.MustParseAddr("::ffff:"+ip))
	}
	return append(addresses, netip.MustParseAddr("fd00:ec2::254"))
}()

var linkLocal = []netip.Prefix{netip.MustParsePrefix("169.254.0.0/16"), netip.MustParsePrefix("::ffff:169.254.0.0/112")}

// HTTPS hosts allowed to resolve to private or benchmark IP space.
var trustedPrivate = []string{"multimedia.nt.qq.com.cn"}

// Maximum validated IP addresses tried per connection.
const maxConnectIPs = 8

var (
	translated = netip.MustParsePrefix("::ffff:0:0:0/96")
	nat64      = netip.MustParsePrefix("64:ff9b::/96")
	// IPv6 protocol-assignment block, rejected together with its globally reachable sub-blocks.
	protocolAssignments = netip.MustParsePrefix("2001::/23")
)

// Address classes that a fake-IP range cannot cover.
var undeclarable = prefixes("0.0.0.0/32", "127.0.0.0/8", "10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "169.254.0.0/16", "100.64.0.0/10",
	"::/128", "::1/128", "fc00::/7", "fe80::/10")

// IANA special-purpose IPv6 blocks and their globally reachable sub-blocks.
var (
	special6 = prefixes("::/128", "::1/128", "64:ff9b:1::/48", "100::/64", "100:0:0:1::/64", "2001::/23", "2001:db8::/32", "2002::/16",
		"3fff::/20", "5f00::/16", "fc00::/7", "fe80::/10")
	reachable6 = prefixes("2001:1::1/128", "2001:1::2/128", "2001:3::/32", "2001:4:112::/48", "2001:20::/28", "2001:30::/28")
)

func prefixes(cidrs ...string) []netip.Prefix {
	out := make([]netip.Prefix, len(cidrs))
	for i, cidr := range cidrs {
		out[i] = netip.MustParsePrefix(cidr)
	}
	return out
}

func within(ip netip.Addr, blocks []netip.Prefix) bool {
	return slices.ContainsFunc(blocks, func(block netip.Prefix) bool { return block.Contains(ip) })
}

// reached extracts the underlying IPv4 address from IPv4-mapped, IPv4-translated, or NAT64 IPv6 wrappers.
func reached(ip netip.Addr) netip.Addr {
	ip = ip.Unmap().WithZone("")
	if ip.Is6() && (translated.Contains(ip) || nat64.Contains(ip)) {
		a := ip.As16()
		return netip.AddrFrom4([4]byte(a[12:16]))
	}
	return ip
}

// Private reports whether ip is in a non-globally-reachable block (private, loopback, link-local, documentation, or reserved).
func Private(ip netip.Addr) bool { return private(ip) }

// private reports whether ip is in a non-globally-reachable IPv4 or IPv6 block.
func private(ip netip.Addr) bool {
	ip = reached(ip)
	if ip.Is4() {
		a := ip.As4()
		switch a[0] {
		case 0, 10, 127:
			return true
		case 169:
			return a[1] == 254
		case 172:
			return a[1]&0xf0 == 16
		case 192:
			return a[1] == 168 || a[1] == 0 && (a[2] == 2 || a[2] == 0 && a[3] != 9 && a[3] != 10) || a[1] == 88 && a[2] == 99 && a[3] == 2
		case 198:
			return a[1]&0xfe == 18 || a[1] == 51 && a[2] == 100
		case 203:
			return a[1] == 0 && a[2] == 113
		}
		return a[0] >= 240
	}
	return within(ip, special6) && !within(ip, reachable6)
}

// reserved reports whether ip is in reserved address space (IPv4 240.0.0.0/4 or non-routable IPv6).
func reserved(ip netip.Addr) bool {
	ip = ip.Unmap()
	if ip.Is4() {
		return ip.As4()[0] >= 240
	}
	a := ip.As16()
	return !(a[0]&0xe0 == 0x20 || a[0]&0xfe == 0xfc || a[0] == 0xfe && a[1]&0x80 != 0 || a[0] == 0xff)
}

// shared reports whether ip is in carrier-grade NAT space (100.64.0.0/10).
func shared(ip netip.Addr) bool {
	ip = reached(ip)
	if !ip.Is4() {
		return false
	}
	a := ip.As4()
	return a[0] == 100 && a[1]&0xc0 == 64
}

// metadata reports whether ip is a cloud metadata or link-local address.
func metadata(ip netip.Addr) bool {
	ip = reached(ip)
	return slices.Contains(metadataAddresses, ip) || within(ip, linkLocal)
}

// blockedIP reports whether ip is non-globally-reachable.
func blockedIP(ip netip.Addr) bool {
	ip = reached(ip)
	return private(ip) || reserved(ip) || shared(ip) || ip.IsMulticast() || protocolAssignments.Contains(ip)
}

// fakeRanges parses configured fake-IP proxy ranges, ignoring entries that overlap reserved or private blocks.
func fakeRanges(cfg *config.Config) []netip.Prefix {
	var ranges []netip.Prefix
	for _, entry := range cfg.GetStringSlice(webconfig.FakeIPRanges) {
		text := strings.TrimSpace(entry)
		prefix, err := netip.ParsePrefix(text)
		if err != nil {
			addr, err := netip.ParseAddr(text)
			if err != nil {
				continue
			}
			prefix = netip.PrefixFrom(addr, addr.BitLen())
		}
		prefix = prefix.Masked()
		if !slices.ContainsFunc(undeclarable, func(block netip.Prefix) bool {
			return block.Addr().Is4() == prefix.Addr().Is4() && prefix.Overlaps(block)
		}) {
			ranges = append(ranges, prefix)
		}
	}
	return ranges
}

// refusal returns the block reason for ip, or empty if allowed.
func refusal(cfg *config.Config, ip netip.Addr, allowPrivate bool) string {
	if metadata(ip) {
		return "cloud metadata address"
	}
	if !allowPrivate && blockedIP(ip) && !within(reached(ip), fakeRanges(cfg)) {
		return "private/internal address"
	}
	return ""
}

// trusted reports whether hostname over scheme is explicitly permitted to resolve to private IPs.
func trusted(hostname, scheme string) bool {
	return scheme == "https" && slices.Contains(trustedPrivate, hostname)
}

// lookup resolves hostname to unmapped IP addresses.
func lookup(ctx context.Context, hostname string) ([]netip.Addr, error) {
	addresses, err := net.DefaultResolver.LookupIPAddr(ctx, hostname)
	if err != nil {
		return nil, err
	}
	var out []netip.Addr
	for _, address := range addresses {
		if ip, ok := netip.AddrFromSlice(address.IP); ok {
			out = append(out, ip.Unmap().WithZone(""))
		}
	}
	return out, nil
}

func httpScheme(scheme string) bool {
	return scheme == "http" || scheme == "https"
}

// parts stores undecoded RFC 3986 URL components with a lowercase scheme.
type parts struct {
	scheme, authority, path, query, fragment string
}

var errHost = errors.New("invalid host")

// split parses URL components after stripping leading whitespace/control characters and embedded tabs or newlines.
func split(ref string) (parts, error) {
	ref = strings.Map(func(r rune) rune {
		if r == '\t' || r == '\r' || r == '\n' {
			return -1
		}
		return r
	}, strings.TrimLeftFunc(ref, func(r rune) bool { return r <= ' ' }))
	var p parts
	ref, p.fragment, _ = strings.Cut(ref, "#")
	ref, p.query, _ = strings.Cut(ref, "?")
	if i := schemeEnd(ref); i > 0 {
		p.scheme, ref = strings.ToLower(ref[:i]), ref[i+1:]
	}
	if rest, ok := strings.CutPrefix(ref, "//"); ok {
		end := strings.IndexByte(rest, '/')
		if end < 0 {
			end = len(rest)
		}
		p.authority, ref = rest[:end], rest[end:]
	}
	p.path = ref
	if _, _, err := hostPort(p.authority); err != nil {
		return parts{}, err
	}
	if err := normalized(p.authority); err != nil {
		return parts{}, err
	}
	return p, nil
}

// schemeEnd returns the index of the colon terminating a leading scheme, or -1 if absent.
func schemeEnd(s string) int {
	for i := range len(s) {
		switch c := s[i]; {
		case 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z':
		case '0' <= c && c <= '9' || c == '+' || c == '-' || c == '.':
			if i == 0 {
				return -1
			}
		case c == ':' && i > 0:
			return i
		default:
			return -1
		}
	}
	return -1
}

// normalized rejects non-ASCII authorities that introduce URL delimiters under NFKC normalization.
func normalized(authority string) error {
	if !slices.ContainsFunc([]byte(authority), func(c byte) bool { return c >= utf8.RuneSelf }) {
		return nil
	}
	stripped := strings.Map(func(r rune) rune {
		if strings.ContainsRune("@:#?", r) {
			return -1
		}
		return r
	}, authority)
	if folded := norm.NFKC.String(stripped); folded != stripped && strings.ContainsAny(folded, "/?#@:") {
		return fmt.Errorf("%w: %q gains URL delimiters under NFKC normalization", errHost, authority)
	}
	return nil
}

// hostPort extracts the host (without userinfo or IPv6 brackets) and port from an authority.
func hostPort(authority string) (string, string, error) {
	info := authority[strings.LastIndexByte(authority, '@')+1:]
	if !strings.HasPrefix(info, "[") {
		if strings.ContainsAny(info, "[]") {
			return "", "", fmt.Errorf("%w: unbalanced or misplaced brackets in %q", errHost, info)
		}
		host, port, _ := strings.Cut(info, ":")
		return host, port, nil
	}
	end := strings.IndexByte(info, ']')
	if end < 0 {
		return "", "", fmt.Errorf("%w: unbalanced or misplaced brackets in %q", errHost, info)
	}
	host, rest := info[1:end], info[end+1:]
	port := ""
	if rest != "" {
		if rest[0] != ':' {
			return "", "", fmt.Errorf("%w: text after the closing bracket in %q", errHost, info)
		}
		port = rest[1:]
	}
	if host != "" && (host[0] == 'v' || host[0] == 'V') {
		dot := strings.IndexByte(host, '.')
		if dot < 2 || dot == len(host)-1 || strings.IndexFunc(host[1:dot], func(r rune) bool { return !strings.ContainsRune("0123456789abcdefABCDEF", r) }) >= 0 {
			return "", "", fmt.Errorf("%w: %q is not a valid IPvFuture literal", errHost, host)
		}
		return host, port, nil
	}
	addr, err := netip.ParseAddr(host)
	if _, zone, _ := strings.Cut(host, "%"); err != nil || strings.Contains(zone, "%") {
		return "", "", fmt.Errorf("%w: %q is not an IPv6 address", errHost, host)
	}
	if addr.Is4() {
		return "", "", fmt.Errorf("%w: IPv4 address %q in brackets", errHost, host)
	}
	return host, port, nil
}

func (p parts) hostname() string {
	host, _, _ := hostPort(p.authority)
	if h, zone, ok := strings.Cut(host, "%"); ok {
		return strings.ToLower(h) + "%" + zone
	}
	return strings.ToLower(host)
}

// badPort reports whether the authority contains an invalid or out-of-range port.
func (p parts) badPort() bool {
	_, port, err := hostPort(p.authority)
	if err != nil {
		return true
	}
	if port == "" {
		return false
	}
	n := 0
	for i := range len(port) {
		if port[i] < '0' || port[i] > '9' {
			return true
		}
		if n <= 65535 {
			n = n*10 + int(port[i]-'0')
		}
	}
	return n > 65535
}

const edges = " \t\n\r\x0b\x0c"

// Replacer for Unicode dot variants that IDNA maps to ASCII periods.
var dots = strings.NewReplacer("。", ".", "．", ".", "｡", ".")

// hostOf returns the lowercase ASCII hostname for raw without trailing dots.
func hostOf(raw string) (string, error) {
	p, err := split(strings.Trim(raw, edges))
	if err != nil {
		return "", err
	}
	host := p.hostname()
	if ascii, err := idna.Lookup.ToASCII(host); err == nil {
		host = ascii
	} else if ascii, err := idna.Punycode.ToASCII(host); err == nil && ascii != "" {
		host = ascii
	} else {
		host = dots.Replace(host)
	}
	return bare(host), nil
}

func bare(host string) string {
	return strings.TrimRight(strings.ToLower(strings.TrimSpace(host)), ".")
}

// ambiguity returns why another parser could interpret a different host or port from an HTTP URL, or empty if unambiguous.
func ambiguity(raw string, floor bool) (string, error) {
	raw = strings.Trim(raw, edges)
	p, err := split(raw)
	if err != nil {
		return "", err
	}
	switch {
	case !httpScheme(p.scheme):
		return "", nil
	case strings.ContainsFunc(raw, func(r rune) bool { return r < 0x20 || r == 0x7f }):
		return "control character in URL", nil
	case p.authority == "":
		return "authority not introduced by //", nil
	case strings.Contains(p.authority, `\`):
		return "backslash in authority", nil
	case floor:
		return "", nil
	case strings.Contains(p.authority, "@"):
		return "userinfo in authority", nil
	case strings.Contains(p.authority, "%"):
		return "percent-encoding in host", nil
	case strings.ContainsFunc(p.authority, unicode.IsSpace):
		return "whitespace in host", nil
	case p.badPort():
		return "invalid port", nil
	}
	return "", nil
}

// literal parses an IP address literal, stripping optional brackets and zone. A lowercase host written in another IPv4 notation that
// inet_aton and URL parsers accept, such as 2852039166 or 0x7f.1, is the address those parsers dial.
func literal(hostname string) (netip.Addr, bool) {
	ip, err := netip.ParseAddr(strings.TrimSuffix(strings.TrimPrefix(hostname, "["), "]"))
	if err == nil {
		return ip.WithZone(""), true
	}
	if numericHost.MatchString(hostname) {
		return lenientIPv4(hostname)
	}
	return netip.Addr{}, false
}

// SafeURL reports whether raw is an unambiguous public HTTP(S) URL permitted by config.
func SafeURL(cfg *config.Config, raw string) bool {
	return SafeFor(cfg, raw, cfg.GetBool(webconfig.PrivateURLs))
}

// SafeFor checks raw like SafeURL using the caller's private flag. A name that does not resolve passes only when a proxy is configured,
// since the proxy may resolve names this host cannot.
func SafeFor(cfg *config.Config, raw string, private bool) bool {
	return permitted(cfg, raw, private, httpx.Proxied(cfg.Getenv))
}

// SafeDirect reports whether raw is an unambiguous HTTP(S) URL permitted by config for a client from Direct. A name that does not
// resolve passes, because Direct resolves it again when it connects and refuses it there, so a name cannot answer public for this
// check and private for the socket.
func SafeDirect(cfg *config.Config, raw string) bool {
	return permitted(cfg, raw, cfg.GetBool(webconfig.PrivateURLs), true)
}

// SafeRemote checks raw like SafeFor for a separate browser or proxy process that resolves hostnames on its own side, rejecting private
// literals and names that resolve locally to private or internal addresses while letting locally unresolved names pass.
func SafeRemote(cfg *config.Config, raw string, private bool) bool {
	return permitted(cfg, raw, private, true)
}

// permitted reports whether raw is an unambiguous public HTTP(S) URL, allowing private addresses when private is set, and reports
// unresolved for a name that does not resolve.
func permitted(cfg *config.Config, raw string, private, unresolved bool) bool {
	p, err := split(raw)
	if err != nil || !httpScheme(p.scheme) {
		return false
	}
	if reason, err := ambiguity(raw, false); err != nil || reason != "" {
		return false
	}
	hostname, err := hostOf(raw)
	if err != nil || hostname == "" || slices.Contains(metadataHosts, hostname) {
		return false
	}
	allow := private || trusted(hostname, p.scheme)
	addresses := []netip.Addr{}
	if ip, ok := literal(hostname); ok {
		addresses = append(addresses, ip)
	} else {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		resolved, err := lookup(ctx, hostname)
		if err != nil {
			return unresolved
		}
		addresses = resolved
	}
	return !slices.ContainsFunc(addresses, func(ip netip.Addr) bool { return refusal(cfg, ip, allow) != "" })
}

// BlockedPrivate is the refusal message for private or internal URLs.
const BlockedPrivate = "Blocked: URL targets a private or internal network address"

// BlockedError indicates a connection blocked due to private or internal address policy.
type BlockedError struct {
	Message string
}

func (e *BlockedError) Error() string { return e.Message }

// connectIPs resolves and validates target IPs at connect time to prevent DNS rebinding.
func connectIPs(ctx context.Context, cfg *config.Config, host, scheme string) ([]string, error) {
	return vetted(ctx, cfg, host, scheme, false)
}

// vetted resolves host and returns its addresses after judging each one, refusing metadata names and addresses always and private ones
// unless private URLs are allowed. For a target a proxy carries, a name that does not resolve here passes with no addresses, since the
// proxy resolves it.
func vetted(ctx context.Context, cfg *config.Config, host, scheme string, proxied bool) ([]string, error) {
	hostname := bare(host)
	switch {
	case hostname == "":
		return nil, &BlockedError{"Blocked request with empty hostname"}
	case slices.Contains(metadataHosts, hostname):
		return nil, &BlockedError{"Blocked request to internal hostname: " + hostname}
	}
	allow := cfg.GetBool(webconfig.PrivateURLs) || trusted(hostname, scheme)
	var addresses []netip.Addr
	if ip, ok := literal(hostname); ok {
		addresses = []netip.Addr{ip}
	} else {
		resolved, err := lookup(ctx, hostname)
		switch {
		case err != nil && proxied:
			return nil, nil
		case err != nil:
			return nil, &BlockedError{"Blocked request because DNS resolution failed for: " + hostname}
		}
		addresses = resolved
	}
	var safe []string
	for _, ip := range addresses {
		if reason := refusal(cfg, ip, allow); reason != "" {
			return nil, &BlockedError{fmt.Sprintf("Blocked request to %s during connect: %s -> %s", reason, hostname, ip)}
		}
		if text := ip.String(); !slices.Contains(safe, text) && len(safe) < maxConnectIPs {
			safe = append(safe, text)
		}
	}
	if len(safe) == 0 && !proxied {
		return nil, &BlockedError{"Blocked request: DNS did not return any results for: " + hostname}
	}
	return safe, nil
}

func checkRequestURL(target *url.URL) (string, string, error) {
	if target == nil {
		return "", "", &BlockedError{"Blocked request with empty URL"}
	}
	scheme := strings.ToLower(target.Scheme)
	if !httpScheme(scheme) {
		return "", "", &BlockedError{"Blocked request with non-HTTP(S) scheme: " + target.Scheme}
	}
	raw := target.String()
	if reason, err := ambiguity(raw, true); err != nil {
		return "", "", &BlockedError{"Blocked request: " + err.Error()}
	} else if reason != "" {
		return "", "", &BlockedError{"Blocked request: " + reason}
	}
	hostname, err := hostOf(raw)
	if err != nil {
		return "", "", &BlockedError{"Blocked request: " + err.Error()}
	}
	return hostname, scheme, nil
}

// proxiedTarget judges the target of a request a proxy carries. The proxy resolves and dials that target, so the connect-time check
// never sees it.
func proxiedTarget(ctx context.Context, cfg *config.Config, target *url.URL) error {
	hostname, scheme, err := checkRequestURL(target)
	if err != nil {
		return err
	}
	_, err = vetted(ctx, cfg, hostname, scheme, true)
	return err
}

// directTarget judges a request sent without a proxy (such as a NO_PROXY match) before transport.DialContext runs, so an address
// exempted for proxy traffic cannot be reached directly.
func directTarget(ctx context.Context, cfg *config.Config, target *url.URL) error {
	hostname, scheme, err := checkRequestURL(target)
	if err != nil {
		return err
	}
	_, err = vetted(ctx, cfg, hostname, scheme, false)
	return err
}

// Client returns an HTTP client enforcing SafeURL checks at connect time and across redirects. A configured proxy carries a request only
// after its target passes the same checks, and the proxy address itself is exempt from them.
func Client(cfg *config.Config, timeout time.Duration, follow bool) *http.Client {
	return shielded(cfg, timeout, follow, httpx.Proxy(cfg.Getenv))
}

// Direct returns an HTTP client like Client that never uses a proxy, so every target is resolved and judged here when it connects.
// Callers keep the client for reuse, since each call builds a new transport.
func Direct(cfg *config.Config, timeout time.Duration, follow bool) *http.Client {
	return shielded(cfg, timeout, follow, nil)
}

// shielded builds a client enforcing SafeURL checks at connect time and across redirects, sending requests through proxy when it is
// set and picks a proxy for the request.
func shielded(cfg *config.Config, timeout time.Duration, follow bool, proxy func(*http.Request) (*url.URL, error)) *http.Client {
	dial := httpx.Dialing(&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second})
	var mu sync.Mutex
	proxies := map[string]string{}
	transport := &http.Transport{
		TLSHandshakeTimeout: 15 * time.Second,
		ForceAttemptHTTP2:   true,
		TLSClientConfig:     &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: httpx.Roots(cfg.Getenv)},
		IdleConnTimeout:     90 * time.Second,
		HTTP2:               httpx.Lively(),
	}
	if proxy != nil {
		transport.Proxy = func(req *http.Request) (*url.URL, error) {
			via, err := proxy(req)
			if err != nil {
				return nil, err
			}
			if via == nil {
				if err := directTarget(req.Context(), cfg, req.URL); err != nil {
					return nil, err
				}
				return nil, nil
			}
			if err := proxiedTarget(req.Context(), cfg, req.URL); err != nil {
				return nil, err
			}
			mu.Lock()
			proxies[proxyAddress(via)] = strings.ToLower(via.Scheme)
			mu.Unlock()
			return via, nil
		}
	}
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		mu.Lock()
		proxyScheme := proxies[strings.ToLower(address)]
		mu.Unlock()
		if proxyScheme != "" {
			conn, err := dial(ctx, network, address)
			if err != nil {
				return nil, err
			}
			if proxyScheme == "http" && !cfg.GetBool(webconfig.PrivateURLs) {
				return &proxyOnlyConn{Conn: conn}, nil
			}
			return conn, nil
		}
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, err
		}
		scheme := "http"
		if port == "443" {
			scheme = "https"
		}
		ips, err := connectIPs(ctx, cfg, host, scheme)
		if err != nil {
			return nil, err
		}
		// Dial validated IPs directly, filtering to IPv4 when IPv4 preference is enabled.
		if httpx.IPv4() {
			four := slices.DeleteFunc(slices.Clone(ips), func(ip string) bool { return strings.Contains(ip, ":") })
			if len(four) > 0 {
				ips = four
			}
		}
		var last error
		for _, ip := range ips {
			conn, err := dial(ctx, network, net.JoinHostPort(ip, port))
			if err == nil {
				return conn, nil
			}
			last = err
		}
		return nil, last
	}
	return &http.Client{Transport: transport, Timeout: timeout, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if !follow {
			return http.ErrUseLastResponse
		}
		// Validate the raw redirect target before Redirected strips userinfo, and run Redirected first to enforce hop limits.
		target := req.URL.String()
		if err := Redirected(req, via); err != nil {
			return err
		}
		if !SafeURL(cfg, target) {
			return &BlockedError{"Blocked redirect to private/internal address: " + shownURL(req.URL)}
		}
		return nil
	}}
}

// proxyAddress formats the proxy host:port string as dialed by http.Transport (lowercase IDNA host with default scheme port).
func proxyAddress(via *url.URL) string {
	host, port := via.Hostname(), via.Port()
	if port == "" {
		switch via.Scheme {
		case "http":
			port = "80"
		case "https":
			port = "443"
		case "socks5", "socks5h":
			port = "1080"
		}
	}
	if strings.IndexFunc(host, func(r rune) bool { return r >= utf8.RuneSelf }) >= 0 {
		if ascii, err := idna.Lookup.ToASCII(host); err == nil {
			host = ascii
		}
	}
	return strings.ToLower(net.JoinHostPort(host, port))
}

// proxyOnlyConn ensures an HTTP-proxy socket exempted from connectIPs carries only proxy requests (CONNECT or absolute HTTP(S) URI).
type proxyOnlyConn struct {
	net.Conn
	mu      sync.Mutex
	checked bool
	buf     []byte
}

func (c *proxyOnlyConn) Write(p []byte) (int, error) {
	c.mu.Lock()
	if c.checked {
		c.mu.Unlock()
		return c.Conn.Write(p)
	}
	c.buf = append(c.buf, p...)
	verdict := proxyWireVerdict(c.buf)
	if verdict == 0 {
		c.mu.Unlock()
		return len(p), nil
	}
	if verdict < 0 {
		c.buf = nil
		c.mu.Unlock()
		_ = c.Conn.Close()
		return 0, &BlockedError{BlockedPrivate}
	}
	pending := c.buf
	c.buf = nil
	c.checked = true
	c.mu.Unlock()
	for len(pending) > 0 {
		n, err := c.Conn.Write(pending)
		if err != nil {
			return 0, err
		}
		pending = pending[n:]
	}
	return len(p), nil
}

func proxyWireVerdict(buf []byte) int {
	sp := -1
	limit := min(len(buf), 32)
	for i := range limit {
		b := buf[i]
		if b == ' ' {
			if i == 0 {
				return -1
			}
			sp = i
			break
		}
		if b <= 0x20 || b >= 0x7f {
			return -1
		}
	}
	if sp < 0 {
		if len(buf) >= 32 {
			return -1
		}
		return 0
	}
	method := string(buf[:sp])
	rest := buf[sp+1:]
	if strings.EqualFold(method, "CONNECT") {
		if len(rest) == 0 {
			return 0
		}
		if rest[0] <= ' ' || rest[0] == '/' || rest[0] == '*' {
			return -1
		}
		return 1
	}
	for _, prefix := range []string{"http://", "https://"} {
		if len(rest) >= len(prefix) {
			if strings.EqualFold(string(rest[:len(prefix)]), prefix) {
				return 1
			}
			continue
		}
		if strings.EqualFold(string(rest), prefix[:len(rest)]) {
			return 0
		}
	}
	return -1
}

// errBodyElsewhere aborts cross-origin redirects that would resend a request body.
var errBodyElsewhere = errors.New("Cross-origin redirect blocked to avoid resending the request body.")

// Redirected applies httpx.Redirect and converts http.ErrUseLastResponse to errBodyElsewhere.
func Redirected(next *http.Request, via []*http.Request) error {
	if err := httpx.Redirect(next, via); !errors.Is(err, http.ErrUseLastResponse) {
		return err
	}
	return errBodyElsewhere
}

// shownURL strips userinfo, query, and fragment so blocked URLs never leak credentials.
func shownURL(u *url.URL) string {
	shown := *u
	shown.User, shown.RawQuery, shown.ForceQuery, shown.Fragment, shown.RawFragment = nil, "", false, "", ""
	return shown.String()
}

// NormalizeURL returns raw with an IDNA-ASCII host and percent-encoded non-ASCII path, query, and fragment.
func NormalizeURL(raw string) string {
	raw = schemeSpace.ReplaceAllString(strings.TrimSpace(raw), "$1")
	if raw == "" {
		return raw
	}
	scheme, netloc, path, query, fragment := cut(raw)
	if !httpScheme(strings.ToLower(scheme)) {
		return raw
	}
	if host := netlocHost(netloc); host != "" {
		original := host
		if i := strings.Index(strings.ToLower(netloc), host); i >= 0 {
			original = netloc[i : i+len(host)]
		}
		if ascii, err := idna.Lookup.ToASCII(original); err == nil && ascii != original {
			netloc = strings.Replace(netloc, original, ascii, 1)
		}
	}
	const safe = "/%:@!$&'()*+,;="
	out := scheme + "://" + netloc + quote(path, safe)
	if query != "" || strings.Contains(raw, "?") {
		out += "?" + quote(query, safe+"?")
	}
	if fragment != "" || strings.Contains(raw, "#") {
		out += "#" + quote(fragment, safe+"?")
	}
	return out
}

var schemeSpace = regexp.MustCompile(`^([A-Za-z][A-Za-z0-9+.\-]*://)\s+`)

var schemeChars = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.\-]*$`)

// cut splits raw into scheme, authority, path, query, and fragment while preserving scheme case.
func cut(raw string) (scheme, netloc, path, query, fragment string) {
	rest := raw
	if i := strings.Index(rest, ":"); i > 0 && schemeChars.MatchString(rest[:i]) {
		scheme, rest = rest[:i], rest[i+1:]
	}
	if after, ok := strings.CutPrefix(rest, "//"); ok {
		end := strings.IndexAny(after, "/?#")
		if end < 0 {
			end = len(after)
		}
		netloc, rest = after[:end], after[end:]
	}
	rest, fragment, _ = strings.Cut(rest, "#")
	path, query, _ = strings.Cut(rest, "?")
	return scheme, netloc, path, query, fragment
}

// netlocHost returns the lowercase host from netloc without userinfo, port, or IPv6 brackets.
func netlocHost(netloc string) string {
	host := netloc[strings.LastIndex(netloc, "@")+1:]
	if strings.HasPrefix(host, "[") {
		if end := strings.Index(host, "]"); end >= 0 {
			return strings.ToLower(host[1:end])
		}
		return strings.ToLower(host[1:])
	}
	if i := strings.LastIndex(host, ":"); i >= 0 {
		host = host[:i]
	}
	return strings.ToLower(host)
}

// quote percent-encodes bytes outside the unreserved and safe sets.
func quote(s, safe string) string {
	var b strings.Builder
	for i := range len(s) {
		switch c := s[i]; {
		case 'A' <= c && c <= 'Z', 'a' <= c && c <= 'z', '0' <= c && c <= '9', strings.IndexByte("_.-~", c) >= 0, strings.IndexByte(safe, c) >= 0:
			b.WriteByte(c)
		default:
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}
