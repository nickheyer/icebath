package transport

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	transportconfig "github.com/nickheyer/icebath/v2/internal/transport/config"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Cache boundary retention limits for template scaffolds.
const (
	scaffoldEntries = 32
	scaffoldChars   = 4 * 1024 * 1024
)

// scaffolds tracks static prefixes for template-based user messages so cache markers can end after the prefix.
type scaffolds struct {
	mu   sync.Mutex
	list []string
}

func (s *scaffolds) add(prefix string) {
	if prefix == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.list = append(slices.DeleteFunc(s.list, func(p string) bool { return p == prefix }), prefix)
	if len(s.list) > scaffoldEntries {
		s.list = s.list[len(s.list)-scaffoldEntries:]
	}
	total := 0
	for _, p := range s.list {
		total += utf8.RuneCountInString(p)
	}
	for len(s.list) > 1 && total > scaffoldChars {
		total -= utf8.RuneCountInString(s.list[0])
		s.list = s.list[1:]
	}
}

// find returns the longest scaffold matching the start of content with non-whitespace after it,
// promoting it to most-recently-used. Returns empty if none match.
func (s *scaffolds) find(content string) string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	best, at := "", -1
	for i, p := range s.list {
		if strings.HasPrefix(content, p) && strings.TrimSpace(content[len(p):]) != "" && len(p) > len(best) {
			best, at = p, i
		}
	}
	if at >= 0 {
		s.list = append(slices.Delete(s.list, at, at+1), best)
	}
	return best
}

// Caching describes prompt caching configuration for a request, including cache marker placement,
// TTL, stable system prompt prefixes, and whether tool parts or direct tools accept markers.
type Caching struct {
	On     bool
	Native bool
	TTL    string
	// Leading system prompt prefix identical across sessions, marked separately.
	Static string
	// Session base system prompt before per-session overlays, marked if budget remains.
	Session string
	// Allow markers on tool result content parts until the provider rejects them.
	ToolParts bool
	// Place markers on the tool list and recent completed exchanges for APIs that support it.
	DirectTools bool
	scaffolds   *scaffolds
}

// machinePaced lists session sources running at machine pace, which default to a 5m cache TTL under auto.
var machinePaced = []string{"subagent", "cron", "oneshot", "webhook", "kanban", "api", "api_server", "tool", "batch", "curator", "a2a",
	"msgraph_webhook", "gateway_hygiene"}

// cacheOff lists config values that disable prompt caching.
var cacheOff = []string{transportconfig.CacheOff, "false", "disabled", "no", "none"}

// OneShot reports whether a request is a standalone helper call (no session, no tools, no assistant/tool history,
// and at most one user message) that will not benefit from writing a prompt cache entry.
func OneShot(request *provider.Request, tools []map[string]any) bool {
	if request == nil || request.Session != nil || len(tools) > 0 {
		return false
	}
	users := 0
	for _, m := range request.Messages {
		switch m.GetRole() {
		case sessionsv1.Role_ROLE_USER:
			users++
		case sessionsv1.Role_ROLE_ASSISTANT, sessionsv1.Role_ROLE_TOOL:
			return false
		}
	}
	return users <= 1
}

// Caching resolves prompt caching settings for request on route using cfg and learned model facts.
// Caching is disabled for one-shot requests, unsupported APIs, local non-Anthropic routes without known support,
// or models known to reject markers.
func (r *Registry) Caching(cfg *config.Config, request *provider.Request, route provider.Route, facts provider.Facts) Caching {
	if OneShot(request, request.Tools) {
		return Caching{}
	}
	return r.caching(cfg, request, route, facts)
}

// caching resolves Caching without the OneShot short-circuit.
func (r *Registry) caching(cfg *config.Config, request *provider.Request, route provider.Route, facts provider.Facts) Caching {
	ttl := r.CacheTime(cfg, request, route)
	if ttl == "" {
		return Caching{}
	}
	if _, refused := facts.Remedy(FieldCacheTTL); refused {
		ttl = transportconfig.CacheShort
	}
	anthropic := route.Mode == provider.ModeAnthropicMessages
	if !anthropic && route.Mode != provider.ModeChatCompletions || !facts.Sends(FieldCacheMarkers) {
		return Caching{}
	}
	c := Caching{TTL: ttl, Static: request.StaticSystemPrefix, Session: request.SessionSystem, Native: anthropic,
		ToolParts: facts.Sends(provider.FieldToolPartMarkers), DirectTools: anthropic && r.toolCache(route), scaffolds: r.shared().scaffolds}
	switch {
	case !anthropic && facts.Markers != provider.Unknown:
		c.On = facts.Markers == provider.Yes
	case facts.Caching == provider.Yes:
		c.On = true
	case facts.Caching == provider.Unknown:
		c.On = anthropic || !route.Local
	}
	return c
}

