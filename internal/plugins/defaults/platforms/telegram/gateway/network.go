package gateway

import (
	"context"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"

	"github.com/lotekrelay/icebath/v2/internal/gateway/wire"
	telegramconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/telegram/config"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// Official Telegram Bot API hostname.
const apiHost = "api.telegram.org"

// DNS-over-HTTPS JSON endpoints used to resolve apiHost when local DNS fails.
var resolvers = []string{"https://dns.google/resolve", "https://cloudflare-dns.com/dns-query"}

// Cache TTLs for discovered Bot API IPv4 addresses.
const (
	lookupFor   = time.Hour
	lookupAgain = time.Minute
)

// dialer matches net.Dialer.DialContext.
type dialer = func(ctx context.Context, network, address string) (net.Conn, error)

// addresses builds the Bot API base URL and file download base URL with token substituted or appended.
func addresses(api, files, token string) (string, string) {
	api = strings.TrimRight(strings.TrimSpace(api), "/")
	mark := telegramconfig.TokenMark
	var base, beside string
	switch {
	case strings.Contains(api, "/bot"+mark):
		base = strings.ReplaceAll(api, mark, token)
		beside = strings.ReplaceAll(strings.Replace(api, "/bot"+mark, "/file/bot"+mark, 1), mark, token)
	case strings.Contains(api, mark):
		base = strings.ReplaceAll(api, mark, token)
		beside = base
	case strings.HasSuffix(api, "/bot"):
		base, beside = api+token, strings.TrimSuffix(api, "/bot")+"/file/bot"+token
	default:
		base, beside = api+"/bot"+token, api+"/file/bot"+token
	}
	files = strings.TrimRight(strings.TrimSpace(files), "/")
	switch {
	case files == "":
		return base, beside
	case strings.Contains(files, mark):
		return base, strings.ReplaceAll(files, mark, token)
	}
	return base, files + token
}

// telegrams reports whether address points to the official Telegram Bot API host.
func telegrams(address string) bool {
	parsed, err := url.Parse(address)
	return err == nil && strings.EqualFold(parsed.Hostname(), apiHost)
}

// usable filters listed to unique public IPv4 addresses, preserving order.
func usable(listed []string) []string {
	var out []string
	for _, each := range listed {
		ip, err := netip.ParseAddr(strings.TrimSpace(each))
		if err != nil {
			continue
		}
		if ip = ip.Unmap(); !ip.Is4() || ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsUnspecified() {
			continue
		}
		if text := ip.String(); !slices.Contains(out, text) {
			out = append(out, text)
		}
	}
	return out
}

// paths resolves fallback IPv4 routes for api.telegram.org via DNS-over-HTTPS and configured fallbacks,
// caching the last working IP so blocked hostnames do not stall subsequent connections.
type paths struct {
	env      httpx.Env
	listed   []string
	discover bool
	limit    time.Duration
	log      *zerolog.Logger

	asking  sync.Mutex
	mu      sync.Mutex
	found   []string
	foundAt time.Time
	sticky  string
}

// dial wraps a dialer to fall back to discovered or configured Telegram IPs when dialing apiHost fails.
// TLS still verifies the api.telegram.org certificate; non-Telegram hosts dial unchanged.
func (p *paths) dial(dial dialer) dialer {
	if dial == nil {
		dial = httpx.Dial
	}
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, split := net.SplitHostPort(address)
		if split != nil || !strings.EqualFold(host, apiHost) {
			return dial(ctx, network, address)
		}
		p.mu.Lock()
		sticky := p.sticky
		p.mu.Unlock()
		if sticky != "" {
			if conn, err := dial(ctx, network, net.JoinHostPort(sticky, port)); err == nil {
				return conn, nil
			}
			p.keep("")
		}
		conn, err := dial(ctx, network, address)
		if err == nil || ctx.Err() != nil {
			return conn, err
		}
		for _, ip := range p.candidates(ctx) {
			if ip == sticky {
				continue
			}
			if conn, again := dial(ctx, network, net.JoinHostPort(ip, port)); again == nil {
				p.keep(ip)
				p.log.Warn().Str("address", ip).Err(err).Msg("Telegram host unreachable; using fallback IP")
				return conn, nil
			}
		}
		return nil, err
	}
}

// keep saves the last working fallback IP (or clears it when empty).
func (p *paths) keep(ip string) {
	p.mu.Lock()
	p.sticky = ip
	p.mu.Unlock()
}

// candidates returns fallback IPv4 addresses from DNS-over-HTTPS (if enabled) followed by configured fallbacks.
func (p *paths) candidates(ctx context.Context) []string {
	if !p.discover {
		return p.listed
	}
	p.asking.Lock()
	defer p.asking.Unlock()
	p.mu.Lock()
	kept := lookupFor
	if len(p.found) == 0 {
		kept = lookupAgain
	}
	found, fresh := p.found, !p.foundAt.IsZero() && time.Since(p.foundAt) < kept
	p.mu.Unlock()
	if !fresh {
		found = p.lookup(ctx)
		p.mu.Lock()
		p.found, p.foundAt = found, time.Now()
		p.mu.Unlock()
	}
	return usable(slices.Concat(found, p.listed))
}

// lookup queries all configured DNS-over-HTTPS resolvers in parallel for apiHost A records.
func (p *paths) lookup(ctx context.Context) []string {
	client := httpx.Client(p.env, p.limit)
	named := make([][]string, len(resolvers))
	var group sync.WaitGroup
	for i, resolver := range resolvers {
		group.Go(func() {
			var answer struct {
				Answer []struct {
					Type int    `json:"type"`
					Data string `json:"data"`
				} `json:"Answer"`
			}
			address := resolver + "?" + url.Values{"name": {apiHost}, "type": {"A"}}.Encode()
			if err := wire.JSON(ctx, client, http.MethodGet, address, http.Header{"Accept": {"application/dns-json"}}, nil, &answer); err != nil {
				p.log.Debug().Str("service", resolver).Err(err).Msg("DNS-over-HTTPS lookup failed for Telegram")
				return
			}
			for _, record := range answer.Answer {
				// DNS record type 1 is an IPv4 A record.
				if record.Type == 1 {
					named[i] = append(named[i], record.Data)
				}
			}
		})
	}
	group.Wait()
	return usable(slices.Concat(named...))
}
