package models

import (
	"context"
	"maps"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

const (
	// serverTTL and serverMissTTL are how long a kind of server found at an address is trusted, and the finding that none answered.
	serverTTL     = time.Hour
	serverMissTTL = 5 * time.Minute
	// blackholeTTL is how long probes skip a host after one timed out connecting.
	blackholeTTL = 30 * time.Second
	// probeDiskTTL is how long another process trusts the kind of server found at an address, and probeTTL how long this one trusts what
	// a server stated of a model.
	probeDiskTTL = 5 * time.Minute
	probeTTL     = 30 * time.Second
)

const probeCache = "local_endpoint_probes.json"

var tailscale = netip.MustParsePrefix("100.64.0.0/10")

// Local reports whether the address is on this machine or its network: loopback, a container's or a .local name, a bare host name, a
// private, link local or Tailscale address.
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
		return addr.IsPrivate() || addr.IsLoopback() || addr.IsLinkLocalUnicast() || addr.Is4() && tailscale.Contains(addr)
	}
	return false
}

// parse returns the address with a scheme put in front when it has none. It is nil when the address is empty or malformed.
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

var localhost = regexp.MustCompile(`^(https?://)localhost([:/]|$)`)

// ipv4 returns the address with localhost spelled as the IPv4 loopback, which skips the wait for IPv6 on hosts that have both.
func ipv4(address string) string {
	return localhost.ReplaceAllString(address, "${1}127.0.0.1${2}")
}

// serverRoot returns the root of a local server, without its v1 path.
func serverRoot(base string) string {
	return strings.TrimSuffix(ipv4(strings.TrimRight(base, "/")), "/v1")
}

// LMStudioRoot returns the root of an LM Studio server for its own API, with its /api/v1, /api or /v1 path removed.
func LMStudioRoot(base string) string {
	root := strings.TrimRight(strings.TrimSpace(base), "/")
	for _, suffix := range []string{"/api/v1", "/api", "/v1"} {
		if strings.HasSuffix(root, suffix) {
			return strings.TrimRight(strings.TrimSuffix(root, suffix), "/")
		}
	}
	return root
}

// hostKey returns the host and port of an address, so every probe of one server counts as one.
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

// blackholedHost reports whether a probe of the host timed out connecting a moment ago.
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

// probeDisk returns what a local server reported recently, which another process may have heard.
func (s *state) probeDisk(kind, key string) any {
	entry, ok := readJSON(s.file(probeCache))[kind+":"+key].(map[string]any)
	if !ok {
		return nil
	}
	if ts, ok := entry["ts"].(float64); !ok || float64(time.Now().Unix())-ts >= probeDiskTTL.Seconds() {
		return nil
	}
	return entry["value"]
}

func (s *state) saveProbe(kind, key string, value any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := float64(time.Now().UnixNano()) / 1e9
	fresh := func(entry map[string]any) bool {
		ts, ok := entry["ts"].(float64)
		return ok && now-ts < probeDiskTTL.Seconds()
	}
	if err := updateCache(s.file(probeCache), fresh, kind+":"+key, map[string]any{"value": value, "ts": now}); err != nil {
		log.Debug().Err(err).Msg("A local server probe could not be saved")
	}
}

type verdict struct {
	kind string
	at   time.Time
}