// CachesPrompts reports whether session turns from source on route use prompt cache markers.
func (r *Registry) CachesPrompts(ctx context.Context, host Knower, cfg *config.Config, route provider.Route, source string) bool {
	request := &provider.Request{Model: route.Model, Source: source, Config: cfg}
	return r.caching(cfg, request, route, Know(ctx, host, cfg, route, "").Facts).On
}

// CacheTime resolves the prompt cache TTL ("5m", "1h", or empty when disabled) for request on route,
// clamped by the provider spec auto tier and route ceiling.
func (r *Registry) CacheTime(cfg *config.Config, request *provider.Request, route provider.Route) string {
	ttl := transportconfig.CacheAuto
	if cfg != nil {
		ttl = strings.ToLower(strings.TrimSpace(cfg.GetString(transportconfig.PromptCacheTTL)))
	}
	if slices.Contains(cacheOff, ttl) {
		return ""
	}
	if ttl == transportconfig.CacheAuto {
		ttl = autoTier(request)
		if bound := r.declared(route, func(spec provider.Spec) string { return cacheTier(spec.AutoTier) }); tierRank(bound) < tierRank(ttl) {
			ttl = bound
		}
	}
	if ttl != transportconfig.CacheLong || r.Ceiling(cfg, route) == transportconfig.CacheShort {
		return transportconfig.CacheShort
	}
	return ttl
}

// autoTier selects the cache TTL for auto mode: explicit request tier, 5m for machine-paced or cron sources, or 1h otherwise.
func autoTier(request *provider.Request) string {
	if request == nil {
		return transportconfig.CacheLong
	}
	if tier := cacheTier(request.CacheTier); tier != "" {
		return tier
	}
	source := strings.ToLower(strings.TrimSpace(request.Source))
	if source == "" && cronRun().MatchString(cmp.Or(request.CacheScope, request.SessionID)) {
		source = "cron"
	}
	if slices.Contains(machinePaced, source) {
		return transportconfig.CacheShort
	}
	return transportconfig.CacheLong
}

// Ceiling returns the maximum cache TTL ("5m" or "1h") allowed for route, or empty if uncapped.
func (r *Registry) Ceiling(cfg *config.Config, route provider.Route) string {
	if cfg != nil && strings.TrimSpace(route.Provider) != "" {
		if set := cfg.View(providerconfig.Key).View(route.Provider).GetString(providerconfig.PromptCacheMaxTTL); strings.TrimSpace(set) != "" {
			return cacheTier(set)
		}
	}
	return r.declared(route, func(spec provider.Spec) string { return cacheTier(spec.CacheCeiling) })
}

// cacheTier normalizes value to "5m" or "1h", or returns empty for other values.
func cacheTier(value string) string {
	switch value = strings.ToLower(strings.TrimSpace(value)); value {
	case transportconfig.CacheShort, transportconfig.CacheLong:
		return value
	}
	return ""
}

// tierRank orders cache tiers according to provider.WriteTiers, placing unknown values last.
func tierRank(tier string) int {
	if i := slices.Index(provider.WriteTiers[:], tier); i >= 0 {
		return i
	}
	return len(provider.WriteTiers)
}

// declared returns the first non-empty field from the route's resolved spec or the host-matched spec.
func (r *Registry) declared(route provider.Route, field func(spec provider.Spec) string) string {
	if spec, ok := r.kindOf(route); ok {
		if value := field(spec); value != "" {
			return value
		}
	}
	if providers := r.kinds(); providers != nil {
		if spec, ok := providers.ByHost(route.BaseURL); ok {
			return field(spec)
		}
	}
	return ""
}

// kindOf returns the provider spec for route, preferring route.Resolved over host registry lookup.
func (r *Registry) kindOf(route provider.Route) (provider.Spec, bool) {
	if route.Resolved != nil {
		return *route.Resolved, true
	}
	if providers := r.kinds(); providers != nil {
		return providers.RouteSpec(route)
	}
	return provider.Spec{}, false
}

// kinds returns the provider registry from the host, or nil if unavailable.
func (r *Registry) kinds() *provider.Registry {
	if r == nil || r.host == nil {
		return nil
	}
	return r.host.providers
}

