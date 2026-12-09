package transport

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	transportconfig "github.com/nickheyer/icebath/v2/internal/transport/config"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// Scaffolds kept for cache boundaries, and the characters they may hold together
const (
	scaffoldEntries = 32
	scaffoldChars   = 4 * 1024 * 1024
)

// scaffolds lists the static scaffolds that start user messages built from a template, such as a skill command message. A prompt cache
// boundary goes at the end of a scaffold.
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

// find returns the longest scaffold that starts content and has more than whitespace after it, and moves that scaffold to the end of the
// list, where trimming reaches it last. It returns an empty string when no scaffold fits.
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

// Caching describes how a request prompt is cached: whether the request carries cache markers, whether the markers go on content blocks in
// the Anthropic Messages API layout, how long the provider keeps the cache, the part of the system prompt that stays the same, and where
// markers may go.
type Caching struct {
	On     bool
	Native bool
	TTL    string
	// Start of the system prompt that stays the same from session to session, marked on its own
	Static string
	// Tool results may carry markers on their parts, which a LiteLLM proxy refuses
	ToolParts bool
	// The tool list and the latest completed exchanges carry the markers, the way the Anthropic API itself accepts them
	DirectTools bool
	scaffolds   *scaffolds
}

// machinePaced lists the session sources that run at machine pace. Their prompts are cached for five minutes when the cache time is auto.
var machinePaced = []string{"subagent", "cron", "oneshot", "webhook", "kanban", "api", "api_server", "tool", "batch", "curator", "a2a",
	"msgraph_webhook", "gateway_hygiene"}

// cacheOff lists the cache time setting values that turn caching off.
var cacheOff = []string{transportconfig.CacheOff, "false", "disabled", "no", "none"}

// Caching returns how the request to the route is cached. Caching is off when the setting turns it off, when the API does not take markers,
// after the provider refused the markers for the model, and when a source reports that the model caches nothing. Markers go on the request
// when a source reports that the model caches. When no source knows, markers go on the Anthropic Messages API at any address, and on chat
// completions at any address except a server on this machine. The Anthropic Messages API places the markers on content blocks in the
// Anthropic layout, and chat completions place them on the OpenAI message shape. The cache counts in the reply, or a marker refusal from
// the provider, then teach icebath whether the model caches. The cache lasts the longer time when the setting asks for that time, until the
// provider refuses the longer lifetime for the model, and never past the longest time the route's provider may keep a prompt cached.
func (r *Registry) Caching(cfg *config.Config, request *provider.Request, route provider.Route, facts provider.Facts) Caching {
	ttl := cacheTime(cfg, request, route)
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
	c := Caching{TTL: ttl, Static: request.StaticSystemPrefix, ToolParts: !litellmRoute(route), Native: anthropic,
		DirectTools: anthropic && httpx.BaseHost(route.BaseURL) == "api.anthropic.com", scaffolds: r.shared().scaffolds}
	switch facts.Caching {
	case provider.Yes:
		c.On = true
	case provider.Unknown:
		c.On = anthropic || !route.Local
	}
	return c
}

// cacheTime returns how long the request's prompt is cached as the cache duration setting asks: the longer time, or the shorter one for a
// session run at a machine's pace when the setting is automatic, the shorter one too when the route's provider may keep a prompt no longer.
// Empty when the setting turns caching off.
func cacheTime(cfg *config.Config, request *provider.Request, route provider.Route) string {
	ttl := strings.ToLower(strings.TrimSpace(cfg.GetString(transportconfig.PromptCacheTTL)))
	if slices.Contains(cacheOff, ttl) {
		return ""
	}
	if ttl == transportconfig.CacheAuto {
		source := strings.ToLower(strings.TrimSpace(request.Source))
		if source == "" && cronRun.MatchString(cmp.Or(request.CacheScope, request.SessionID)) {
			source = "cron"
		}
		ttl = transportconfig.CacheLong
		if slices.Contains(machinePaced, source) {
			ttl = transportconfig.CacheShort
		}
	}
	if ttl != transportconfig.CacheLong || cacheCeiling(cfg, route) == transportconfig.CacheShort {
		return transportconfig.CacheShort
	}
	return ttl
}

// cacheCeiling returns the longest time the route's provider may keep a prompt cached, as its prompt_cache_max_ttl says: 5m or 1h, empty
// for no limit beyond the time picked
func cacheCeiling(cfg *config.Config, route provider.Route) string {
	if strings.TrimSpace(route.Provider) == "" {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(cfg.View(providerconfig.Key).View(route.Provider).GetString(providerconfig.PromptCacheMaxTTL)))
}

// LongCache reports whether the cache duration setting asks for the longer cache for the request to the route, which its provider may keep
// that long. A wire uses it for a provider that sets the cache lifetime in a separate field.
func LongCache(cfg *config.Config, request *provider.Request, route provider.Route) bool {
	return cacheTime(cfg, request, route) == transportconfig.CacheLong
}

