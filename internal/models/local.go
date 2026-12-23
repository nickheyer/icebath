package models

import (
	"context"
	"maps"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

const (
	// serverTTL and serverMissTTL control how long detected and undetected local server types remain cached.
	serverTTL     = time.Hour
	serverMissTTL = 5 * time.Minute
	// blackholeTTL is how long unreachable hosts are skipped after a connection timeout.
	blackholeTTL = time.Minute
	// probeDiskTTL and probeTTL control cross-process server-type caching and in-memory model probe caching.
	probeDiskTTL = 5 * time.Minute
	probeTTL     = 30 * time.Second
)

const probeCache = "local_endpoint_probes.json"

// tailscale is the address range Tailscale gives its machines.
var tailscale = sync.OnceValue(func() netip.Prefix { return netip.MustParsePrefix("100.64.0.0/10") })

// Local reports whether base is a local, loopback, private, link-local, Tailscale, or single-label host.
func Local(base string) bool {
	parsed := parse(base, "http")
	if parsed == nil {
		return false
	}
	host := strings.ToLower(parsed.Hostname())
	switch {
	case host == "localhost" || host == "0.0.0.0" || host == "::1" || strings.HasSuffix(host, ".local"):
		return true
	case host != "" && !strings.Contains(host, ".") && !strings.Contains(host, ":"):
		return true
	case strings.HasSuffix(host, ".docker.internal") || strings.HasSuffix(host, ".containers.internal") || strings.HasSuffix(host, ".lima.internal"):
		return true
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		return addr.IsPrivate() || addr.IsLoopback() || addr.IsLinkLocalUnicast() || addr.Is4() && tailscale().Contains(addr)
	}
	return false
}

// parse normalizes and parses base as a URL, prepending scheme if missing.
func parse(base, scheme string) *url.URL {
	normalized := strings.TrimRight(strings.TrimSpace(base), "/")
	if normalized == "" {
		return nil
	}
	if !strings.Contains(normalized, "://") {
		normalized = scheme + "://" + normalized
	}
	parsed, err := url.Parse(normalized)
	if err != nil {
		return nil
	}
	return parsed
}

var localhost = lazyRegexp(`^(https?://)localhost([:/]|$)`)

// ipv4 rewrites localhost to 127.0.0.1 to avoid IPv6 loopback delays.
func ipv4(address string) string {
	return localhost().ReplaceAllString(address, "${1}127.0.0.1${2}")
}

// IPv4 rewrites localhost to 127.0.0.1 to avoid IPv6 loopback timeouts on local endpoints.
func IPv4(address string) string {
	return ipv4(address)
}

// serverRoot returns the root of a local server, without its v1 path.
func serverRoot(base string) string {
	return strings.TrimSuffix(ipv4(strings.TrimRight(base, "/")), "/v1")
}

// ServerRoot returns a local server's root URL without its /v1 suffix.
func ServerRoot(base string) string {
	return serverRoot(base)
}

// hostKey returns the normalized host:port key for a base URL.
func hostKey(base string) string {
	parsed := parse(base, "http")
	if parsed == nil || parsed.Hostname() == "" {
		return ""
	}
	port := parsed.Port()
	if port == "" {
		port = "80"
		if parsed.Scheme == "https" {
			port = "443"
		}
	}
	return parsed.Hostname() + ":" + port
}

func (s *state) blackhole(base string) {
	if key := hostKey(base); key != "" {
		s.mu.Lock()
		s.blackholed[key] = time.Now()
		s.mu.Unlock()
	}
}

// reached clears any blackhole entry for the host after a successful response.
func (s *state) reached(base string) {
	if key := hostKey(base); key != "" {
		s.mu.Lock()
		delete(s.blackholed, key)
		s.mu.Unlock()
	}
}

// blackholedHost reports whether probes to base recently timed out connecting.
func (s *state) blackholedHost(base string) bool {
	key := hostKey(base)
	s.mu.Lock()
	defer s.mu.Unlock()
	seen, ok := s.blackholed[key]
	if ok && time.Since(seen) >= blackholeTTL {
		delete(s.blackholed, key)
		return false
	}
	return ok
}

// probeDisk reads a cached probe entry written by another process.
func (s *state) probeDisk(kind, key string) (value any, at time.Time, ok bool) {
	entry, ok := readJSON(s.file(probeCache))[kind+":"+key].(map[string]any)
	if !ok {
		return nil, time.Time{}, false
	}
	ts, ok := entry["ts"].(float64)
	if !ok {
		return nil, time.Time{}, false
	}
	return entry["value"], time.UnixMilli(int64(ts * 1000)), true
}

// saveProbe persists a local server probe result under the cache file lock.
func (s *state) saveProbe(kind, key string, value any) {
	now := float64(time.Now().UnixNano()) / 1e9
	fresh := func(entry map[string]any) bool {
		ts, ok := entry["ts"].(float64)
		return ok && now-ts < probeDiskTTL.Seconds()
	}
	if err := updateCache(s.file(probeCache), fresh, kind+":"+key, map[string]any{"value": value, "ts": now}); err != nil {
		log.Debug().Err(err).Msg("Failed to save local server probe cache")
	}
}

type verdict struct {
	kind string
	at   time.Time
}

// ServerType identifies an unclaimed local inference server using registered ServerProber plugins.
func (m *Models) ServerType(ctx context.Context, cfg *config.Config, base string, headers map[string]string) string {
	normalized := ipv4(strings.TrimRight(strings.TrimSpace(base), "/"))
	if normalized == "" || m.Kind(normalized) != "" {
		return ""
	}
	s := m.of(cfg)
	root := serverRoot(normalized)
	s.mu.Lock()
	held, ok := s.servers[root]
	s.mu.Unlock()
	if IsOffline(ctx) {
		// In offline mode, return the newer of the in-memory or disk-cached server type without probing.
		value, at, stored := s.probeDisk("server_type", root)
		found, named := value.(string)
		if ok && (!stored || !named || !at.After(held.at)) {
			return held.kind
		}
		return found
	}
	if ok && (held.kind != "" && time.Since(held.at) < serverTTL || held.kind == "" && time.Since(held.at) < serverMissTTL) {
		return held.kind
	}
	if s.blackholedHost(root) {
		return ""
	}
	if value, at, stored := s.probeDisk("server_type", root); stored && time.Since(at) < probeDiskTTL {
		if found, ok := value.(string); ok {
			s.mu.Lock()
			s.servers[root] = verdict{found, time.Now()}
			s.mu.Unlock()
			return found
		}
	}
	found := ""
	for _, prober := range m.Registry.serverProbers() {
		kind, hit, to := prober.ProbeServer(ctx, cfg, normalized, headers)
		if to {
			s.blackhole(root)
			break
		}
		if hit {
			s.reached(root)
			found = kind
			break
		}
	}
	s.mu.Lock()
	s.servers[root] = verdict{found, time.Now()}
	s.mu.Unlock()
	if found != "" {
		s.saveProbe("server_type", root, found)
	}
	return found
}

type probeKey struct{ kind, model, base string }

type probeHit struct {
	facts provider.Facts
	ok    bool
	at    time.Time
}

// memoProbe caches model probe results for probeTTL, returning any cached entry in offline mode.
func (s *state) memoProbe(ctx context.Context, key probeKey, probe func() (provider.Facts, bool)) (provider.Facts, bool) {
	offline := IsOffline(ctx)
	s.mu.Lock()
	hit, ok := s.probes[key]
	s.mu.Unlock()
	if ok && (offline || time.Since(hit.at) < probeTTL) {
		return hit.facts.Clone(), hit.ok
	}
	if offline {
		return provider.Facts{}, false
	}
	facts, found := probe()
	s.mu.Lock()
	s.probes[key] = probeHit{facts: facts, ok: found, at: time.Now()}
	s.mu.Unlock()
	return facts.Clone(), found
}

// show queries an Ollama server's /api/show endpoint for a model.
func show(ctx context.Context, cfg *config.Config, root string, headers map[string]string, model string, timeout time.Duration) (map[string]any,
	error) {
	reply, err := send(ctx, cfg.Getenv, "POST", root+"/api/show", headers, []byte(`{"name":`+strconv.Quote(model)+`}`), timeout, false)
	if err != nil || reply.status != 200 {
		return nil, err
	}
	return reply.object(), nil
}

// shownFacts maps an Ollama /api/show payload to Facts, preferring num_ctx over trained context length on local servers.
func shownFacts(id string, data map[string]any, running bool) (provider.Facts, bool) {
	facts := provider.Facts{ID: id}
	if len(data) == 0 {
		return facts, false
	}
	numCtx := 0
	parameters, _ := data["parameters"].(string)
	for _, line := range strings.Split(parameters, "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0] == "num_ctx" {
			if n, ok := plausible(fields[len(fields)-1]); ok {
				numCtx = n
			}
		}
	}
	trained := 0
	info, _ := data["model_info"].(map[string]any)
	for _, key := range slices.Sorted(maps.Keys(info)) {
		if n, ok := plausible(info[key]); ok && strings.HasSuffix(key, ".context_length") && trained == 0 {
			trained = n
		}
		if strings.HasSuffix(key, ".vision.block_count") {
			seesImages(&facts)
		}
	}
	switch {
	case running && numCtx > 0:
		facts.Window = numCtx
		if trained > numCtx {
			facts.Largest = trained
		}
	case trained > 0:
		facts.Window = trained
	default:
		facts.Window = numCtx
	}
	listedAbilities(data["capabilities"], &facts)
	if facts.Kind == "" && facts.Window > 0 {
		facts.Kind = "chat"
	}
	return facts, facts.Window > 0 || facts.Reasoning.Known || facts.Tools != provider.Unknown
}