// toolCache reports whether the route endpoint natively supports cache markers on tools and completed exchanges.
func (r *Registry) toolCache(route provider.Route) bool {
	if spec, ok := r.kindOf(route); ok && spec.ToolCache && !spec.Own() && spec.Owns(route.BaseURL) {
		return true
	}
	if providers := r.kinds(); providers != nil {
		spec, ok := providers.ByHost(route.BaseURL)
		return ok && spec.ToolCache
	}
	return false
}

// SlotKeyed returns the cache slot header for route (or the upstream vendor spec on aggregators), or empty if unsupported.
func (r *Registry) SlotKeyed(route provider.Route, facts provider.Facts) string {
	if slot := r.declared(route, func(spec provider.Spec) string { return spec.CacheSlot }); slot != "" {
		return slot
	}
	vendor := strings.ToLower(strings.TrimSpace(facts.Vendor))
	providers := r.kinds()
	if vendor == "" || providers == nil {
		return ""
	}
	aggregator := false
	if spec, ok := r.kindOf(route); ok {
		aggregator = spec.Aggregator
	}
	if spec, ok := providers.ByHost(route.BaseURL); !aggregator && ok {
		aggregator = spec.Aggregator
	}
	if !aggregator {
		return ""
	}
	if spec, ok := providers.Spec(vendor); ok {
		return spec.CacheSlot
	}
	return ""
}

// marker returns the cache_control payload for the configured TTL.
func (c Caching) marker() map[string]any {
	if c.TTL == transportconfig.CacheLong {
		return map[string]any{"type": "ephemeral", "ttl": "1h"}
	}
	return map[string]any{"type": "ephemeral"}
}

// Plan clones messages and tools and places up to four cache markers according to c.
// When caching is disabled, it returns copies with existing cache markers stripped.
func (c Caching) Plan(messages, tools []map[string]any) ([]map[string]any, []map[string]any) {
	planned := make([]map[string]any, len(tools))
	for i, tool := range tools {
		copied := deepCopy(tool).(map[string]any)
		delete(copied, "cache_control")
		planned[i] = copied
	}
	out := make([]map[string]any, len(messages))
	for i, message := range messages {
		out[i] = deepCopy(message).(map[string]any)
	}
	stripMarkers(out, c.scaffolds)
	if !c.On {
		return out, planned
	}
	marker := c.marker()
	if c.DirectTools && len(planned) > 0 {
		if len(out) > 0 && out[0]["role"] == "system" {
			c.markSystem(out[0], marker, false, false, false)
		}
		planned[len(planned)-1]["cache_control"] = deepCopy(marker)
		ends := c.exchanges(out)
		if len(ends) > 2 {
			ends = ends[len(ends)-2:]
		}
		for _, at := range ends {
			c.mark(out[at], deepCopy(marker).(map[string]any))
		}
		c.splitScaffolds(out)
		return out, planned
	}
	var carriers []int
	for i, message := range out {
		if message["role"] != "system" && c.carries(message) {
			carriers = append(carriers, i)
		}
	}
	used := 0
	if len(out) > 0 && out[0]["role"] == "system" {
		// On a first request with fewer than two markable messages, also mark the session prompt boundary.
		used = c.markSystem(out[0], marker, true, true, len(carriers) < 2)
	}
	if budget := max(4-used, 0); len(carriers) > budget {
		carriers = carriers[len(carriers)-budget:]
	}
	for _, at := range carriers {
		c.mark(out[at], deepCopy(marker).(map[string]any))
	}
	c.splitScaffolds(out)
	return out, planned
}

// markSystem splits and marks the system prompt across static, session, and dynamic segments, returning the number of markers added.
func (c Caching) markSystem(message, marker map[string]any, rest, fallback, end bool) int {
	content, text := message["content"].(string)
	if c.Static != "" && text && strings.HasPrefix(content, c.Static) {
		if rest && len(c.Session) > len(c.Static) && strings.HasPrefix(content, c.Session) &&
			strings.TrimSpace(c.Session[len(c.Static):]) != "" && strings.TrimSpace(content[len(c.Session):]) != "" {
			var middle map[string]any
			if end {
				middle = marker
			}
			message["content"] = []any{textPart(c.Static, marker), textPart(c.Session[len(c.Static):], middle),
				textPart(content[len(c.Session):], marker)}
			if end {
				return 3
			}
			return 2
		}
		if suffix := content[len(c.Static):]; strings.TrimSpace(suffix) != "" {
			var tail map[string]any
			if rest {
				tail = marker
			}
			message["content"] = []any{textPart(c.Static, marker), textPart(suffix, tail)}
			if rest {
				return 2
			}
			return 1
		}
	} else if !fallback {
		return 0
	}
	c.mark(message, marker)
	return 1
}