// litellmRoute reports whether a route is a LiteLLM proxy, by a whole litellm token in the provider name or the host
func litellmRoute(route provider.Route) bool {
	return litellmToken(strings.ToLower(route.Provider), ":-_/") || litellmToken(httpx.BaseHost(route.BaseURL), ".-")
}

func litellmToken(value, delimiters string) bool {
	return slices.Contains(strings.FieldsFunc(value, func(r rune) bool {
		return strings.ContainsRune(delimiters, r) || r >= 0x1c && r <= 0x1f || unicode.IsSpace(r)
	}), "litellm")
}

// marker returns the cache marker for the cache lifetime, with a one hour TTL for the longer time
func (c Caching) marker() map[string]any {
	if c.TTL == transportconfig.CacheLong {
		return map[string]any{"type": "ephemeral", "ttl": "1h"}
	}
	return map[string]any{"type": "ephemeral"}
}

// Plan returns copies of the request messages and tools, in the OpenAI shape, with cache markers placed: on the static start of the system
// prompt and on the rest of that prompt, then on the last messages that can take a marker, four markers in all. With direct tools, the
// markers go on the static start of the system prompt, the end of the tool list and the last two completed exchanges instead. A request
// that is not cached gets copies without markers.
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
			c.markSystem(out[0], marker, false, false)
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
	used := 0
	if len(out) > 0 && out[0]["role"] == "system" {
		used = c.markSystem(out[0], marker, true, true)
	}
	var carriers []int
	for i, message := range out {
		if message["role"] != "system" && c.carries(message) {
			carriers = append(carriers, i)
		}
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

// markSystem marks the static start of the system prompt and, when rest is set, the rest of that prompt. It marks the full prompt instead
// when only whitespace follows the static start, or when the prompt has no static start and fallback is set. It returns the number of
// markers it placed.
func (c Caching) markSystem(message, marker map[string]any, rest, fallback bool) int {
	content, text := message["content"].(string)
	if c.Static != "" && text && strings.HasPrefix(content, c.Static) {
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

// mark puts the marker where the content shape allows: on the message itself when the content has no text, on the last content part, or
// on the text wrapped in a new part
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

// carries reports whether the provider honours a marker on the message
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

// exchanges returns the index that ends each completed tool run and each completed turn in the messages, where a marker may go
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

// scaffold splits a text user message that starts with a known scaffold into the scaffold, which carries the marker, and the rest of the
// text. It returns nil when the message is not a text user message or does not start with a known scaffold.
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

// splitScaffolds splits every text user message that starts with a scaffold and leaves both parts unmarked
func (c Caching) splitScaffolds(messages []map[string]any) {
	for _, message := range messages {
		if parts := c.scaffold(message, nil); parts != nil {
			message["content"] = parts
		}
	}
}

// stripMarkers removes the markers from every message and restores the shape each message had before a plan split it. It joins plain text
// parts again when the plan made them, and it undoes a scaffold split.
func stripMarkers(messages []map[string]any, known *scaffolds) {
	for _, message := range messages {
		delete(message, "cache_control")
		parts, ok := message["content"].([]any)
		if !ok {
			continue
		}
		role, _ := message["role"].(string)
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
		if len(parts) == 1 || role == "system" && len(parts) == 2 || split {
			message["content"] = joined.String()
		}
	}
}

// deepCopy returns a copy of the JSON shaped value v that shares nothing with v. A []map[string]any comes back as a []any. A
// json.RawMessage comes back decoded, or as a string when the raw text does not decode.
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

var cronRun = regexp.MustCompile(`^(cron_.+)_\d{8}_\d{6}$`)

// Scope returns the provider cache scope for a request: the cache scope the request sets, otherwise its session ID. A cron run scope drops
// its date and time, so every run for a cron job shares one scope. Scope returns an empty string when the request has neither a cache scope
// nor a session.
func Scope(request *provider.Request) string {
	scope := cmp.Or(request.CacheScope, request.SessionID)
	if m := cronRun.FindStringSubmatch(scope); m != nil {
		return m[1]
	}
	return scope
}

// Affinity returns the key that a request sends to a router that keeps a conversation on one backend. The key is the affinity that the
// context carries, such as a board task for every request made for that task, otherwise the provider cache scope for the request, so the
// backend that wrote a cache is the backend that reads it.
func Affinity(ctx context.Context, request *provider.Request) string {
	return cmp.Or(provider.AffinityOf(ctx), Scope(request))
}

// Root returns the provider cache scope that the requests in a session share, given the summary chain for the session, oldest first. The
// scope is the first session in the chain, which every summary that continues the conversation in a new session keeps, so the cache for
// the system prompt and the tools outlives each session in the chain. When the chain is unknown or does not include the session, the scope
// is the session itself. A chat reset starts a session that no summary continues, so that session starts a new scope.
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

// CacheKey returns a prompt cache key that hashes the scope, the instructions and the tools sorted by name, so requests with the same
// scope, instructions and tools share the provider cache. It returns an empty string when there are no instructions and no tools.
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
