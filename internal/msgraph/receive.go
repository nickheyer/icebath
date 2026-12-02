package msgraph

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	msgraphconfig "github.com/nickheyer/icebath/v2/internal/msgraph/config"
	serverconfig "github.com/nickheyer/icebath/v2/internal/server/config"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	graph "github.com/nickheyer/icebath/v2/pkg/msgraph"
)

// How long the signing keys of Microsoft are used before they are fetched again; Microsoft turns them over daily
const keysFresh = 12 * time.Hour

// Longest the receiver waits for the signing keys of Microsoft, so a batch is still answered within Graph's three seconds
const keysWait = 2 * time.Second

// Longest the news of a subscription is acted on after the answer
const lifecycleLimit = 2 * time.Minute

// What the receiver knows of a profile's subscriptions and the notifications it took
type book struct {
	state    *State
	receipts map[string]time.Time
}

func (b book) Subscription(id string) (string, string, bool) {
	s := b.state.Subscriptions[id]
	if s == nil {
		return "", "", false
	}
	return s.Secret, s.Resource, true
}

func (b book) Taken(key string) bool {
	_, ok := b.receipts[key]
	return ok
}

// Whether the server takes requests from other computers itself, rather than from this one or a proxy on it
func exposed(cfg *config.Config) bool {
	host, _, err := net.SplitHostPort(strings.TrimSpace(cfg.GetString(serverconfig.Address)))
	if err != nil {
		return true
	}
	switch strings.ToLower(host) {
	case "localhost", "ip6-localhost", "ip6-loopback":
		return false
	}
	ip := net.ParseIP(host)
	return ip == nil || !ip.IsLoopback()
}

// The networks the settings take notifications from, and the entries that name none
func Sources(cfg *config.Config) ([]netip.Prefix, []string) {
	var out []netip.Prefix
	var wrong []string
	for _, entry := range cfg.GetStringSlice(msgraphconfig.AllowedSources) {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		if prefix, err := netip.ParsePrefix(entry); err == nil {
			out = append(out, prefix.Masked())
			continue
		}
		if addr, err := netip.ParseAddr(entry); err == nil {
			out = append(out, netip.PrefixFrom(addr, addr.BitLen()))
			continue
		}
		wrong = append(wrong, entry)
	}
	return out, wrong
}

// Why notifications of the profile are refused whoever sends them, as alpha refused to listen: the server answers other computers and
// no source is allowed; empty when they are taken
func (g *Graph) Closed(cfg *config.Config) string {
	if sources, _ := Sources(cfg); len(sources) == 0 && exposed(cfg) {
		return "The server answers other computers itself and Allowed sources under Microsoft Graph names none, so notifications are " +
			"refused. Name the networks Microsoft posts from there, or have the server answer this computer alone behind a tunnel or a " +
			"proxy that adds HTTPS."
	}
	return ""
}