func textPart(text string, marker map[string]any) map[string]any {
	part := map[string]any{"type": "text", "text": text}
	if marker != nil {
		part["cache_control"] = deepCopy(marker)
	}
	return part
}

// mark attaches marker to message at the appropriate level (message, content part, or wrapped text part).
func (c Caching) mark(message, marker map[string]any) {
	role, _ := message["role"].(string)
	if role == "tool" && !c.Native && !c.ToolParts {
		return
	}
	content := message["content"]
	text, isText := content.(string)
	if role == "tool" && c.Native || content == nil || isText && text == "" {
		if c.Native || role != "tool" && role != "assistant" {
			message["cache_control"] = marker
		}
		return
	}
	if isText {
		if parts := c.scaffold(message, marker); parts != nil {
			message["content"] = parts
		} else {
			message["content"] = []any{textPart(text, marker)}
		}
		return
	}
	if parts, ok := content.([]any); ok && len(parts) > 0 {
		if last, ok := parts[len(parts)-1].(map[string]any); ok {
			last["cache_control"] = marker
		}
	}
}

// carries reports whether message can accept a cache marker under c.
func (c Caching) carries(message map[string]any) bool {
	if c.Native {
		return true
	}
	if message["role"] == "tool" && !c.ToolParts {
		return false
	}
	switch content := message["content"].(type) {
	case []any:
		if len(content) > 0 {
			_, ok := content[len(content)-1].(map[string]any)
			return ok
		}
	case string:
		return content != ""
	}
	return false
}

// exchanges returns message indices ending each completed tool run or turn eligible for a cache marker.
func (c Caching) exchanges(messages []map[string]any) []int {
	run := func(start int) int {
		end := start
		for end < len(messages) && messages[end]["role"] == "tool" {
			end++
		}
		return end
	}
	var ends []int
	for i := 0; i < len(messages); {
		message := messages[i]
		role, _ := message["role"].(string)
		calls, _ := message["tool_calls"].([]any)
		switch {
		case role == "system":
			i++
		case role == "assistant" && len(calls) > 0:
			end := run(i + 1)
			if end > i+1 && c.carries(messages[end-1]) {
				ends = append(ends, end-1)
			}
			i = end
		case role == "tool":
			i = run(i)
		default:
			text, isText := message["content"].(string)
			open := role == "user" && i+1 < len(messages) || role == "assistant" && (message["content"] == nil || isText && text == "")
			if !open && c.carries(message) {
				ends = append(ends, i)
			}
			i++
		}
	}
	return ends
}

// scaffold splits a user text message matching a known scaffold into prefix (with marker) and suffix parts.
func (c Caching) scaffold(message, marker map[string]any) []any {
	content, ok := message["content"].(string)
	if !ok || message["role"] != "user" {
		return nil
	}
	prefix := c.scaffolds.find(content)
	if prefix == "" {
		return nil
	}
	return []any{textPart(prefix, marker), textPart(content[len(prefix):], nil)}
}

// splitScaffolds splits user text messages matching known scaffolds without adding cache markers.
func (c Caching) splitScaffolds(messages []map[string]any) {
	for _, message := range messages {
		if parts := c.scaffold(message, nil); parts != nil {
			message["content"] = parts
		}
	}
}

// stripMarkers removes cache_control markers and rejoins plain-text content arrays created during marker planning.
func stripMarkers(messages []map[string]any, known *scaffolds) {
	for _, message := range messages {
		delete(message, "cache_control")
		parts, ok := message["content"].([]any)
		if !ok {
			continue
		}
		role, _ := message["role"].(string)
		firstSystem := false
		if role == "system" && len(parts) > 0 {
			if first, ok := parts[0].(map[string]any); ok {
				_, firstSystem = first["cache_control"]
			}
		}
		pair := role == "user" && len(parts) == 2
		firstMarked := false
		if pair {
			first, ok1 := parts[0].(map[string]any)
			second, ok2 := parts[1].(map[string]any)
			pair = ok1 && ok2
			if pair {
				_, m0 := first["cache_control"]
				_, m1 := second["cache_control"]
				firstMarked = m0 && !m1
			}
		}
		for _, p := range parts {
			if part, ok := p.(map[string]any); ok {
				delete(part, "cache_control")
			}
		}
		plain := len(parts) > 0
		var joined strings.Builder
		for _, p := range parts {
			part, ok := p.(map[string]any)
			text, isText := part["text"].(string)
			kind, hasKind := part["type"].(string)
			if !ok || !isText || hasKind && kind != "text" || len(part) > 2 || len(part) == 2 && !hasKind {
				plain = false
				break
			}
			joined.WriteString(text)
		}
		if !plain {
			continue
		}
		split := firstMarked
		if !split && pair {
			first := parts[0].(map[string]any)
			prefix := known.find(joined.String())
			split = prefix != "" && prefix == first["text"]
		}
		if len(parts) == 1 || role == "system" && (len(parts) == 2 || len(parts) == 3 && firstSystem) || split {
			message["content"] = joined.String()
		}
	}
}

