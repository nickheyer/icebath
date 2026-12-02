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

	"github.com/nickheyer/icebath/v2/internal/gateway/wire"
	telegramconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/telegram/config"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Host of Telegram's own Bot API
const apiHost = "api.telegram.org"

// Services of DNS over HTTPS that are asked where Telegram's own Bot API answers, each answering in JSON
var resolvers = []string{"https://dns.google/resolve", "https://cloudflare-dns.com/dns-query"}

// How long the addresses the services of DNS over HTTPS named are tried before they are asked again, and how long after they named none
const (
	lookupFor   = time.Hour
	lookupAgain = time.Minute
)

// What opens a connection to an address
type dialer = func(ctx context.Context, network, address string) (net.Conn, error)

// The start of every call's address and of every file's, each with the token in it. Where the settings write TokenMark the token goes
// there; an address of the API without it gets /bot and the token at its end, the token alone where it ends in /bot already, and an
// address of the files without it gets the token at its end. Files are read from beside the calls, as Telegram's own API keeps them,
// where the settings name no address for them
func addresses(api, files, token string) (string, string) {
	api = strings.TrimRight(strs.Filled(strings.TrimSpace(api), telegramconfig.DefaultBaseURL), "/")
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

// Whether the address is one of Telegram's own Bot API
func telegrams(address string) bool {
	parsed, err := url.Parse(address)
	return err == nil && strings.EqualFold(parsed.Hostname(), apiHost)
}

// The addresses that are IPv4 addresses on the open internet, each once and in the order given, as Telegram's own Bot API has no others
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

// Ways to Telegram's own Bot API where its name can't be reached, as where the name is blocked or does not resolve: the addresses services
// of DNS over HTTPS name for it, where the settings ask them within the time they give, then those the settings list. The one that
// answered last is tried first from then on, so a blocked name is not waited for with each connection
type paths struct {
	env      httpx.Env
	listed   []string
	discover bool
	limit    time.Duration
	log      *zerolog.Logger

	// Lets one asking of the services happen at a time
	asking sync.Mutex
	mu     sync.Mutex
	// What the services named, and when they were asked
	found   []string
	foundAt time.Time
	// The address that answered last, empty while the name does
	sticky string
}

// Dials Telegram's own Bot API at its name, else at the addresses of the paths. The name still checks the certificate, so only Telegram
// answers at any of them. Any other host, a proxy among them, is dialed as it is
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
				p.log.Warn().Str("address", ip).Err(err).Msg("Telegram's name can't be reached, so the bot reaches it at another address")
				return conn, nil
			}
		}
		return nil, err
	}
}

// Keeps the address that answered, empty for the name
func (p *paths) keep(ip string) {
	p.mu.Lock()
	p.sticky = ip
	p.mu.Unlock()
}

// The addresses tried after the name: those the services of DNS over HTTPS named, asked again once an hour passed or a minute after they
// named none, then those listed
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

// Asks every service of DNS over HTTPS at once for the IPv4 addresses of Telegram's own Bot API, nothing from one that does not answer
// in time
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
				p.log.Debug().Str("service", resolver).Err(err).Msg("A service of DNS over HTTPS did not say where Telegram answers")
				return
			}
			for _, record := range answer.Answer {
				// Records of type 1 are IPv4 addresses, the others names that lead to them
				if record.Type == 1 {
					named[i] = append(named[i], record.Data)
				}
			}
		})
	}
	group.Wait()
	return usable(slices.Concat(named...))
}