// OllamaShow fetches model metadata from an Ollama server's /api/show endpoint.
func (m *Models) OllamaShow(ctx context.Context, cfg *config.Config, route provider.Route) (provider.Facts, bool) {
	base := strings.TrimRight(strings.TrimSpace(route.BaseURL), "/")
	if base == "" || strings.TrimSpace(route.Model) == "" {
		return provider.Facts{}, false
	}
	s := m.of(cfg)
	ctx = Routed(ctx, cfg, route)
	return s.memoProbe(ctx, probeKey{"ollama_show", route.Model, base}, func() (provider.Facts, bool) {
		root := serverRoot(base)
		if s.blackholedHost(root) {
			return provider.Facts{}, false
		}
		data, err := show(ctx, cfg, root, listingHeaders(route, minted(ctx, route)), route.Model, 5*time.Second)
		switch {
		case err == nil:
			s.reached(root)
		case connectTimeout(err):
			s.blackhole(root)
		}
		return shownFacts(route.Model, data, route.Local || Local(base))
	})
}

// Served probes a local or unclaimed server for model facts via ModelProber plugins or /models listings.
func (m *Models) Served(ctx context.Context, cfg *config.Config, route provider.Route) (provider.Facts, bool) {
	base := strings.TrimRight(strings.TrimSpace(route.BaseURL), "/")
	if base == "" || strings.TrimSpace(route.Model) == "" {
		return provider.Facts{}, false
	}
	local := route.Local || Local(base)
	if !local && m.Kind(base) != "" {
		return provider.Facts{}, false
	}
	ctx = Routed(ctx, cfg, route)
	key := ""
	// Skip credential commands and token refreshes in offline mode.
	if !IsOffline(ctx) {
		key = minted(ctx, route)
	}
	kind := m.ServerType(ctx, cfg, base, listingHeaders(route, key))
	if kind != "" {
		env := m.env(cfg, route, false)
		for _, prober := range m.Registry.modelProbers() {
			if facts, ok := prober.ProbeModel(ctx, env, kind); ok {
				return facts, true
			}
		}
	}
	if kind == "" && !local {
		return provider.Facts{}, false
	}
	s := m.of(cfg)
	return s.memoProbe(ctx, probeKey{"served", route.Model, base}, func() (provider.Facts, bool) {
		rows, ok := m.Endpoint(ctx, cfg, route)
		if !ok {
			return provider.Facts{}, false
		}
		if row, ok := Find(rows, route.Model); ok {
			return row, true
		}
		// Single-model servers serve any requested model ID using that model.
		if len(rows) == 1 {
			row := rows[0]
			row.ID = route.Model
			return row, true
		}
		return provider.Facts{}, false
	})
}