// Whether the request comes from a source the profile takes notifications from
func (g *Graph) allowed(cfg *config.Config, r *http.Request) bool {
	sources, _ := Sources(cfg)
	if len(sources) == 0 {
		return !exposed(cfg)
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	addr = addr.Unmap().WithZone("")
	return slices.ContainsFunc(sources, func(prefix netip.Prefix) bool { return prefix.Contains(addr) })
}

// How the receiver stands for the profile, as its health route answers: whether it takes notifications and what it took since the
// process started
func (g *Graph) Health(cfg *config.Config, r *http.Request) (int, map[string]any) {
	if !g.allowed(cfg, r) {
		return http.StatusForbidden, nil
	}
	counts := g.Counted()[cfg.Profile()]
	return http.StatusOK, map[string]any{"status": "ok", "accepted": counts.Accepted, "duplicates": counts.Duplicates,
		"subscriptions": len(g.Kept(cfg, ""))}
}

// The signing keys of Microsoft's identity platform, those fetched in the last hours, else fetched now within two seconds; those fetched
// before when Microsoft does not answer now
func (g *Graph) signingKeys(ctx context.Context, cfg *config.Config) (graph.Keys, error) {
	g.mu.Lock()
	keys, at := g.keys, g.keysAt
	g.mu.Unlock()
	if keys != nil && time.Since(at) < keysFresh {
		return keys, nil
	}
	fetched, err := fetchKeys(ctx, cfg)
	if err != nil {
		if keys != nil {
			return keys, nil
		}
		return nil, err
	}
	g.mu.Lock()
	g.keys, g.keysAt = fetched, time.Now()
	g.mu.Unlock()
	return fetched, nil
}

// The signing keys Microsoft publishes now, asked for within two seconds
func fetchKeys(ctx context.Context, cfg *config.Config) (graph.Keys, error) {
	ctx, cancel := context.WithTimeout(ctx, keysWait)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, graph.KeysAddress, nil)
	if err != nil {
		return nil, err
	}
	answer, err := httpx.Client(cfg.Getenv, keysWait).Do(request)
	if err != nil {
		return nil, err
	}
	defer answer.Body.Close()
	data, err := io.ReadAll(io.LimitReader(answer.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	return graph.ParseKeys(data)
}

// The changes whose resource data can be read, decrypted: those of a batch whose validation tokens all prove Microsoft sent it, each
// decrypted with the certificate it names; how many could not be
func (g *Graph) open(ctx context.Context, cfg *config.Config, state *State, received graph.Received) ([]graph.Notification, int) {
	var plain, rich []graph.Notification
	for _, n := range received.Changes {
		if n.Encrypted != nil {
			rich = append(rich, n)
		} else {
			plain = append(plain, n)
		}
	}
	if len(rich) == 0 {
		return plain, 0
	}
	proven := len(received.Tokens) > 0
	if proven {
		keys, err := g.signingKeys(ctx, cfg)
		creds, _ := g.Credentials(cfg)
		var tenants []string
		for _, n := range rich {
			tenants = append(tenants, n.Tenant)
		}
		for _, token := range received.Tokens {
			if err != nil {
				proven = false
				log.Warn().Err(err).Str("profile", cfg.Profile()).
					Msg("The signing keys of Microsoft could not be read, so rich Graph notifications are left aside")
				break
			}
			if _, err := graph.CheckToken(token, keys, []string{creds.Client}, tenants, time.Now()); err != nil {
				proven = false
				log.Warn().Err(err).Str("profile", cfg.Profile()).
					Msg("A validation token of a Graph batch failed its check, so the resource data of the batch is left aside")
				break
			}
		}
	}
	if !proven {
		return plain, len(rich)
	}
	certificates := map[string]graph.Certificate{}
	for _, cert := range state.Certificates {
		certificates[cert.ID] = cert
	}
	failed := 0
	for _, n := range rich {
		cert, ok := certificates[n.Encrypted.Certificate]
		if !ok {
			failed++
			continue
		}
		key, err := cert.Private()
		if err == nil {
			n.Decrypted, err = graph.Decrypt(*n.Encrypted, key)
		}
		if err != nil {
			failed++
			log.Warn().Err(err).Str("profile", cfg.Profile()).Str("subscription", n.Subscription).
				Msg("The resource data of a Graph notification was left aside")
			continue
		}
		plain = append(plain, n)
	}
	return plain, failed
}

// Hands the notifications to the features their subscriptions are for, each feature's at once: the news of removed subscriptions and of
// missed notifications among them. A feature that failed to take its own fails the batch, which Graph posts again
func (g *Graph) hand(ctx context.Context, cfg *config.Config, state *State, notifications []graph.Notification) error {
	byOwner := map[string][]graph.Notification{}
	var owners []string
	for _, n := range notifications {
		if n.Lifecycle == graph.Reauthorize {
			continue
		}
		s := state.Subscriptions[n.Subscription]
		if s == nil {
			continue
		}
		if _, ok := byOwner[s.Owner]; !ok {
			owners = append(owners, s.Owner)
		}
		byOwner[s.Owner] = append(byOwner[s.Owner], n)
	}
	for _, owner := range owners {
		taker, _, ok := g.taker(cfg, owner)
		if !ok || taker == nil {
			continue
		}
		if err := taker.Take(ctx, cfg, owner, byOwner[owner]); err != nil {
			return err
		}
	}
	return nil
}

// Answers what Graph made of the profile's address: its check of the address with the token, else a batch of notifications, each checked
// against the secret of its subscription and taken once, its resource data decrypted, and handed to the feature its subscription is for.
// News of the subscriptions is acted on after the answer: one to be signed in again is renewed, one removed made again, and missed
// notifications noted
func (g *Graph) Serve(w http.ResponseWriter, r *http.Request, cfg *config.Config) {
	if !g.allowed(cfg, r) {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	state, err := load(cfg)
	if err != nil {
		log.Warn().Err(err).Str("profile", cfg.Profile()).Msg("The subscriptions of Microsoft Graph could not be read for a notification")
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	taken, err := receipts(cfg)
	if err != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	received := graph.Receive(graph.Request{Method: r.Method, Query: r.URL.Query(), Body: r.Body,
		Limit: int64(cfg.GetInt(msgraphconfig.MaxBody))}, book{state: state, receipts: taken})
	if received.Validation {
		w.Header().Set("Content-Type", received.Type)
		w.WriteHeader(received.Status)
		io.WriteString(w, received.Body)
		return
	}
	if received.Taken() == 0 {
		g.count(cfg.Profile(), received, 0)
		w.WriteHeader(received.Status)
		return
	}
	changes, undecrypted := g.open(r.Context(), cfg, state, received)
	if err := g.hand(r.Context(), cfg, state, slices.Concat(changes, received.Lifecycle)); err != nil {
		log.Warn().Err(err).Str("profile", cfg.Profile()).Msg("A batch of Graph notifications was not taken, so Microsoft posts it again")
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	var keys []string
	for _, n := range slices.Concat(received.Changes, received.Lifecycle) {
		keys = append(keys, graph.ReceiptKey(n))
	}
	if err := remember(context.WithoutCancel(r.Context()), cfg, keys); err != nil {
		log.Warn().Err(err).Str("profile", cfg.Profile()).Msg("The Graph notifications taken could not be remembered")
	}
	g.noticed(cfg, received)
	g.count(cfg.Profile(), received, undecrypted)
	if len(received.Lifecycle) > 0 {
		news := received.Lifecycle
		go g.lifecycle(cfg, news)
	}
	w.WriteHeader(received.Status)
}

// Notes on each subscription when it last brought something
func (g *Graph) noticed(cfg *config.Config, received graph.Received) {
	now := time.Now().UTC()
	update(context.Background(), cfg, func(state *State) error {
		for _, n := range slices.Concat(received.Changes, received.Lifecycle) {
			if s := state.Subscriptions[n.Subscription]; s != nil {
				s.LastNotice = now
				if n.Lifecycle == graph.Missed {
					s.MissedAt = now
				}
			}
		}
		return nil
	})
}

// Acts on the news of the subscriptions: one to be signed in again is renewed, one removed is marked so and made again
func (g *Graph) lifecycle(cfg *config.Config, news []graph.Notification) {
	ctx, cancel := context.WithTimeout(context.Background(), lifecycleLimit)
	defer cancel()
	removed := false
	for _, n := range news {
		switch n.Lifecycle {
		case graph.Reauthorize:
			if err := g.Reauthorize(ctx, cfg, n.Subscription); err != nil {
				log.Warn().Err(err).Str("subscription", n.Subscription).Msg("A Graph subscription Microsoft asked to sign in again was not")
			}
		case graph.Removed:
			removed = true
			update(ctx, cfg, func(state *State) error {
				if s := state.Subscriptions[n.Subscription]; s != nil {
					s.Status = Removed
				}
				return nil
			})
		}
	}
	if !removed {
		return
	}
	if _, err := g.Keep(ctx, cfg, false); err != nil {
		log.Warn().Err(err).Str("profile", cfg.Profile()).Msg("A Graph subscription Microsoft removed was not made again yet")
		g.Wake()
	}
}
