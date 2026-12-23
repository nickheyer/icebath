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

	"github.com/lotekrelay/icebath/v2/internal/config"
	msgraphconfig "github.com/lotekrelay/icebath/v2/internal/msgraph/config"
	serverconfig "github.com/lotekrelay/icebath/v2/internal/server/config"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	graph "github.com/lotekrelay/icebath/v2/pkg/msgraph"
)

// keysFresh is the cache duration for Microsoft identity signing keys.
const keysFresh = 12 * time.Hour

// keysWait caps signing key fetch latency so webhook responses stay within Graph's 3-second timeout.
const keysWait = 2 * time.Second

// lifecycleLimit bounds background lifecycle event handling after responding to Graph.
const lifecycleLimit = 2 * time.Minute

// book implements receipt and subscription lookups for incoming Graph notifications.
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

// exposed reports whether the HTTP server listens on a non-loopback address.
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

// Sources parses configured IP and CIDR allowlists, returning valid prefixes and invalid entries.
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

// Closed returns an error message if remote notifications are blocked due to an empty source allowlist.
func (g *Graph) Closed(cfg *config.Config) string {
	if sources, _ := Sources(cfg); len(sources) == 0 && exposed(cfg) {
		return "The server is exposed to remote traffic and Allowed sources under Microsoft Graph is empty, so notifications are " +
			"rejected. Add Microsoft's IP ranges to Allowed sources, or bind the server to localhost behind a reverse proxy or tunnel."
	}
	return ""
}

// allowed reports whether the request originates from an allowed IP or loopback when exposed is false.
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

// Health handles the unauthenticated health check route for the Graph notification receiver.
func (g *Graph) Health(cfg *config.Config, r *http.Request) (int, map[string]any) {
	if !g.allowed(cfg, r) {
		return http.StatusForbidden, nil
	}
	counts := g.Counted()[cfg.Profile()]
	return http.StatusOK, map[string]any{"status": "ok", "accepted": counts.Accepted, "duplicates": counts.Duplicates,
		"subscriptions": len(g.Kept(cfg, ""))}
}

// signingKeys returns cached Microsoft signing keys, refreshing them within 2 seconds or falling back to stale keys on error.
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

// fetchKeys downloads and parses Microsoft's current identity signing keys.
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

// open validates batch JWT tokens and decrypts rich notification payloads using local certificates.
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
					Msg("Failed to load Microsoft signing keys; skipping encrypted Graph notifications")
				break
			}
			if _, err := graph.CheckToken(token, keys, []string{creds.Client}, tenants, time.Now()); err != nil {
				proven = false
				log.Warn().Err(err).Str("profile", cfg.Profile()).
					Msg("Graph batch validation token failed; skipping encrypted resource data")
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
				Msg("Skipped encrypted Graph notification resource data")
			continue
		}
		plain = append(plain, n)
	}
	return plain, failed
}

// hand dispatches decrypted and lifecycle notifications to their owning Takers.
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

// Serve handles Microsoft Graph validation handshakes, notification delivery, deduplication, decryption, and lifecycle actions.
func (g *Graph) Serve(w http.ResponseWriter, r *http.Request, cfg *config.Config) {
	if !g.allowed(cfg, r) {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	profile := cfg.Profile()
	g.mu.Lock()
	if g.stopped[profile] {
		g.mu.Unlock()
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	g.serving[profile]++
	g.mu.Unlock()
	defer func() {
		g.mu.Lock()
		if g.serving[profile]--; g.serving[profile] <= 0 {
			delete(g.serving, profile)
			g.drained.Broadcast()
		}
		g.mu.Unlock()
	}()
	state, err := load(cfg)
	if err != nil {
		log.Warn().Err(err).Str("profile", cfg.Profile()).Msg("Failed to load Microsoft Graph subscriptions for incoming notification")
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
		log.Warn().Err(err).Str("profile", cfg.Profile()).Msg("Graph notification handler failed; returning 503 for retry")
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	var keys []string
	for _, n := range slices.Concat(received.Changes, received.Lifecycle) {
		keys = append(keys, graph.ReceiptKey(n))
	}
	if err := remember(context.WithoutCancel(r.Context()), cfg, keys); err != nil {
		log.Warn().Err(err).Str("profile", cfg.Profile()).Msg("Failed to persist Graph notification receipts")
	}
	g.noticed(cfg, received)
	g.count(cfg.Profile(), received, undecrypted)
	if len(received.Lifecycle) > 0 {
		news := received.Lifecycle
		g.relay(cfg, news)
	}
	w.WriteHeader(received.Status)
}

// relay starts a background lifecycle handler for profile unless the profile is stopped, gone, or Watch has shut down.
func (g *Graph) relay(cfg *config.Config, news []graph.Notification) {
	profile := cfg.Profile()
	if !g.config.Exists(profile) {
		return
	}
	g.mu.Lock()
	if g.closed || g.stopped[profile] {
		g.mu.Unlock()
		return
	}
	pl := g.lifecycles[profile]
	if pl == nil {
		ctx, cancel := context.WithCancel(context.Background())
		pl = &inflight{ctx: ctx, cancel: cancel}
		g.lifecycles[profile] = pl
	}
	pl.wg.Add(1)
	ctx := pl.ctx
	g.mu.Unlock()
	go func() {
		defer pl.wg.Done()
		g.lifecycle(ctx, cfg, news)
	}()
}

// noticed updates subscription LastNotice and MissedAt timestamps.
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

// lifecycle processes asynchronous reauthorization and removal notices from Graph.
func (g *Graph) lifecycle(parent context.Context, cfg *config.Config, news []graph.Notification) {
	ctx, cancel := context.WithTimeout(parent, lifecycleLimit)
	defer cancel()
	removed := false
	for _, n := range news {
		switch n.Lifecycle {
		case graph.Reauthorize:
			if err := g.Reauthorize(ctx, cfg, n.Subscription); err != nil {
				log.Warn().Err(err).Str("subscription", n.Subscription).Msg("Failed to reauthorize Graph subscription")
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
		log.Warn().Err(err).Str("profile", cfg.Profile()).Msg("Failed to recreate removed Graph subscription; scheduling retry")
		g.Wake()
	}
}