// Kind returns the registered provider kind claiming base, or "" if none matches.
func (m *Models) Kind(base string) string {
	plugins := m.providers.Plugins()
	m.mu.Lock()
	hit, ok := m.kinds[base]
	m.mu.Unlock()
	if ok && hit.plugins == plugins {
		return hit.kind
	}
	kind := m.claimed(base)
	m.mu.Lock()
	if m.kinds == nil || len(m.kinds) >= kindsLimit {
		m.kinds = map[string]kindOf{}
	}
	m.kinds[base] = kindOf{plugins: plugins, kind: kind}
	m.mu.Unlock()
	return kind
}

// kindsLimit caps the cached URL-to-kind map before clearing it.
const kindsLimit = 256

// kindOf caches a detected provider kind alongside the plugin count to invalidate when plugins change.
type kindOf struct {
	plugins int
	kind    string
}

// claimed matches base against provider hostnames, custom claim predicates, and base URLs.
func (m *Models) claimed(base string) string {
	parsed := parse(base, "https")
	if parsed == nil {
		return ""
	}
	host := strings.ToLower(cmpHost(parsed))
	specs := m.providers.Specs()
	for _, spec := range specs {
		for _, claimed := range spec.Hostnames {
			if claimed = strings.ToLower(claimed); host == claimed || strings.HasSuffix(host, "."+claimed) {
				return spec.Name
			}
		}
		if spec.Claims != nil && spec.Claims(base) {
			return spec.Name
		}
		for _, part := range spec.MetadataHostnames {
			if strings.Contains(host, strings.ToLower(part)) {
				return spec.Name
			}
		}
	}
	for _, spec := range specs {
		if own := httpx.BaseHost(spec.BaseURL); own != "" && !Local(spec.BaseURL) && strings.Contains(host, own) {
			return spec.Name
		}
	}
	return ""
}

func cmpHost(parsed *url.URL) string {
	if parsed.Host != "" {
		return parsed.Hostname()
	}
	return parsed.Path
}