// deepCopy recursively clones JSON-shaped values, converting []map[string]any to []any and decoding json.RawMessage.
func deepCopy(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, value := range t {
			out[k] = deepCopy(value)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, value := range t {
			out[i] = deepCopy(value)
		}
		return out
	case []map[string]any:
		out := make([]any, len(t))
		for i, value := range t {
			out[i] = deepCopy(value)
		}
		return out
	case json.RawMessage:
		var decoded any
		if json.Unmarshal(t, &decoded) == nil {
			return decoded
		}
		return string(t)
	}
	return v
}

// Scope prefixes and delimiters; "::" prevents collisions with scopes containing single colons.
const (
	siblingScope = "sub_"
	forkScope    = "::"
)

// Sibling returns a shared cache scope hash for subagents within a parent session, or empty if scope is empty.
func Sibling(scope string) string {
	if scope == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(scope))
	return siblingScope + hex.EncodeToString(sum[:])[:24]
}

// IsSibling reports whether scope is a shared subagent cache scope.
func IsSibling(scope string) bool {
	return strings.HasPrefix(scope, siblingScope)
}

// Forked appends a fork tag to scope so compacted forks isolate their cache slots from the parent session.
func Forked(scope, tag string) string {
	if scope == "" || tag == "" {
		return scope
	}
	return scope + forkScope + tag
}

// cronRun matches a cron run scope and captures it without its trailing date and time stamp.
var cronRun = compiled(`^(cron_.+)_\d{8}_\d{6}$`)

// Scope returns the provider cache scope for request (CacheScope or SessionID), stripping cron run timestamps.
func Scope(request *provider.Request) string {
	scope := cmp.Or(request.CacheScope, request.SessionID)
	if m := cronRun().FindStringSubmatch(scope); m != nil {
		return m[1]
	}
	return scope
}

// Affinity returns the routing affinity key from ctx if set, falling back to Scope(request).
func Affinity(ctx context.Context, request *provider.Request) string {
	return cmp.Or(provider.AffinityOf(ctx), Scope(request))
}

// Root returns the shared cache scope from the oldest session in lineage, or session if absent.
func Root(lineage []string, session string) string {
	if len(lineage) == 0 || lineage[0] == "" || !slices.Contains(lineage, session) {
		return session
	}
	return lineage[0]
}

// BoundedKey returns the trimmed prompt cache key when it has at most 64 bytes, otherwise a short hash of the key.
// An empty key stays empty.
func BoundedKey(key string) string {
	key = strings.TrimSpace(key)
	if len(key) <= 64 {
		return key
	}
	sum := sha256.Sum256([]byte(key))
	return "pck_" + hex.EncodeToString(sum[:])[:24]
}

// CacheKey hashes scope, sorted tools, and instructions into a deterministic prompt cache key, or returns empty if none are present.
func CacheKey(instructions string, tools []map[string]any, scope string) string {
	if instructions == "" && len(tools) == 0 {
		return ""
	}
	named := func(tool map[string]any) string {
		if name := toolName(tool); name != "" {
			return name
		}
		kind, _ := tool["type"].(string)
		return kind
	}
	sorted := slices.Clone(tools)
	slices.SortStableFunc(sorted, func(a, b map[string]any) int { return strings.Compare(named(a), named(b)) })
	part := ""
	if len(sorted) > 0 {
		raw, _ := json.Marshal(sorted)
		part = string(raw)
	}
	sum := sha256.Sum256([]byte(scope + "\x00" + instructions + "\x00" + part))
	return "pck_" + hex.EncodeToString(sum[:])[:24]
}