// ServerType returns the kind of server at an address that no provider kind claims, found by the endpoints only that kind answers:
// lm-studio, ollama, llamacpp or vllm. It is empty for a claimed address and when no server answers.
func (m *Models) ServerType(ctx context.Context, cfg *config.Config, base, key string) string {
	normalized := ipv4(strings.TrimRight(strings.TrimSpace(base), "/"))
	if normalized == "" || m.Kind(normalized) != "" {
		return ""
	}
	s := m.of(cfg)
	root := serverRoot(normalized)
	s.mu.Lock()
	held, ok := s.servers[root]
	s.mu.Unlock()
	if ok && (held.kind != "" && time.Since(held.at) < serverTTL || held.kind == "" && time.Since(held.at) < serverMissTTL) {
		return held.kind
	}
	if s.blackholedHost(root) {
		return ""
	}
	if found, ok := s.probeDisk("server_type", root).(string); ok {
		s.mu.Lock()
		s.servers[root] = verdict{found, time.Now()}
		s.mu.Unlock()
		return found
	}
	legs := []struct {
		kind    string
		targets []string
		check   func(*answer) bool
	}{
		{"lm-studio", []string{LMStudioRoot(normalized) + "/api/v1/models"}, func(*answer) bool { return true }},
		{"ollama", []string{root + "/api/tags"}, func(a *answer) bool { _, ok := a.object()["models"]; return ok }},
		{"llamacpp", []string{root + "/v1/props", root + "/props"}, func(a *answer) bool { return strings.Contains(string(a.body), "default_generation_settings") }},
		{"vllm", []string{root + "/version"}, func(a *answer) bool { _, ok := a.object()["version"]; return ok }},
	}
	found := ""
probing:
	for _, leg := range legs {
		var last *answer
		for _, target := range leg.targets {
			reply, err := send(ctx, cfg.Getenv, "GET", target, bearer(key), nil, 2*time.Second, false)
			if err != nil {
				if connectTimeout(err) {
					s.blackhole(root)
					break probing
				}
				last = nil
				break
			}
			if last = reply; reply.status == 200 {
				break
			}
		}
		if last != nil && last.status == 200 && leg.check(last) {
			found = leg.kind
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

// memoProbe returns the facts a probe found, cached half a minute.
func (s *state) memoProbe(key probeKey, probe func() (provider.Facts, bool)) (provider.Facts, bool) {
	s.mu.Lock()
	hit, ok := s.probes[key]
	s.mu.Unlock()
	if ok && time.Since(hit.at) < probeTTL {
		return hit.facts.Clone(), hit.ok
	}
	facts, found := probe()
	s.mu.Lock()
	s.probes[key] = probeHit{facts: facts, ok: found, at: time.Now()}
	s.mu.Unlock()
	return facts.Clone(), found
}

// show returns an Ollama server's show reply for the model, asked through the profile's network settings. It is nil when the server does
// not answer.
func show(ctx context.Context, cfg *config.Config, root, key, model string, timeout time.Duration) (map[string]any, error) {
	reply, err := send(ctx, cfg.Getenv, "POST", root+"/api/show", bearer(key), []byte(`{"name":`+strconv.Quote(model)+`}`), timeout, false)
	if err != nil || reply.status != 200 {
		return nil, err
	}
	return reply.object(), nil
}

// shownFacts maps an Ollama show reply to facts. running is true for a server on this machine: its window is the num_ctx in the model's
// Modelfile, and the window the weights were trained for is the largest window it accepts on request. For any other server the trained
// window is the window. ok is false when the reply does not state any fact.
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

// OllamaShow returns the facts a server that answers Ollama's show request states for the route's model: its window, and whether it calls
// tools, thinks and sees images. A plugin for a provider that serves Ollama's API reads its models through it. ok is false when the server
// does not answer.
func (m *Models) OllamaShow(ctx context.Context, cfg *config.Config, route provider.Route) (provider.Facts, bool) {
	base := strings.TrimRight(strings.TrimSpace(route.BaseURL), "/")
	if base == "" || strings.TrimSpace(route.Model) == "" {
		return provider.Facts{}, false
	}
	s := m.of(cfg)
	return s.memoProbe(probeKey{"ollama_show", route.Model, base}, func() (provider.Facts, bool) {
		root := serverRoot(base)
		if s.blackholedHost(root) {
			return provider.Facts{}, false
		}
		data, err := show(ctx, cfg, root, route.APIKey, route.Model, 5*time.Second)
		if err != nil && connectTimeout(err) {
			s.blackhole(root)
		}
		return shownFacts(route.Model, data, route.Local || Local(base))
	})
}

// Served returns the facts the server at the route's address states for the route's model, for a server on this machine or at an address
// that no provider kind claims: Ollama's show reply, otherwise the model's row in the server's models listing, read in the server's own
// format. ok is false for any other route and when the server does not state any fact.
func (m *Models) Served(ctx context.Context, cfg *config.Config, route provider.Route) (provider.Facts, bool) {
	base := strings.TrimRight(strings.TrimSpace(route.BaseURL), "/")
	if base == "" || strings.TrimSpace(route.Model) == "" {
		return provider.Facts{}, false
	}
	local := route.Local || Local(base)
	if !local && m.Kind(base) != "" {
		return provider.Facts{}, false
	}
	kind := m.ServerType(ctx, cfg, base, route.APIKey)
	if kind == "ollama" {
		return m.OllamaShow(ctx, cfg, route)
	}
	if kind == "" && !local {
		return provider.Facts{}, false
	}
	s := m.of(cfg)
	return s.memoProbe(probeKey{"served", route.Model, base}, func() (provider.Facts, bool) {
		rows, ok := m.Endpoint(ctx, cfg, route)
		if !ok {
			return provider.Facts{}, false
		}
		if row, ok := Find(rows, route.Model); ok {
			return row, true
		}
		// A server that serves one model answers every request with it, whatever id the request has.
		if len(rows) == 1 {
			row := rows[0]
			row.ID = route.Model
			return row, true
		}
		return provider.Facts{}, false
	})
}

// Kind returns the kind of provider an address belongs to: the kind claiming its host, otherwise the kind whose base URL has that host.
// It is empty when no kind claims the address.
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

// kindsLimit is the count of addresses whose kind is cached before the cache starts over.
const kindsLimit = 256

// kindOf is the kind an address was found to be of, with the count of plugins it was found among, because what kinds claim changes only
// when a plugin is registered.
type kindOf struct {
	plugins int
	kind    string
}

// claimed returns the kind whose hosts or base URL the address is at, read from every kind.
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
		for _, part := range spec.MetadataHostnames {
			if strings.Contains(host, strings.ToLower(part)) {
				return spec.Name
			}
		}
	}
	for _, spec := range specs {
		if own := provider.BaseHost(spec.BaseURL); own != "" && !Local(spec.BaseURL) && strings.Contains(host, own) {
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
